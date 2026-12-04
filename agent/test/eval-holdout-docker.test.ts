import assert from "node:assert/strict";
import { mkdir, mkdtemp, rm } from "node:fs/promises";
import { createServer } from "node:http";
import type { Socket } from "node:net";
import { relative, resolve } from "node:path";
import { test } from "node:test";
import type { TestContext } from "node:test";
import { createHoldoutDockerClient } from "../src/eval-holdout-docker.js";
import type { HoldoutDockerClient } from "../src/eval-holdout-runner.js";
import { createHoldoutRunner } from "../src/eval-holdout-runner.js";

const digest = `sha256:${"a".repeat(64)}`;
const imageId = `sha256:${"b".repeat(64)}`;
const repoDigest = `example.invalid/test@${digest}`;
const containerId = "c".repeat(64);
const container = `/containers/${containerId}`;
const manifest = {
  version: 1,
  image_digest: digest,
  build_argv: ["build"],
  test_argv: ["test", "{UZI_JUNIT_PATH}"],
  assertion: "suite.case",
} as const;
const payload = Buffer.from(JSON.stringify({ ...manifest, files: [] }));
const good = '{"kind":"test_completed","exitCode":7,"declaredCase":"failed"}\n';

function packet(value: string | Buffer, stream = 1) {
  const body = Buffer.from(value);
  const header = Buffer.alloc(8);
  header[0] = stream;
  header.writeUInt32BE(body.length, 4);
  return Buffer.concat([header, body]);
}

function createdEvidence(
  name: string, { HostConfig, ...Config }: Omit<Parameters<HoldoutDockerClient["create"]>[0]["config"], "Env">
    & { Env: readonly string[] },
) {
  return {
    Id: containerId,
    Name: "/" + name,
    Image: Config.Image,
    Path: Config.Entrypoint[0],
    Args: [],
    State: { Status: "created" },
    Config: { ...Config, Cmd: null, Volumes: null },
    HostConfig: {
      ...HostConfig,
      RestartPolicy: { Name: "no", MaximumRetryCount: 0 },
      Runtime: "runc",
    },
    Mounts: [{
      Type: "bind",
      Source: HostConfig.Mounts[0].Source,
      Destination: "/stage",
      RW: false,
      Propagation: "rprivate",
    }],
  };
}

async function endpoint(t: TestContext, options: {
  readonly output?: Buffer;
  readonly waitExit?: number;
  readonly rootless?: boolean;
  readonly effective?: (evidence: ReturnType<typeof createdEvidence>) => unknown;
  readonly inspectStatus?: number;
  readonly onStdinEOF?: () => void;
  readonly oom?: boolean;
  readonly inspectedExit?: number;
  readonly inspectedContainer?: string;
  readonly attachStatus?: number;
  readonly duplicateImage?: boolean;
  readonly missingImage?: boolean;
  readonly seccomp?: string;
  readonly keepAttachOpen?: boolean;
  readonly imageEnv?: readonly string[];
  readonly loseCreateAck?: boolean;
  readonly mismatchedPinnedImage?: boolean;
} = {}) {
  const events: string[] = [];
  const sockets = new Set<Socket>();
  let createSpec: Parameters<HoldoutDockerClient["create"]>[0]["config"] | undefined;
  let name: string | undefined;
  let started = false;
  let input: Buffer | undefined;
  let exit: (() => void) | undefined;
  const exited = new Promise<void>((done) => { exit = done; });
  const image = { Id: imageId, RepoDigests: [repoDigest], Config: { Volumes: null, Env: options.imageEnv } };
  const server = createServer(async (req, res) => {
    const path = req.url?.replace(/^\/v1\.47/, "");
    function json(status: number, value: unknown) {
      res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(value));
    }
    if (req.method === "GET" && path === "/images/json?digests=1") {
      events.push("inventory");
      json(200, options.duplicateImage ? [image, { ...image, Id: digest }] : [image]);
    } else if (req.method === "GET" && (path === `/images/${encodeURIComponent(imageId)}/json`
      || path === `/images/${encodeURIComponent(repoDigest)}/json`)) {
      events.push("inspect image");
      const inspected = options.mismatchedPinnedImage && path === `/images/${encodeURIComponent(imageId)}/json`
        ? { ...image, Id: digest }
        : image;
      json(options.missingImage ? 404 : 200, inspected);
    } else if (req.method === "GET" && path === "/info") {
      events.push("info");
      json(200, {
        SecurityOptions: [
          options.seccomp ?? "name=seccomp,profile=builtin",
          ...(options.rootless === false ? [] : ["name=rootless"]),
        ],
      });
    } else if (req.method === "POST" && path?.startsWith("/containers/create?name=uzi-holdout-")) {
      events.push("create");
      name = new URLSearchParams(path.split("?")[1]).get("name") ?? undefined;
      const chunks: Buffer[] = [];
      for await (const chunk of req) chunks.push(chunk);
      createSpec = JSON.parse(Buffer.concat(chunks).toString());
      if (options.loseCreateAck) req.socket.destroy();
      else json(201, { Id: containerId, Warnings: [] });
    } else if (req.method === "POST" && path === `${container}/start`) {
      events.push("start");
      started = true;
      res.writeHead(204).end();
    } else if (req.method === "POST" && path === `${container}/wait?condition=not-running`) {
      await exited;
      events.push("wait reply");
      json(200, { StatusCode: options.waitExit ?? 0 });
    } else if (req.method === "GET" && path === `${container}/json` && !started && createSpec && name) {
      events.push("inspect created");
      const evidence = createdEvidence(name, createSpec);
      // Docker retains image defaults whose names are absent from the Create request.
      const createNames = new Set(createSpec.Env.map((entry) => entry.split("=")[0]));
      const inherited = (options.imageEnv ?? []).filter((entry) => !createNames.has(entry.split("=")[0]));
      const merged = { ...evidence, Config: { ...evidence.Config, Env: [...createSpec.Env, ...inherited] } };
      json(options.inspectStatus ?? 200, options.effective ? options.effective(merged) : merged);
    } else if (req.method === "GET" && path === `${container}/json`) {
      events.push("inspect exit");
      json(200, { Id: options.inspectedContainer ?? containerId, State: {
        Status: "exited", ExitCode: options.inspectedExit ?? 0, OOMKilled: options.oom ?? false, Error: "",
      } });
    } else {
      events.push(`unexpected ${req.method} ${req.url}`);
      json(500, {});
    }
  });
  server.on("connection", (socket) => {
    sockets.add(socket);
    socket.once("close", () => sockets.delete(socket));
    socket.on("error", () => socket.destroy());
  });
  server.on("upgrade", (req, socket) => {
    events.push(`attach ${req.method} ${req.url}`);
    if (options.attachStatus) {
      socket.end(`HTTP/1.1 ${options.attachStatus} Rejected\r\nContent-Length: 0\r\n\r\n`);
      return;
    }
    socket.allowHalfOpen = true;
    const chunks: Buffer[] = [];
    socket.on("data", (chunk: Buffer) => chunks.push(chunk));
    socket.once("end", () => {
      input = Buffer.concat(chunks);
      events.push("stdin EOF");
      options.onStdinEOF?.();
      if (options.keepAttachOpen) {
        if (options.output) socket.write(options.output);
        return;
      }
      const output = options.output ?? Buffer.concat([packet(good.slice(0, 19)), packet(good.slice(19))]);
      socket.write(output.subarray(0, 3));
      setImmediate(() => {
        events.push("evidence");
        socket.end(output.subarray(3), () => {
          events.push("tmpfs teardown", "exit");
          exit?.();
        });
      });
    });
    socket.write("HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n");
  });

  // A relative socket address keeps the path within the Unix sockaddr limit.
  const scratch = resolve(import.meta.dirname, "../../.uzi/scratch");
  await mkdir(scratch, { recursive: true });
  const dir = await mkdtemp(`${scratch}/holdout-`);
  const socketPath = relative(process.cwd(), `${dir}/sock`);
  t.after(async () => {
    for (const socket of sockets) socket.destroy();
    exit?.();
    await new Promise<void>((done) => server.close(() => done()));
    await rm(dir, { recursive: true, force: true });
  });
  await new Promise<void>((done, reject) => {
    server.once("error", reject);
    server.listen(socketPath, done);
  });
  const docker = createHoldoutDockerClient({
    socketPath,
    async reserveLaunch(signal) {
      signal.throwIfAborted();
      events.push("reserve");
      return true;
    },
  });
  return { docker, events, get input() { return input; }, get createSpec() { return createSpec; }, get name() { return name; } };
}

const attach = `attach POST /v1.47${container}/attach?stream=1&stdin=1&stdout=1&stderr=1&logs=0`;
const base = {
  manifest,
  stagePath: "/var/lib/uzi-holdout/stage",
  outerLimits: { cpuMillis: 1000, memoryBytes: 2_147_483_648, pids: 128 },
};
const timeout = { timeout: 5_000 };

test("passes reserved create policy and receives attached evidence before accepting normal exit", timeout, async (t) => {
  const fake = await endpoint(t);
  const result = await createHoldoutRunner(fake.docker)(base);
  assert.equal(result.verdict, "base_red");
  assert.equal(result.cleanup?.kind, "reconcile_container");
  assert.deepEqual(fake.input, payload);
  assert.deepEqual(fake.events, [
    "inventory", "inspect image", "reserve", "info", "inspect image", "create", "inspect created", attach, "start", "stdin EOF",
    "evidence", "tmpfs teardown", "exit", "wait reply", "inspect exit",
  ]);
  assert.deepEqual(fake.createSpec, {
    Image: imageId,
    User: "65532:65532",
    Entrypoint: ["/usr/local/bin/uzi-holdout-launcher"],
    Cmd: [],
    Healthcheck: { Test: ["NONE"] },
    AttachStdin: true, AttachStdout: true, AttachStderr: true, OpenStdin: true, StdinOnce: true, Tty: false,
    WorkingDir: "/stage",
    Env: ["PATH=/usr/local/bin:/usr/bin:/bin"],
    HostConfig: {
      Mounts: [{
        Type: "bind", Source: base.stagePath, Target: "/stage", ReadOnly: true,
        BindOptions: { Propagation: "rprivate", ReadOnlyForceRecursive: true },
      }],
      Tmpfs: { "/scratch": "rw,nosuid,nodev,uid=65532,gid=65532,mode=0700,size=536870912" },
      Init: false, AutoRemove: false, NetworkMode: "none", IpcMode: "none", PidMode: "",
      Privileged: false, ReadonlyRootfs: true, SecurityOpt: ["no-new-privileges"], CapDrop: ["ALL"],
      LogConfig: { Type: "none" },
    },
  });
});

const imageEnv = ["PATH=/image/bin", "LANG=C.UTF-8", "CREDENTIAL=fixture=secret", "LD_PRELOAD=/image/loader.so"];
const sanitizedEnv = ["PATH=/usr/local/bin:/usr/bin:/bin", "LANG=", "CREDENTIAL=", "LD_PRELOAD="];

test("blanks merged image defaults before starting the launcher", timeout, async (t) => {
  const fake = await endpoint(t, {
    imageEnv,
    effective: (e) => ({ ...e, Config: { ...e.Config, Env: [...e.Config.Env].reverse() } }),
  });
  const result = await createHoldoutRunner(fake.docker)({ ...base, imageDigest: repoDigest });
  assert.equal(result.verdict, "base_red");
  assert.deepEqual(fake.createSpec?.Env, sanitizedEnv);
  assert.deepEqual(fake.input, payload);
  assert.deepEqual(fake.events.slice(0, 5), ["inspect image", "reserve", "info", "inspect image", "create"]);
});

const invalidImageEnvs = {
  "missing assignment": ["LANG"],
  "invalid name": ["BAD-NAME=fixture"],
  "oversized name": ["A".repeat(129) + "=fixture"],
  "too many entries": Array.from({ length: 257 }, (_, i) => `VAR_${i}=fixture`),
};
for (const [reason, imageEnv] of Object.entries(invalidImageEnvs)) {
  test(`refuses image environment metadata with ${reason} before create`, timeout, async (t) => {
    const fake = await endpoint(t, { imageEnv });
    const result = await createHoldoutRunner(fake.docker)(base);
    assert.equal(result.verdict, "base_setup_failed");
    assert.deepEqual(fake.events, ["inventory", "inspect image", "reserve", "info", "inspect image"]);
  });
}

test("refuses environment metadata from a different image before create", timeout, async (t) => {
  const fake = await endpoint(t, { mismatchedPinnedImage: true });
  const result = await createHoldoutRunner(fake.docker)({ ...base, imageDigest: repoDigest });
  assert.equal(result.verdict, "base_setup_failed");
  assert.deepEqual(fake.events, ["inspect image", "reserve", "info", "inspect image"]);
});

test("lost create acknowledgment preserves cleanup without starting", timeout, async (t) => {
  const fake = await endpoint(t, { imageEnv, loseCreateAck: true });
  const result = await createHoldoutRunner(fake.docker)(base);
  assert.ok(fake.name);
  assert.deepEqual(result, {
    verdict: "base_setup_failed", cleanup: { kind: "reconcile_container", name: fake.name },
  });
  assert.deepEqual(fake.createSpec?.Env, sanitizedEnv);
  assert.equal(fake.events.at(-1), "create");
});

test("preserves both fields at the launcher frame size limit", timeout, async (t) => {
  const line = '{"kind":"test_completed","exitCode":255,"declaredCase":"invalid"}\n';
  assert.equal(Buffer.byteLength(line), 66);
  const { docker } = await endpoint(t, { output: packet(line) });
  assert.deepEqual(await docker.startAndWait(containerId, payload, AbortSignal.timeout(3_000)), {
    kind: "test_completed", exitCode: 255, declaredCase: "invalid",
  });
});

const refused = [
  ["empty", { output: Buffer.alloc(0) }],
  ["extra frame", { output: packet('{"kind":"setup_failed"}\n{"kind":"setup_failed"}\n') }],
  ["extra newline", { output: packet(good + "\n") }],
  ["malformed UTF-8", { output: packet(Buffer.from(good.replace("f", "ÿ"), "latin1")) }],
  ["malformed JSON", { output: packet('{"kind":\n') }],
  ["duplicate fields", { output: packet('{"kind":"setup_failed","kind":"setup_failed"}\n') }],
  ["missing LF", { output: packet(good.trimEnd()) }],
  ["unknown verdict", { output: packet(good.replace("failed", "unknown")) }],
  ["out of range exit", { output: packet(good.replace(":7,", ":256,")) }],
  ["truncated packet", { output: packet(good).subarray(0, -1) }],
  ["truncated header", { output: Buffer.concat([packet(good), Buffer.from([1, 0])]) }],
  ["stderr after valid frame", { output: Buffer.concat([packet(good), packet("noise", 2)]) }],
  ["OOM state with exit zero", { oom: true }],
] as const;

for (const [name, options] of refused) {
  test(`refuses ${name}`, timeout, async (t) => {
    const { docker } = await endpoint(t, options);
    assert.deepEqual(await docker.startAndWait(containerId, payload, AbortSignal.timeout(3_000)), {
      kind: "setup_failed",
    });
  });
}

test("accepts only closed launcher frames for trial build failures", timeout, async t => {
  for (const [line, kind] of [
    ['{"kind":"compile_failed"}\n', "compile_failed"],
    ['{"kind":"dependency_unavailable"}\n', "dependency_unavailable"],
    ['{"kind":"compile_failed","exitCode":1}\n', "setup_failed"],
    ['{"kind":"oom"}\n', "setup_failed"],
  ] as const) {
    const { docker } = await endpoint(t, { output: packet(line) });
    assert.deepEqual(await docker.startAndWait(containerId, payload, AbortSignal.timeout(3_000), true), { kind });
  }
});

test("classifies trial OOM from consistent Docker exit evidence even with a truncated frame", timeout, async t => {
  for (const [oom, inspectedExit, kind] of [
    [true, 137, "oom"],
    [false, 137, "setup_failed"],
    [true, 0, "setup_failed"],
  ] as const) {
    const { docker, events } = await endpoint(t, { output: packet(good).subarray(0, -1), waitExit: 137, inspectedExit, oom });
    assert.deepEqual(await docker.startAndWait(containerId, payload, AbortSignal.timeout(3_000), true), { kind });
    assert.ok(events.includes("wait reply"));
    assert.ok(events.includes("inspect exit"));
  }
  const { docker } = await endpoint(t, {
    output: Buffer.alloc(0), waitExit: 137, inspectedExit: 137, oom: true, inspectedContainer: "d".repeat(64),
  });
  assert.deepEqual(await docker.startAndWait(containerId, payload, AbortSignal.timeout(3_000), true), { kind: "setup_failed" });
});

test("rejects a failed wait even when exit inspection would succeed", timeout, async (t) => {
  const { docker, events } = await endpoint(t, { waitExit: 137 });
  assert.deepEqual(await docker.startAndWait(containerId, payload, AbortSignal.timeout(3_000)), {
    kind: "setup_failed",
  });
  assert.ok(events.includes("wait reply"));
  assert.ok(!events.includes("inspect exit"));
});

test("attach refusal preserves the private cleanup name without starting", timeout, async (t) => {
  const { docker, events } = await endpoint(t, { attachStatus: 500 });
  const result = await createHoldoutRunner(docker)(base);
  assert.equal(result.verdict, "base_setup_failed");
  assert.equal(result.cleanup?.kind, "reconcile_container");
  assert.equal(events.at(-1), attach);
});

test("abort while awaiting evidence preserves private cleanup", timeout, async (t) => {
  const abort = new AbortController();
  const { docker, events } = await endpoint(t, { keepAttachOpen: true, onStdinEOF: () => abort.abort() });
  const result = await createHoldoutRunner(docker)({ ...base, signal: abort.signal });
  assert.equal(result.verdict, "base_setup_failed");
  assert.equal(result.cleanup?.kind, "reconcile_container");
  assert.ok(events.includes("stdin EOF"));
});

test("ambiguous bare image digest stops at inventory", timeout, async (t) => {
  const { docker, events } = await endpoint(t, { duplicateImage: true });
  assert.deepEqual(await createHoldoutRunner(docker)(base), { verdict: "base_setup_failed", cleanup: null });
  assert.deepEqual(events, ["inventory"]);
});

test("missing qualified digest has no inventory, tag or pull fallback", timeout, async (t) => {
  const { docker, events } = await endpoint(t, { missingImage: true });
  assert.deepEqual(await createHoldoutRunner(docker)({ ...base, imageDigest: repoDigest }), {
    verdict: "base_setup_failed", cleanup: null,
  });
  assert.deepEqual(events, ["inspect image"]);
});

test("a daemon without built-in seccomp cannot create", timeout, async (t) => {
  const { docker, events } = await endpoint(t, { seccomp: "name=seccomp,profile=unconfined" });
  const result = await createHoldoutRunner(docker)(base);
  assert.equal(result.verdict, "base_setup_failed");
  assert.deepEqual(events, ["inventory", "inspect image", "reserve", "info"]);
});

test("a rootful daemon advertising built-in seccomp cannot create", timeout, async (t) => {
  const { docker, events } = await endpoint(t, { rootless: false });
  const result = await createHoldoutRunner(docker)(base);
  assert.equal(result.verdict, "base_setup_failed");
  assert.deepEqual(events, ["inventory", "inspect image", "reserve", "info"]);
});

const mismatches: Record<string, (evidence: ReturnType<typeof createdEvidence>) => unknown> = {
  "container identity": (e) => ({ ...e, Id: "d".repeat(64) }),
  "container name": (e) => ({ ...e, Name: "/other" }),
  "image identity": (e) => ({ ...e, Image: digest }),
  "running state": (e) => ({ ...e, State: { Status: "running" } }),
  "user": (e) => ({ ...e, Config: { ...e.Config, User: "0:0" } }),
  "entrypoint": (e) => ({ ...e, Config: { ...e.Config, Entrypoint: ["/bin/sh"] } }),
  "launcher args": (e) => ({ ...e, Args: ["extra"] }),
  "injected environment": (e) => ({ ...e, Config: { ...e.Config, Env: [...e.Config.Env, "CREDENTIAL=fixture"] } }),
  "unexpected empty environment entry": (e) => ({ ...e, Config: { ...e.Config, Env: [...e.Config.Env, "EXTRA="] } }),
  "missing sanitized environment entry": (e) => ({
    ...e, Config: { ...e.Config, Env: e.Config.Env.filter((entry) => entry !== "LANG=") },
  }),
  "duplicate sanitized environment entry": (e) => ({
    ...e, Config: { ...e.Config, Env: e.Config.Env.map((entry) => entry === "LANG=" ? "CREDENTIAL=" : entry) },
  }),
  "nonempty loader override": (e) => ({
    ...e, Config: { ...e.Config, Env: e.Config.Env.map((entry) => entry === "LD_PRELOAD=" ? imageEnv[3]! : entry) },
  }),
  "image-declared volume": (e) => ({ ...e, Config: { ...e.Config, Volumes: { "/extra": {} } } }),
  "PID namespace": (e) => ({ ...e, HostConfig: { ...e.HostConfig, PidMode: "host" } }),
  "network": (e) => ({ ...e, HostConfig: { ...e.HostConfig, NetworkMode: "bridge" } }),
  "IPC namespace": (e) => ({ ...e, HostConfig: { ...e.HostConfig, IpcMode: "host" } }),
  "privilege": (e) => ({ ...e, HostConfig: { ...e.HostConfig, Privileged: true } }),
  "capability drops": (e) => ({ ...e, HostConfig: { ...e.HostConfig, CapDrop: [] } }),
  "added capability": (e) => ({ ...e, HostConfig: { ...e.HostConfig, CapAdd: ["SYS_ADMIN"] } }),
  "seccomp override": (e) => ({
    ...e, HostConfig: { ...e.HostConfig, SecurityOpt: ["no-new-privileges", "seccomp=unconfined"] },
  }),
  "writable root": (e) => ({ ...e, HostConfig: { ...e.HostConfig, ReadonlyRootfs: false } }),
  "persistent logs": (e) => ({ ...e, HostConfig: { ...e.HostConfig, LogConfig: { Type: "json-file" } } }),
  "writable stage": (e) => ({ ...e, Mounts: [{ ...e.Mounts[0], RW: true }] }),
  "unexpected stage source": (e) => ({ ...e, Mounts: [{ ...e.Mounts[0], Source: "/other" }] }),
  "missing recursive read-only evidence": (e) => ({
    ...e,
    HostConfig: {
      ...e.HostConfig, Mounts: [{ ...e.HostConfig.Mounts[0], BindOptions: { Propagation: "rprivate" } }],
    },
  }),
  "unbounded scratch": (e) => ({ ...e, HostConfig: { ...e.HostConfig, Tmpfs: { "/scratch": "rw" } } }),
  "extra mount": (e) => ({ ...e, Mounts: [...e.Mounts, { Type: "volume", Destination: "/extra" }] }),
  "unexpected bind": (e) => ({ ...e, HostConfig: { ...e.HostConfig, Binds: ["/host:/extra"] } }),
  "passed-through device": (e) => ({ ...e, HostConfig: { ...e.HostConfig, Devices: [{}] } }),
  "device request": (e) => ({ ...e, HostConfig: { ...e.HostConfig, DeviceRequests: [{}] } }),
  "missing evidence": () => ({}),
};

for (const [reason, effective] of Object.entries(mismatches)) {
  test(`rejects ${reason} in pre-start inspection and preserves cleanup`, timeout, async (t) => {
    const fake = await endpoint(t, { effective, imageEnv });
    const result = await createHoldoutRunner(fake.docker)(base);
    assert.ok(fake.name);
    assert.deepEqual(result, {
      verdict: "base_setup_failed", cleanup: { kind: "reconcile_container", name: fake.name },
    });
    assert.deepEqual(fake.events, ["inventory", "inspect image", "reserve", "info", "inspect image", "create", "inspect created"]);
  });
}

test("a failed pre-start inspect preserves cleanup without attaching", timeout, async (t) => {
  const fake = await endpoint(t, { inspectStatus: 404 });
  const result = await createHoldoutRunner(fake.docker)(base);
  assert.ok(fake.name);
  assert.deepEqual(result, {
    verdict: "base_setup_failed", cleanup: { kind: "reconcile_container", name: fake.name },
  });
  assert.deepEqual(fake.events, ["inventory", "inspect image", "reserve", "info", "inspect image", "create", "inspect created"]);
});

test("rejects an oversized packet from its header before EOF or exit", timeout, async (t) => {
  const { docker, events } = await endpoint(t, {
    output: packet("x".repeat(67)).subarray(0, 8),
    keepAttachOpen: true,
  });
  const signal = AbortSignal.timeout(3_000);
  assert.deepEqual(await docker.startAndWait(containerId, payload, signal), { kind: "setup_failed" });
  assert.equal(signal.aborted, false);
  assert.ok(events.includes("stdin EOF"));
  assert.ok(!events.includes("exit"));
});
