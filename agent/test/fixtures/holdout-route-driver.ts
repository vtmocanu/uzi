import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { constants } from "node:fs";
import { lstat, open, readFile, readdir, rm } from "node:fs/promises";
import { isAbsolute, join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { createHoldoutStager, isHoldoutOverlayConflict } from "../../src/eval-holdout-stage.js";
import type { HoldoutDockerClient } from "../../src/eval-holdout-runner.js";
import { runHoldoutWorker } from "../../src/eval-holdout-worker.js";

const stagePath = "/var/lib/uzi-holdout/stage";
const localID = "sha256:" + "b".repeat(64);
const common = {
  now: Date.now,
  readToken: (path: string) => readFile(path, "utf8"),
  fetch: globalThis.fetch,
  wait: (ms: number, signal: AbortSignal) => sleep(ms, undefined, { signal }),
};

async function readStagedFile(root: string, path: string): Promise<string> {
  const file = await open(join(root, path), constants.O_RDONLY | constants.O_NOFOLLOW);
  try {
    const info = await file.stat();
    assert(info.isFile());
    assert([0o644, 0o755].includes(info.mode & 0o777));
    return await file.readFile("utf8");
  } finally {
    await file.close();
  }
}

type Outcome = Awaited<ReturnType<HoldoutDockerClient["startAndWait"]>>;
type StageInput = Parameters<ReturnType<typeof createHoldoutStager>>[0];

// This adapter models an image with an offline package cache. The manifest
// selects the build and test, and the same staged assertion checks both trees.
async function runMountedAssertion(stage: string, cache: string, imageDigest: string, input: Buffer): Promise<Outcome> {
  assert.deepEqual(JSON.parse(input.toString()), {
    version: 1,
    image_digest: imageDigest,
    build_argv: ["build", "--offline"],
    test_argv: ["test", "{UZI_JUNIT_PATH}"],
    assertion: "Fixture.privateCheck",
    files: [],
  });
  const requirement = (await readStagedFile(stage, "offline-requirement.txt")).trim();
  assert.equal(requirement, "fixture-package-v1");
  if (!(await readdir(cache)).includes(requirement)) {
    return { kind: "dependency_unavailable" };
  }
  assert.equal(await readFile(join(cache, requirement), "utf8"), "offline package v1\n");

  const assertion = await readStagedFile(stage, "private_probe/check.txt");
  const prefix = "synthetic holdout assertion contents: ";
  assert(assertion.startsWith(prefix));
  const expected = assertion.slice(prefix.length);
  assert(expected.length > 0);
  const passed = await readStagedFile(stage, "sample.txt") === expected + "\n";
  return passed
    ? { kind: "test_completed", declaredCase: "passed", exitCode: 0 }
    : { kind: "test_completed", declaredCase: "failed", exitCode: 7 };
}

export async function runMountedHoldoutFixture(
  args: string[],
  expectation: "passed" | "failed" | "dependency_unavailable" | "overlay_conflict",
): Promise<void> {
  const imageDigest = args[3];
  const acquisition = process.env.UZI_HOLDOUT_FIXTURE_ACQUISITION_ROOT ?? "";
  const binary = process.env.UZI_HOLDOUT_FIXTURE_ACQUISITION_BINARY ?? "";
  const pack = process.env.UZI_HOLDOUT_FIXTURE_PACK ?? "";
  const stage = process.env.UZI_HOLDOUT_FIXTURE_STAGE ?? "";
  const images = process.env.UZI_HOLDOUT_FIXTURE_OFFLINE_IMAGES ?? "";
  const baseTree = process.env.UZI_HOLDOUT_FIXTURE_BASE_TREE;
  for (const path of [acquisition, binary, pack, stage, images]) assert(isAbsolute(path));
  assert(imageDigest && /^sha256:[a-f0-9]{64}$/.test(imageDigest));
  const gitDir = join(acquisition, "git");
  let creates = 0;
  let stagedFiles: StageInput["files"] | undefined;
  let conflict = false;
  let outcome: Outcome | undefined;
  let fixtureError: unknown;

  // The worker translates adapter exceptions into setup receipts. Keep the
  // original fixture error so the missing-package case cannot pass that way.
  async function observe<T>(operation: () => Promise<T>): Promise<T> {
    try {
      return await operation();
    } catch (error) {
      if (isHoldoutOverlayConflict(error)) conflict = true;
      else fixtureError = error;
      throw error;
    }
  }

  const status = await runHoldoutWorker(args, process.env, {
    ...common,
    acquire: ({ patch, ...header }, signal) => observe(async () => {
      if (baseTree) {
        assert.equal(header.treeSha, undefined);
        assert.equal(patch, undefined);
      } else {
        assert(header.treeSha);
        assert(patch);
      }
      assert.equal(header.repoUrl, "https://forge.e2e/g/r.git");
      await new Promise<void>((resolve, reject) => {
        const child = spawn(binary, ["-test.run", "^TestAcquireTrialReconstructsExactTree$"], {
          env: {
            TMPDIR: process.env.TMPDIR,
            UZI_HOLDOUT_FIXTURE_ACQUISITION_ROOT: acquisition,
            UZI_HOLDOUT_FIXTURE_PACK: pack,
          },
          signal,
          stdio: ["pipe", "inherit", "inherit"],
        });
        child.once("error", reject);
        child.stdin.once("error", reject);
        child.once("close", code => {
          if (code === 0 && !signal.aborted) resolve();
          else reject(new Error(`Fixture acquisition exited with code ${code}`));
        });
        // The scratch executable accepts trial framing. An empty patch
        // verifies the unchanged base tree before normal base staging.
        const frame = JSON.stringify({ ...header, treeSha: baseTree ?? header.treeSha }) + "\n";
        child.stdin.end(Buffer.concat([Buffer.from(frame), patch ?? Buffer.alloc(0)]));
      });
    }),
    stage: (input, timeoutMs) => observe(async () => {
      await createHoldoutStager(gitDir, { stagePath: stage, limits: { timeoutMs } })(input);
      stagedFiles = input.files;
      return stagePath;
    }),
    retireAcquisition: () => observe(() => rm(gitDir, { recursive: true, force: true })),
    docker: reserveLaunch => ({
      reserveLaunch,
      inspectLocalImage: () => Promise.resolve({ id: localID, repoDigests: ["fixture/image@" + imageDigest], volumes: [] }),
      create: request => observe(async () => {
        creates++;
        assert(stagedFiles);
        assert.deepEqual(stagedFiles.map(file => file.path), ["private_probe/check.txt"]);
        for (const { path, content } of stagedFiles) {
          assert.equal(await readStagedFile(stage, path), content);
        }
        assert(!(await readdir(stage)).includes(".git"));
        await assert.rejects(lstat(gitDir), { code: "ENOENT" });
        assert.equal(request.config.Image, localID);
        assert.equal(request.config.HostConfig.NetworkMode, "none");
        assert.equal(request.config.HostConfig.Mounts[0].Source, stagePath);
        assert.equal(request.config.HostConfig.Mounts[0].ReadOnly, true);
        return { id: "a".repeat(64) };
      }),
      startAndWait: (_id, input) => observe(async () => {
        outcome = await runMountedAssertion(stage, join(images, imageDigest), imageDigest, input);
        return outcome;
      }),
    }),
  });
  if (fixtureError !== undefined) throw fixtureError;
  assert.equal(status, 0);
  if (expectation === "overlay_conflict") {
    assert(conflict);
    assert.equal(creates, 0);
    assert.equal(outcome, undefined);
  } else {
    assert.equal(creates, 1);
    assert(outcome);
    assert.equal(outcome.kind === "test_completed" ? outcome.declaredCase : outcome.kind, expectation);
  }
}

// The dedicated M1 route fixture uses a separate synthetic repository.
if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  const args = process.argv.slice(2);
  const expectation = process.env.UZI_HOLDOUT_FIXTURE_EXPECTATION;
  if (expectation !== undefined) {
    assert(expectation === "failed" || expectation === "dependency_unavailable");
    assert(process.env.UZI_HOLDOUT_FIXTURE_BASE_TREE);
    await runMountedHoldoutFixture(args, expectation);
  } else {
    const imageDigest = args[3];
    const baseSha = "2".repeat(40);
    process.exitCode = await runHoldoutWorker(args, process.env, {
      ...common,
      acquire: input => {
        assert.equal(input.repoUrl, "https://forge.e2e/g/r.git");
        assert.equal(input.sha, baseSha);
        return Promise.resolve();
      },
      retireAcquisition: () => Promise.resolve(),
      stage: input => {
        assert.equal(input.commit, baseSha);
        assert.equal(input.files.length, 1);
        return Promise.resolve(stagePath);
      },
      docker: reserveLaunch => ({
        reserveLaunch,
        inspectLocalImage: () => Promise.resolve({ id: localID, repoDigests: ["fixture/image@" + imageDigest], volumes: [] }),
        create: request => {
          assert.equal(request.config.HostConfig.NetworkMode, "none");
          assert.equal(request.config.HostConfig.Mounts[0].Source, stagePath);
          assert.equal(request.config.HostConfig.Mounts[0].ReadOnly, true);
          return Promise.resolve({ id: "a".repeat(64) });
        },
        startAndWait: (_id, input) => {
          assert.deepEqual(JSON.parse(input.toString()).files, []);
          return Promise.resolve({ kind: "test_completed", declaredCase: "failed", exitCode: 7 });
        },
      }),
    });
  }
}
