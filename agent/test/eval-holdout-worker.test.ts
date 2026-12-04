import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mkdir, mkdtemp, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { runHoldoutWorker } from "../src/eval-holdout-worker.js";

type Deps = NonNullable<Parameters<typeof runHoldoutWorker>[2]>;
type Frame = Awaited<ReturnType<ReturnType<Deps["docker"]>["startAndWait"]>>;
const attemptId = "aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa";
const runId = "bbbbbbbb-1111-4111-8111-bbbbbbbbbbbb";
const workerId = "cccccccc-1111-4111-8111-cccccccccccc";
const imageDigest = "sha256:" + "d".repeat(64);
const imageId = "sha256:" + "e".repeat(64);
const commit = "c".repeat(40);
const repoUrl = "https://forge.example/org/repo.git";
const authorization = "Basic " + Buffer.from("bot:fixture").toString("base64");
const token = "fixture-join-token";
const env = {
  UZI_API_URL: "https://api.example/",
  UZI_WORKER_TOKEN_FILE: "/run/worker-token",
  UZI_POD_UID: "pod-fixture-uid",
  DOCKER_HOST: "unix:///run/dind/docker.sock",
};
const args = [attemptId, runId, workerId, imageDigest];
const trialProtocol = "eval_holdout_v2";
const trialArgs = [...args, trialProtocol];
const trialPatch = Buffer.from([0x61, 0x0a, 0xff, 0x0a]);
const proof = {
  attempt_id: attemptId,
  artifact_receipt_id: "dddddddd-1111-4111-8111-dddddddddddd",
  artifact_digest: "a".repeat(64),
  tree_sha: "b".repeat(40),
};
const manifest = {
  version: 1,
  image_digest: imageDigest,
  files: [{ path: "checks/overlay", content: "fixture" }],
  build_argv: ["build"],
  test_argv: ["test"],
  assertion: "suite.case",
};
const bundle = JSON.stringify(manifest);
const receipt = {
  attempt_id: attemptId,
  run_id: runId,
  worker_id: workerId,
  owner_id: attemptId,
  repo_id: attemptId,
  eval_id: attemptId,
  version: 1,
  image_digest: imageDigest,
  claim_generation: 1,
  base_sha: commit,
  bundle_digest: createHash("sha256").update(bundle).digest("hex"),
  source: { repo_url: repoUrl, authorization },
};

function reply(status: number, body?: string, headers = { "cache-control": "no-store" }) {
  return new Response(body, { status, headers: { "content-type": "application/json", ...headers } });
}

function fixture(options: {
  frame?: Frame;
  onStart?: () => void;
  claim?: () => Response;
  bundle?: () => Response;
  launch?: () => Response;
  trial?: boolean;
  patch?: Buffer;
  artifact?: () => Response;
  proof?: () => Response;
  image?: "missing" | "wrong-digest" | "volume" | "removed-during-fetch";
} = {}) {
  const events: string[] = [];
  const results: unknown[] = [];
  const deps: Deps = {
    now: Date.now,
    async readToken(path) {
      assert.equal(path, env.UZI_WORKER_TOKEN_FILE);
      return token;
    },
    async fetch(url, init) {
      const route = String(url).split("/").at(-1);
      assert.equal(String(url), `https://api.example/api/holdout-worker/${attemptId}/${route}`);
      assert.equal(init?.redirect, "error");
      assert.equal(init.cache, "no-store");
      assert.equal(init.credentials, "omit");
      assert.equal(init.method, route === "bundle" || route === "artifact" ? "GET" : "POST");
      const headers = new Headers(init.headers);
      assert.deepEqual(Object.fromEntries(headers), {
        authorization: "Bearer " + token,
        "x-uzi-holdout-run": runId,
        "x-uzi-holdout-worker": workerId,
        "x-uzi-holdout-pod": env.UZI_POD_UID,
        "x-uzi-holdout-image": imageDigest,
        ...(route === "claim" ? {} : { "x-uzi-holdout-generation": "1" }),
        ...(options.trial ? { "x-uzi-holdout-protocol": trialProtocol } : {}),
        ...(route === "result" || route?.endsWith("-verified") ? { "content-type": "application/json" } : {}),
      });
      switch (route) {
        case "claim":
          events.push(route);
          return options.claim?.() ?? (options.trial ? trialClaimReply(options.patch) : claimReply());
        case "artifact":
          events.push(route);
          return options.artifact?.() ?? artifactReply(options.patch);
        case "artifact-verified":
        case "stage-verified":
          events.push(route);
          assert.deepEqual(JSON.parse(String(init.body)), proof);
          return options.proof?.() ?? reply(204);
        case "bundle":
          events.push(route);
          return options.bundle?.() ?? reply(200, bundle);
        case "launch":
          events.push(route);
          return options.launch?.() ?? (options.trial ? reply(200, JSON.stringify({ local_image_id: imageId })) : reply(204));
        case "result":
          events.push(route);
          results.push(JSON.parse(String(init.body)));
          return reply(204);
        default:
          throw new Error("Unexpected route");
      }
    },
    async wait(ms, signal) {
      assert.equal(ms, 1000);
      signal.throwIfAborted();
      events.push("wait");
    },
    docker(reserveLaunch) {
      let inspections = 0;
      return {
        reserveLaunch,
        async inspectLocalImage(ref) {
          events.push("inspect");
          assert.equal(ref, imageDigest);
          inspections++;
          const missing = options.image === "missing" || (options.image === "removed-during-fetch" && inspections > 1);
          return missing ? null : {
            id: imageId,
            repoDigests: ["registry.example/image@" + (options.image === "wrong-digest" ? imageId : imageDigest)],
            volumes: options.image === "volume" ? ["/image-volume"] : [],
          };
        },
        async create(spec) {
          events.push("create");
          assert.equal(spec.config.Image, imageId);
          return { id: "f".repeat(64) };
        },
        async startAndWait(id, input, _signal, trial) {
          events.push("start");
          assert.equal(id, "f".repeat(64));
          assert.equal(trial, options.trial ? true : undefined);
          assert.deepEqual(JSON.parse(input.toString()), { ...manifest, files: [] });
          options.onStart?.();
          return options.frame ?? { kind: "setup_failed" };
        },
      };
    },
    async acquire(input) {
      events.push("acquire");
      assert.deepEqual(input, {
        repoUrl, authorization, sha: commit,
        ...(options.trial ? { treeSha: proof.tree_sha, patch: options.patch ?? trialPatch } : {}),
      });
    },
    async retireAcquisition() {
      events.push("retire-acquisition");
    },
    async stage(input, timeoutMs) {
      events.push("stage");
      assert.deepEqual(input, {
        commit, files: manifest.files, ...(options.trial ? { treeSha: proof.tree_sha } : {}),
      });
      assert.ok(timeoutMs > 0 && timeoutMs <= 120_000);
      return "/var/lib/uzi-holdout/stage";
    },
  };
  return { deps, events, results };
}

function claimReply(overrides: Record<string, unknown> = {}) {
  return reply(200, JSON.stringify({
    ...receipt, deadline_at: new Date(Date.now() + 298_000).toISOString(), ...overrides,
  }));
}

function trialClaimReply(patch: Buffer = trialPatch, overrides: Record<string, unknown> = {}) {
  const { source: _source, ...common } = receipt;
  return reply(200, JSON.stringify({
    ...common,
    ...proof,
    trial: true,
    trial_id: "eeeeeeee-1111-4111-8111-eeeeeeeeeeee",
    patch_sha: createHash("sha256").update(patch).digest("hex"),
    local_image_id: imageId,
    deadline_at: new Date(Date.now() + 298_000).toISOString(),
    ...overrides,
  }));
}


function artifactReply(patch: Buffer = trialPatch, line = JSON.stringify({ repo_url: repoUrl, authorization }) + "\n") {
  return new Response(new Uint8Array(Buffer.concat([Buffer.from(line), patch])), {
    status: 200,
    headers: {
      "cache-control": "no-store",
      "content-type": "application/octet-stream",
    },
  });
}

const completed = (exitCode: number, declaredCase: "passed" | "failed" | "invalid"): Frame =>
  ({ kind: "test_completed", exitCode, declaredCase });

test("executes exactly one stage and reservation and submits only fixed launcher evidence", async () => {
  for (const [frame, expected] of [
    [completed(1, "failed"), { verdict: "red", evidence: { build_succeeded: true, exit_code: 1, declared_case: "failed" } }],
    [completed(0, "passed"), { verdict: "green", evidence: { build_succeeded: true, exit_code: 0, declared_case: "passed" } }],
    [completed(0, "failed"), { verdict: "ungradable", reason: "inconsistent_result", evidence: { build_succeeded: true, exit_code: 0, declared_case: "failed" } }],
    [completed(1, "passed"), { verdict: "ungradable", reason: "inconsistent_result", evidence: { build_succeeded: true, exit_code: 1, declared_case: "passed" } }],
    [completed(1, "invalid"), { verdict: "ungradable", reason: "base_setup_failed", evidence: { build_succeeded: true, exit_code: 1, declared_case: "invalid" } }],
    [{ kind: "setup_failed" } as const, { verdict: "ungradable", reason: "base_setup_failed" }],
  ] as const) {
    const { deps, events, results } = fixture({ frame });
    assert.equal(await runHoldoutWorker(args, env, deps), 0);
    assert.deepEqual(events, ["claim", "inspect", "acquire", "inspect", "bundle", "stage", "retire-acquisition", "launch", "create", "start", "result"]);
    assert.equal(results.length, 1);
    const { elapsed_ms, ...outcome } = results[0] as { elapsed_ms: number };
    assert.ok(Number.isInteger(elapsed_ms) && elapsed_ms >= 0 && elapsed_ms <= 180_000);
    assert.deepEqual(outcome, expected);
  }
});

const trialPreparation = [
  "claim", "inspect", "artifact", "acquire", "inspect", "artifact-verified", "bundle", "stage",
  "retire-acquisition", "stage-verified",
];

test("V2 binds the frozen patch, stage proofs and launch grant before emitting typed results", async () => {
  for (const [frame, expected] of [
    [completed(0, "passed"), { verdict: "pass", evidence: { build_succeeded: true, exit_code: 0, declared_case: "passed" } }],
    [completed(1, "failed"), { verdict: "fail", evidence: { build_succeeded: true, exit_code: 1, declared_case: "failed" } }],
    [completed(0, "failed"), { verdict: "ungradable", reason: "inconsistent_result", evidence: { build_succeeded: true, exit_code: 0, declared_case: "failed" } }],
    [completed(1, "invalid"), { verdict: "ungradable", reason: "setup_failed", evidence: { build_succeeded: true, exit_code: 1, declared_case: "invalid" } }],
    [{ kind: "compile_failed" }, { verdict: "fail", reason: "compile_failed", evidence: { build_failure: "compile_failed" } }],
    [{ kind: "dependency_unavailable" }, { verdict: "ungradable", reason: "dependency_unavailable", evidence: { build_failure: "dependency_unavailable" } }],
    [{ kind: "oom" }, { verdict: "ungradable", reason: "oom" }],
    [{ kind: "setup_failed" }, { verdict: "ungradable", reason: "setup_failed" }],
  ] as const) {
    const { deps, events, results } = fixture({ trial: true, frame });
    assert.equal(await runHoldoutWorker(trialArgs, env, deps), 0);
    assert.deepEqual(events, [...trialPreparation, "launch", "create", "start", "result"]);
    assert.equal(results.length, 1);
    const { elapsed_ms, ...outcome } = results[0] as { elapsed_ms: number };
    assert.ok(Number.isInteger(elapsed_ms) && elapsed_ms >= 0 && elapsed_ms <= 180_000);
    assert.deepEqual(outcome, expected);
  }
});

test("V2 execution timeout takes precedence over late passing evidence", async t => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const { deps, events, results } = fixture({
    trial: true,
    onStart: () => t.mock.timers.tick(180_000),
    frame: completed(0, "passed"),
  });
  assert.equal(await runHoldoutWorker(trialArgs, env, deps), 0);
  assert.deepEqual(events, [...trialPreparation, "launch", "create", "start", "result"]);
  assert.deepEqual(results, [{ verdict: "ungradable", reason: "timeout", elapsed_ms: 180_000 }]);
});

test("V2 accepts empty frozen patches and rejects tampering before acquisition", async () => {
  const empty = fixture({ trial: true, patch: Buffer.alloc(0) });
  assert.equal(await runHoldoutWorker(trialArgs, env, empty.deps), 0);
  assert.deepEqual(empty.events, [...trialPreparation, "launch", "create", "start", "result"]);

  const tampered = fixture({ trial: true, artifact: () => artifactReply(Buffer.from("different")) });
  assert.equal(await runHoldoutWorker(trialArgs, env, tampered.deps), 0);
  assert.deepEqual(tampered.events, ["claim", "inspect", "artifact", "result"]);
  assert.deepEqual(tampered.results, [{ verdict: "ungradable", reason: "setup_failed", elapsed_ms: 0 }]);

  const maxPatch = fixture({ trial: true, patch: Buffer.alloc(2 * 1024 ** 2) });
  assert.equal(await runHoldoutWorker(trialArgs, env, maxPatch.deps), 0);
  assert(maxPatch.events.includes("acquire"));

  for (const line of ["", " ".repeat(16 * 1024) + "\n"]) {
    const malformed = fixture({ trial: true, artifact: () => artifactReply(Buffer.from("undelimited patch"), line) });
    assert.equal(await runHoldoutWorker(trialArgs, env, malformed.deps), 1);
    assert.deepEqual(malformed.events, ["claim", "inspect", "artifact"]);
  }

  const oversized = fixture({ trial: true, artifact: () => artifactReply(Buffer.alloc(2 * 1024 ** 2 + 1)) });
  assert.equal(await runHoldoutWorker(trialArgs, env, oversized.deps), 1);
  assert.deepEqual(oversized.events, ["claim", "inspect", "artifact"]);
});

test("V2 rejects mixed receipts, unknown images, refused proofs and mismatched launch grants", async () => {
  const mixed = fixture({ trial: true, claim: () => trialClaimReply(trialPatch, { source: receipt.source }) });
  assert.equal(await runHoldoutWorker(trialArgs, env, mixed.deps), 1);
  assert.deepEqual(mixed.events, ["claim"]);

  const anotherImage = "sha256:" + "f".repeat(64);
  const localMismatch = fixture({ trial: true, claim: () => trialClaimReply(trialPatch, { local_image_id: anotherImage }) });
  assert.equal(await runHoldoutWorker(trialArgs, env, localMismatch.deps), 0);
  assert.deepEqual(localMismatch.events, ["claim", "inspect", "result"]);

  const earlyRefusal = fixture({ trial: true, proof: () => reply(409) });
  assert.equal(await runHoldoutWorker(trialArgs, env, earlyRefusal.deps), 1);
  assert.deepEqual(earlyRefusal.events, trialPreparation.slice(0, 6));

  let proofCount = 0;
  const lateRefusal = fixture({ trial: true, proof: () => reply(++proofCount === 1 ? 204 : 409) });
  assert.equal(await runHoldoutWorker(trialArgs, env, lateRefusal.deps), 1);
  assert.deepEqual(lateRefusal.events, trialPreparation);

  const unapproved = fixture({ trial: true, launch: () => reply(200, JSON.stringify({ local_image_id: anotherImage })) });
  assert.equal(await runHoldoutWorker(trialArgs, env, unapproved.deps), 1);
  assert.deepEqual(unapproved.events, [...trialPreparation, "launch"]);
});

test("uses the reserved result window after the preparation deadline has passed", async () => {
  let clock = Date.now();
  const { deps, events } = fixture({
    claim: () => claimReply({ deadline_at: new Date(clock + 10_000).toISOString() }),
    frame: completed(0, "passed"),
    onStart: () => { clock += 11_000; },
  });
  assert.equal(await runHoldoutWorker(args, env, { ...deps, now: () => clock }), 0);
  assert.deepEqual(events, ["claim", "inspect", "acquire", "inspect", "bundle", "stage", "retire-acquisition", "launch", "create", "start", "result"]);
});

test("waits only on definitive pre-claim responses and bounds the number of attempts", async () => {
  const replies = [
    reply(401),
    reply(409, '{"reason":"instance_intake_paused"}'),
    reply(409, '{"reason":"holdout_placement_busy"}'),
  ];
  const { deps, events } = fixture({ claim: () => replies.shift() ?? claimReply() });
  assert.equal(await runHoldoutWorker(args, env, deps), 0);
  assert.deepEqual(events.slice(0, 8), ["claim", "wait", "claim", "wait", "claim", "wait", "claim", "inspect"]);
  const busy = fixture({ claim: () => reply(409, '{"reason":"holdout_placement_busy"}') });
  assert.equal(await runHoldoutWorker(args, env, busy.deps), 1);
  assert.equal(busy.events.length, 119);
  assert.equal(busy.events.at(-1), "claim");
});

test("an uncertain claim or an inexact receipt stops the pod without proceeding", async () => {
  for (const claim of [
    () => { throw new Error("lost reply"); },
    () => reply(409, '{"error":"holdout custody refused"}'),
    () => reply(401, undefined, { "cache-control": "public" }),
    () => reply(307),
    () => reply(200, "x".repeat(16 * 1024 + 1)),
    () => claimReply({ worker_id: attemptId }),
    () => claimReply({ claim_generation: 2 }),
    () => claimReply({ deadline_at: "2025-01-01T00:00:00Z" }),
  ]) {
    const { deps, events, results } = fixture({ claim });
    assert.equal(await runHoldoutWorker(args, env, deps), 1);
    assert.deepEqual(events, ["claim"]);
    assert.deepEqual(results, []);
  }
});

test("refuses missing, unapproved, and volume-bearing images before both acquisition and bundle release", async () => {
  for (const image of ["missing", "wrong-digest", "volume"] as const) {
    const { deps, events } = fixture({ image });
    assert.equal(await runHoldoutWorker(args, env, deps), 0);
    assert.deepEqual(events, ["claim", "inspect", "result"]);
  }
});

test("refuses bundle release if the preloaded image disappears during acquisition", async () => {
  const { deps, events } = fixture({ image: "removed-during-fetch" });
  assert.equal(await runHoldoutWorker(args, env, deps), 0);
  assert.deepEqual(events, ["claim", "inspect", "acquire", "inspect", "result"]);
});

test("the worker removes its acquired Git tree before reserving launch", async t => {
  const acquisition = await mkdtemp(join(tmpdir(), "holdout-acquisition-"));
  t.after(() => rm(acquisition, { recursive: true, force: true }));
  const gitPath = join(acquisition, "git");
  await mkdir(join(gitPath, "objects"), { recursive: true });
  await writeFile(join(gitPath, "objects", "fixture"), "private fixture");

  const { deps, events } = fixture();
  delete deps.retireAcquisition;
  const fetch = deps.fetch;
  deps.fetch = async (url, init) => {
    if (String(url).endsWith("/launch")) {
      await assert.rejects(stat(gitPath), { code: "ENOENT" });
    }
    return fetch(url, init);
  };
  assert.equal(await runHoldoutWorker(args, env, deps, gitPath), 0);
  assert.ok(events.includes("start"));
});

test("a failed acquisition retirement prevents launch", async () => {
  const { deps, events, results } = fixture();
  deps.retireAcquisition = async () => {
    events.push("retire-acquisition");
    throw new Error("retirement failed");
  };
  assert.equal(await runHoldoutWorker(args, env, deps), 0);
  assert.deepEqual(events, ["claim", "inspect", "acquire", "inspect", "bundle", "stage", "retire-acquisition", "result"]);
  assert.equal((results[0] as { reason: string }).reason, "base_setup_failed");
});

test("a refused or ambiguous launch or bundle response never starts a container or submits a result", async () => {
  for (const launch of [() => reply(409), () => { throw new Error("lost reply"); }]) {
    const { deps, events } = fixture({ launch });
    assert.equal(await runHoldoutWorker(args, env, deps), 1);
    assert.deepEqual(events, ["claim", "inspect", "acquire", "inspect", "bundle", "stage", "retire-acquisition", "launch"]);
  }
  for (const bundle of [
    () => reply(401),
    () => reply(200, "oversized".repeat(256 * 1024)),
    () => reply(200, "{}", { "cache-control": "public" }),
  ]) {
    const { deps, events } = fixture({ bundle });
    assert.equal(await runHoldoutWorker(args, env, deps), 1);
    assert.deepEqual(events, ["claim", "inspect", "acquire", "inspect", "bundle"]);
  }
});

test("rejects a wrong bundle hash before staging", async () => {
  const { deps, events, results } = fixture({ bundle: () => reply(200, "{}") });
  assert.equal(await runHoldoutWorker(args, env, deps), 0);
  assert.deepEqual(events, ["claim", "inspect", "acquire", "inspect", "bundle", "result"]);
  assert.deepEqual(results, [{ verdict: "ungradable", reason: "base_setup_failed", elapsed_ms: 0 }]);
});

test("rejects untrusted invocation inputs and header injection before fetching", async () => {
  const { deps, events } = fixture();
  for (const [invocation, environment] of [
    [[...args, token], env],
    [args, { ...env, UZI_API_URL: "https://user:password@api.example/" }],
    [args, { ...env, DOCKER_HOST: "unix:///var/run/docker.sock" }],
    [args, { ...env, UZI_POD_UID: "pod\r\nX-Other: injected" }],
    [args, { ...env, UZI_POD_UID: "pod\n" }],
  ] as const) {
    assert.equal(await runHoldoutWorker(invocation, environment, deps), 1);
  }
  assert.equal(await runHoldoutWorker(args, env, { ...deps, readToken: async () => "bad\r\nvalue" }), 1);
  assert.deepEqual(events, []);
});
