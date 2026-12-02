import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { constants } from "node:fs";
import { open, readFile, readdir, rm } from "node:fs/promises";
import { isAbsolute, join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { createHoldoutStager, isHoldoutOverlayConflict } from "../../src/eval-holdout-stage.js";
import { runHoldoutWorker } from "../../src/eval-holdout-worker.js";

const args = process.argv.slice(2);
const [, , , imageDigest] = args;
const stagePath = "/var/lib/uzi-holdout/stage";
const expectation = process.env.UZI_HOLDOUT_FIXTURE_EXPECTATION;
const acquisition = process.env.UZI_HOLDOUT_FIXTURE_ACQUISITION_ROOT ?? "";
const binary = process.env.UZI_HOLDOUT_FIXTURE_ACQUISITION_BINARY ?? "";
const pack = process.env.UZI_HOLDOUT_FIXTURE_PACK ?? "";
const stage = process.env.UZI_HOLDOUT_FIXTURE_STAGE ?? "";
for (const path of [acquisition, binary, pack, stage]) assert(isAbsolute(path));
assert(expectation === "pass" || expectation === "overlay_conflict");
assert(imageDigest);
const localID = "sha256:" + "b".repeat(64);
let creates = 0;
let staged = false;
let conflict = false;
let inspectStage: (() => Promise<void>) | undefined;

const status = await runHoldoutWorker(args, process.env, {
  now: Date.now,
  readToken: path => readFile(path, "utf8"),
  fetch: globalThis.fetch,
  wait: (ms, signal) => sleep(ms, undefined, { signal }),
  acquire: ({ patch, ...header }, signal) => new Promise((resolve, reject) => {
    assert(patch);
    const child = spawn(binary, ["-test.run", "^TestAcquireTrialReconstructsExactTree$"], {
      env: {
        TMPDIR: process.env.TMPDIR,
        UZI_HOLDOUT_FIXTURE_ACQUISITION_ROOT: acquisition,
        UZI_HOLDOUT_FIXTURE_PACK: pack,
      },
      signal,
      stdio: ["pipe", "ignore", "ignore"],
    });
    let failed = false;
    child.once("error", () => { failed = true; });
    child.stdin.once("error", () => { failed = true; });
    child.once("close", code => {
      if (code === 0 && !failed && !signal.aborted) resolve();
      else reject(new Error("Fixture acquisition failed"));
    });
    child.stdin.end(Buffer.concat([Buffer.from(JSON.stringify(header) + "\n"), patch]));
  }),
  stage: async (input, timeoutMs) => {
    const stager = createHoldoutStager(join(acquisition, "git"), { stagePath: stage, limits: { timeoutMs } });
    try {
      await stager(input);
    } catch (error) {
      conflict = isHoldoutOverlayConflict(error);
      throw error;
    }
    staged = true;
    inspectStage = async () => {
      assert(input.files.length > 0);
      for (const { path, content } of input.files) {
        const file = await open(join(stage, path), constants.O_RDONLY | constants.O_NOFOLLOW);
        try {
          const info = await file.stat();
          assert(info.isFile());
          assert([0o644, 0o755].includes(info.mode & 0o777));
          assert.equal(await file.readFile("utf8"), content);
        } finally {
          await file.close();
        }
      }
      assert.equal(await readFile(join(stage, "sample.txt"), "utf8"), "candidate fixes the issue\n");
      const root = await readdir(stage);
      assert(root.length > 0);
      assert(!root.includes(".git"));
    };
    return stagePath;
  },
  retireAcquisition: () => rm(join(acquisition, "git"), { recursive: true, force: true }),
  docker: reserveLaunch => ({
    reserveLaunch,
    inspectLocalImage: () => Promise.resolve({ id: localID, repoDigests: ["fixture/image@" + imageDigest], volumes: [] }),
    create: async request => {
      creates++;
      assert(inspectStage);
      await inspectStage();
      assert.equal(request.config.Image, localID);
      assert.equal(request.config.HostConfig.NetworkMode, "none");
      assert.deepEqual(request.config.HostConfig.Mounts[0].Source, stagePath);
      assert.equal(request.config.HostConfig.Mounts[0].ReadOnly, true);
      return { id: "a".repeat(64) };
    },
    startAndWait: () => Promise.resolve({ kind: "test_completed", declaredCase: "passed", exitCode: 0 }),
  }),
});
assert.equal(status, 0);
if (expectation === "pass") {
  assert(staged);
  assert.equal(creates, 1);
} else {
  assert(conflict);
  assert.equal(creates, 0);
}
