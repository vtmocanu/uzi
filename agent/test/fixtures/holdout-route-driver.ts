import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { setTimeout as sleep } from "node:timers/promises";
import { runHoldoutWorker } from "../../src/eval-holdout-worker.js";

const args = process.argv.slice(2);
const imageDigest = args[3]!;
const stagePath = "/var/lib/uzi-holdout/stage";
const baseSha = process.env.UZI_HOLDOUT_FIXTURE_BASE_SHA || "2".repeat(40);
const result = await runHoldoutWorker(args, process.env, {
  now: Date.now,
  readToken: path => readFile(path, "utf8"),
  fetch: globalThis.fetch,
  wait: (ms, signal) => sleep(ms, undefined, { signal }),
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
    inspectLocalImage: () => Promise.resolve({
      id: "sha256:" + "b".repeat(64), repoDigests: ["fixture/image@" + imageDigest], volumes: [],
    }),
    create: request => {
      assert.equal(request.config.HostConfig.NetworkMode, "none");
      assert.equal(request.config.HostConfig.Mounts[0].Source, stagePath);
      assert.equal(request.config.HostConfig.Mounts[0].ReadOnly, true);
      return Promise.resolve({ id: "a".repeat(64) });
    },
    startAndWait: (_id, input) => {
      assert.deepEqual(JSON.parse(input.toString()).files, []);
      if (process.env.UZI_HOLDOUT_FIXTURE_MISSING_DEPENDENCY === "1") {
        return Promise.resolve({ kind: "dependency_unavailable" });
      }
      return Promise.resolve({ kind: "test_completed", declaredCase: "failed", exitCode: 7 });
    },
  }),
});
process.exitCode = result;
