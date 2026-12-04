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
      assert.equal(init.method, route === "bundle" ? "GET" : "POST");
      const headers = new Headers(init.headers);
      assert.deepEqual(Object.fromEntries(headers), {
        authorization: "Bearer " + token,
        "x-uzi-holdout-run": runId,
        "x-uzi-holdout-worker": workerId,
        "x-uzi-holdout-pod": env.UZI_POD_UID,
        "x-uzi-holdout-image": imageDigest,
        ...(route === "claim" ? {} : { "x-uzi-holdout-generation": "1" }),
        ...(route === "result" ? { "content-type": "application/json" } : {}),
      });
      switch (route) {
        case "claim":
          events.push(route);
          return options.claim?.() ?? claimReply();
        case "bundle":
          events.push(route);
          return options.bundle?.() ?? reply(200, bundle);
        case "launch":
          events.push(route);
          return options.launch?.() ?? reply(204);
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
        async startAndWait(id, input) {
          events.push("start");
          assert.equal(id, "f".repeat(64));
          assert.deepEqual(JSON.parse(input.toString()), { ...manifest, files: [] });
          options.onStart?.();
          return options.frame ?? { kind: "setup_failed" };
        },
      };
    },
    async acquire(input) {
      events.push("acquire");
      assert.deepEqual(input, { repoUrl, authorization, sha: commit });
    },
    async retireAcquisition() {
      events.push("retire-acquisition");
    },
    async stage(input, timeoutMs) {
      events.push("stage");
      assert.deepEqual(input, { commit, files: manifest.files });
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
