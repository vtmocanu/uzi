import assert from "node:assert/strict";
import { test } from "node:test";

import { createHoldoutRunner } from "../src/eval-holdout-runner.js";
import type { HoldoutDockerClient } from "../src/eval-holdout-runner.js";

const digest = `sha256:${"a".repeat(64)}`;
const imageDigest = `registry.example/offline/test@${digest}`;
const image = { id: `sha256:${"b".repeat(64)}`, repoDigests: [imageDigest], volumes: [] };
const container = { id: "c".repeat(64) };
const manifest = {
  version: 1,
  image_digest: digest,
  build_argv: ["build"],
  test_argv: ["test", "{UZI_JUNIT_PATH}"],
  assertion: "suite.case",
  files: [{ path: "sentinel.txt", content: "stage-only contents" }],
} as const;
const input = {
  manifest,
  imageDigest,
  stagePath: "/var/lib/uzi-holdout/stage",
  outerLimits: { cpuMillis: 1000, memoryBytes: 2_147_483_648, pids: 128 },
};
const red = { kind: "test_completed", declaredCase: "failed", exitCode: 1 } as const;
const setupFailed = { verdict: "base_setup_failed", cleanup: null };
type Outcome = Awaited<ReturnType<HoldoutDockerClient["startAndWait"]>>;

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((accept, decline) => {
    resolve = accept;
    reject = decline;
  });
  return { promise, resolve, reject };
}

function fakeDocker(overrides: Partial<HoldoutDockerClient> = {}) {
  const calls: string[] = [];
  const requests: Parameters<HoldoutDockerClient["create"]>[0][] = [];
  let reserved = false;
  const docker: HoldoutDockerClient = {
    async reserveLaunch(signal) {
      signal.throwIfAborted();
      if (reserved) return false;
      reserved = true;
      return true;
    },
    async inspectLocalImage(reference, signal) {
      calls.push("inspect");
      return overrides.inspectLocalImage ? overrides.inspectLocalImage(reference, signal) : image;
    },
    async create(request, signal) {
      calls.push("create");
      requests.push(request);
      return overrides.create ? overrides.create(request, signal) : container;
    },
    async startAndWait(id, launcherInput, signal) {
      calls.push("start");
      assert.equal(id, container.id);
      return overrides.startAndWait ? overrides.startAndWait(id, launcherInput, signal) : red;
    },
  };
  return { docker, calls, requests };
}

test("creates with the fixed policy and locally inspected immutable image ID", async () => {
  const { docker, calls, requests } = fakeDocker({
    async inspectLocalImage(reference) {
      assert.equal(reference, imageDigest);
      return image;
    },
  });
  const result = await createHoldoutRunner(docker)(input);
  const request = requests[0];
  assert.ok(request);
  assert.match(request.name, /^uzi-holdout-[0-9a-f-]{36}$/);
  assert.deepEqual(result, {
    verdict: "base_red",
    cleanup: { kind: "reconcile_container", name: request.name },
  });
  assert.deepEqual(calls, ["inspect", "create", "start"]);
  assert.deepEqual(request, {
    name: request.name,
    seccomp: "docker-default",
    config: {
      Image: image.id,
      User: "65532:65532",
      Entrypoint: ["/usr/local/bin/uzi-holdout-launcher"],
      Cmd: [],
      Healthcheck: { Test: ["NONE"] },
      AttachStdin: true,
      AttachStdout: true,
      AttachStderr: true,
      OpenStdin: true,
      StdinOnce: true,
      Tty: false,
      WorkingDir: "/stage",
      Env: ["PATH=/usr/local/bin:/usr/bin:/bin"],
      HostConfig: {
        Mounts: [{
          Type: "bind",
          Source: "/var/lib/uzi-holdout/stage",
          Target: "/stage",
          ReadOnly: true,
          BindOptions: { Propagation: "rprivate", ReadOnlyForceRecursive: true },
        }],
        Tmpfs: { "/scratch": "rw,nosuid,nodev,uid=65532,gid=65532,mode=0700,size=536870912" },
        Init: false,
        AutoRemove: false,
        NetworkMode: "none",
        IpcMode: "none",
        PidMode: "",
        Privileged: false,
        ReadonlyRootfs: true,
        SecurityOpt: ["no-new-privileges"],
        CapDrop: ["ALL"],
        LogConfig: { Type: "none" },
      },
    },
  });
});

test("accepts the bare digest with matching local repository evidence", async () => {
  const { docker, calls } = fakeDocker();
  const result = await createHoldoutRunner(docker)({ ...input, imageDigest: digest });
  assert.equal(result.verdict, "base_red");
  assert.deepEqual(calls, ["inspect", "create", "start"]);
});

test("rejects a tag and a non-normalized stage before contacting Docker", async () => {
  for (const candidate of [
    { ...input, imageDigest: "registry.example/offline/test:latest" },
    { ...input, stagePath: "/private/attempt/../stage" },
    { ...input, stagePath: "/" },
    { ...input, stagePath: "/run/dind" },
  ]) {
    const { docker, calls } = fakeDocker();
    assert.deepEqual(await createHoldoutRunner(docker)(candidate), setupFailed);
    assert.deepEqual(calls, []);
  }
});

test("requires positive outer limits within each bound", async () => {
  for (const change of [
    { cpuMillis: 0 }, { cpuMillis: 1001 }, { cpuMillis: Number.NaN },
    { memoryBytes: 0 }, { memoryBytes: 2_147_483_649 },
    { pids: 0 }, { pids: 129 }, { pids: 1.5 },
  ]) {
    const { docker, calls } = fakeDocker();
    const outerLimits = { ...input.outerLimits, ...change };
    assert.deepEqual(await createHoldoutRunner(docker)({ ...input, outerLimits }), setupFailed);
    assert.deepEqual(calls, []);
  }
});

test("refuses absent or mismatching images and inherited volumes", async () => {
  for (const inspected of [
    null,
    { ...image, repoDigests: [] },
    { ...image, repoDigests: [`other.example/image@${digest}`] },
    { ...image, id: "offline/test:latest" },
    { ...image, volumes: ["/data"] },
  ]) {
    const { docker, calls } = fakeDocker({ async inspectLocalImage() { return inspected; } });
    assert.deepEqual(await createHoldoutRunner(docker)(input), setupFailed);
    assert.deepEqual(calls, ["inspect"]);
  }
});

test("classifies only the typed launcher result and keeps cleanup intent", async () => {
  const cases: ReadonlyArray<readonly [Outcome, string]> = [
    [red, "base_red"],
    [{ kind: "test_completed", declaredCase: "passed", exitCode: 0 }, "base_green"],
    [{ kind: "test_completed", declaredCase: "passed", exitCode: 1 }, "inconsistent_result"],
    [{ kind: "test_completed", declaredCase: "failed", exitCode: 0 }, "inconsistent_result"],
    [{ kind: "test_completed", declaredCase: "invalid", exitCode: 1 }, "base_setup_failed"],
    [{ kind: "test_completed", declaredCase: "failed", exitCode: -1 }, "base_setup_failed"],
    [{ kind: "setup_failed" }, "base_setup_failed"],
  ];
  for (const [evidence, verdict] of cases) {
    const { docker, requests } = fakeDocker({ async startAndWait() { return evidence; } });
    const result = await createHoldoutRunner(docker)(input);
    assert.deepEqual(result, {
      verdict,
      cleanup: { kind: "reconcile_container", name: requests[0]?.name },
    });
  }
});

test("reserves once before any asynchronous launch step", async () => {
  const ready = deferred<typeof image>();
  const { docker, calls } = fakeDocker({ inspectLocalImage: () => ready.promise });
  const run = createHoldoutRunner(docker);
  const first = run(input);
  assert.deepEqual(await run(input), setupFailed);
  assert.deepEqual(calls, ["inspect"]);
  ready.resolve(image);
  assert.equal((await first).verdict, "base_red");
  assert.deepEqual(await run(input), setupFailed);
  assert.deepEqual(calls, ["inspect", "create", "start"]);
});

test("two runners for the same pod share the launch reservation", async () => {
  const { docker, requests } = fakeDocker();
  const results = await Promise.all([createHoldoutRunner(docker)(input), createHoldoutRunner(docker)(input)]);
  assert.equal(requests.length, 1);
  assert.deepEqual(results.map((result) => result.verdict).sort(), ["base_red", "base_setup_failed"]);
});

test("pre-abort consumes the reservation without contacting Docker", async () => {
  const { docker, calls } = fakeDocker();
  const run = createHoldoutRunner(docker);
  assert.deepEqual(await run({ ...input, signal: AbortSignal.abort() }), setupFailed);
  assert.deepEqual(await run(input), setupFailed);
  assert.deepEqual(calls, []);
});

test("abort during inspect returns before the reply and prevents later create", async () => {
  const ready = deferred<typeof image>();
  const controller = new AbortController();
  const { docker, calls } = fakeDocker({ inspectLocalImage: () => ready.promise });
  const pending = createHoldoutRunner(docker)({ ...input, signal: controller.signal });
  controller.abort();
  assert.deepEqual(await pending, setupFailed);
  ready.resolve(image);
  await new Promise<void>((resolve) => setImmediate(resolve));
  assert.deepEqual(calls, ["inspect"]);
});

test("abort during create returns cleanup intent before a late reply", async () => {
  for (const lateFailure of [false, true]) {
    const entered = deferred<AbortSignal>();
    const reply = deferred<typeof container>();
    const controller = new AbortController();
    const { docker, calls, requests } = fakeDocker({
      create(_request, signal) {
        entered.resolve(signal);
        return reply.promise;
      },
    });
    const run = createHoldoutRunner(docker);
    const pending = run({ ...input, trial: true, signal: controller.signal });
    const signal = await entered.promise;
    controller.abort();
    assert.equal(signal.aborted, true);
    assert.deepEqual(await pending, {
      verdict: "base_setup_failed",
      cleanup: { kind: "reconcile_container", name: requests[0]?.name },
    });
    // Even before the uncertain create is reconciled, this runner cannot
    // reserve or create a replacement.
    assert.deepEqual(await run({ ...input, trial: true }), { verdict: "base_setup_failed", cleanup: null });
    if (lateFailure) reply.reject(new Error("create response lost"));
    else reply.resolve(container);
    await new Promise<void>((resolve) => setImmediate(resolve));
    assert.deepEqual(calls, ["inspect", "create"]);
  }
});

test("ambiguous create failure still requests reconciliation", async () => {
  const { docker, calls, requests } = fakeDocker({
    async create() { throw new Error("create response lost"); },
  });
  const result = await createHoldoutRunner(docker)(input);
  assert.deepEqual(result, {
    verdict: "base_setup_failed",
    cleanup: { kind: "reconcile_container", name: requests[0]?.name },
  });
  assert.deepEqual(calls, ["inspect", "create"]);
});

test("rejects missing container identity before start and preserves cleanup intent", async () => {
  const { docker, calls, requests } = fakeDocker({
    async create() { return { id: "" }; },
  });
  assert.deepEqual(await createHoldoutRunner(docker)(input), {
    verdict: "base_setup_failed",
    cleanup: { kind: "reconcile_container", name: requests[0]?.name },
  });
  assert.deepEqual(calls, ["inspect", "create"]);
});

test("the 180-second deadline aborts an in-flight launcher and returns cleanup intent", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const entered = deferred<AbortSignal>();
  const reply = deferred<Outcome>();
  const { docker, requests } = fakeDocker({
    startAndWait(_id, _launcherInput, signal) {
      entered.resolve(signal);
      return reply.promise;
    },
  });
  const pending = createHoldoutRunner(docker)(input);
  const signal = await entered.promise;
  t.mock.timers.tick(179_999);
  assert.equal(signal.aborted, false);
  t.mock.timers.tick(1);
  assert.equal(signal.aborted, true);
  assert.deepEqual(await pending, {
    verdict: "base_setup_failed",
    cleanup: { kind: "reconcile_container", name: requests[0]?.name },
  });
  reply.resolve(red);
});

test("trial execution times out only after launch authority returns", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  let now = 0;
  t.mock.method(performance, "now", () => now);
  const requesting = deferred<AbortSignal>();
  const grant = deferred<boolean>();
  const running = deferred<AbortSignal>();
  const reply = deferred<Outcome>();
  const { docker, requests } = fakeDocker({
    startAndWait(_id, _launcherInput, signal) {
      running.resolve(signal);
      return reply.promise;
    },
  });
  docker.reserveLaunch = (signal) => {
    requesting.resolve(signal);
    return grant.promise;
  };

  const pending = createHoldoutRunner(docker)({ ...input, trial: true });
  const prelaunch = await requesting.promise;
  t.mock.timers.tick(180_000);
  assert.equal(prelaunch.aborted, false);
  assert.equal(requests.length, 0);
  now = 3_500;
  grant.resolve(true);
  const execution = await running.promise;
  t.mock.timers.tick(176_499);
  assert.equal(execution.aborted, false);
  t.mock.timers.tick(1);
  assert.equal(execution.aborted, true);
  assert.deepEqual(await pending, {
    verdict: "timeout",
    cleanup: { kind: "reconcile_container", name: requests[0]?.name },
  });
  reply.resolve(red);
});

test("trial completion uses the monotonic deadline even before the abort callback", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  let now = 0;
  t.mock.method(performance, "now", () => now);
  for (const [completedAt, verdict] of [[179_999, "base_green"], [180_001, "timeout"]] as const) {
    now = 0;
    const { docker } = fakeDocker({
      async startAndWait(_id, _input, signal) {
        now = completedAt;
        assert.equal(signal.aborted, false);
        return { kind: "test_completed", exitCode: 0, declaredCase: "passed" };
      },
    });
    const result = await createHoldoutRunner(docker)({ ...input, trial: true });
    assert.equal(result.verdict, verdict);
  }
});

test("sends only bounded execution metadata to the launcher", async () => {
  const { docker, calls } = fakeDocker({
    async startAndWait(_id, payload) {
      assert.deepEqual(JSON.parse(payload.toString("utf8")), { ...manifest, files: [] });
      return red;
    },
  });
  assert.equal((await createHoldoutRunner(docker)(input)).verdict, "base_red");
  calls.length = 0;
  assert.deepEqual(await createHoldoutRunner(docker)({
    ...input, manifest: { ...manifest, assertion: "é".repeat(1024 ** 2) },
  }), setupFailed);
  assert.deepEqual(calls, []);
});

test("refuses a lookup digest different from the manifest digest", async () => {
  const { docker, calls } = fakeDocker();
  assert.deepEqual(await createHoldoutRunner(docker)({
    ...input, imageDigest: `sha256:${"d".repeat(64)}`,
  }), setupFailed);
  assert.deepEqual(calls, []);
});
