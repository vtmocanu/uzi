import { request } from "node:http";
import type { RequestOptions } from "node:http";
import type { Duplex } from "node:stream";
import { finished } from "node:stream/promises";
import { z } from "zod";
import type { HoldoutDockerClient } from "./eval-holdout-runner.js";

type LauncherOutcome = Awaited<ReturnType<HoldoutDockerClient["startAndWait"]>>;

// Pin an API version that supports recursive read-only bind mounts.
const api = "/v1.47";
const maxResponseBytes = 4 * 1024 ** 2;
const maxManifestBytes = 2 * 1024 ** 2;
const maxFrameBytes = 66;
const setupFailed = { kind: "setup_failed" } as const;
const sha256 = /^sha256:[0-9a-f]{64}$/;
const localImage = z.object({
  Id: z.string().regex(sha256),
  RepoDigests: z.array(z.string()).nullable(),
  Config: z.object({ Volumes: z.record(z.string(), z.unknown()).nullish() }),
});
const imageSummary = localImage.pick({ Id: true, RepoDigests: true });
const maxImageEnvEntries = 256;
const imageEnvName = /^[A-Za-z_][A-Za-z0-9_]{0,127}$/;

function sanitizedEnvironment(reply: unknown, imageId: string, path: string): string[] {
  const image = z.object({
    Id: z.literal(imageId),
    Config: z.object({ Env: z.array(z.string()).max(maxImageEnvEntries).nullish() }),
  }).safeParse(reply);
  if (!image.success) throw new Error("Invalid Docker image environment metadata");

  // Docker merges defaults by name. An explicit empty value replaces the
  // image value even for variables consumed before the launcher starts.
  const names = new Set<string>();
  for (const entry of image.data.Config.Env ?? []) {
    const separator = entry.indexOf("=");
    const name = entry.slice(0, separator);
    if (separator < 0 || !imageEnvName.test(name)) throw new Error("Invalid Docker image environment name");
    if (name !== "PATH") names.add(name);
  }
  return [path, ...Array.from(names, (name) => name + "=")];
}
const containerId = z.string().regex(/^[0-9a-f]{64}$/);
const emptyList = z.tuple([]).nullish();
const emptyMap = z.object({}).strict().nullish();
const defaultMode = z.literal("").optional();

function checkCreatedContainer(
  reply: unknown, id: string, { name, config }: Parameters<HoldoutDockerClient["create"]>[0],
  expectedEnv: readonly string[],
): void {
  const stage = config.HostConfig.Mounts[0];
  const launcher = config.Entrypoint[0];
  // Inspect reports the resolved bind in Mounts and its recursive policy in
  // HostConfig.Mounts. Legacy tmpfs options are reported in HostConfig.Tmpfs.
  z.object({
    Id: z.literal(id),
    Name: z.literal("/" + name),
    Image: z.literal(config.Image),
    Path: z.literal(launcher),
    Args: emptyList,
    State: z.object({ Status: z.literal("created") }),
    Config: z.object({
      Image: z.literal(config.Image),
      User: z.literal(config.User),
      Entrypoint: z.tuple([z.literal(launcher)]),
      Cmd: emptyList,
      WorkingDir: z.literal(config.WorkingDir),
      Env: z.array(z.string()).length(expectedEnv.length).refine((entries) => {
        const actual = new Set(entries);
        return expectedEnv.every((entry) => actual.has(entry));
      }),
      Volumes: emptyMap,
      Healthcheck: z.object({ Test: z.tuple([z.literal("NONE")]) }),
      AttachStdin: z.literal(true),
      AttachStdout: z.literal(true),
      AttachStderr: z.literal(true),
      OpenStdin: z.literal(true),
      StdinOnce: z.literal(true),
      Tty: z.literal(false),
    }),
    HostConfig: z.object({
      Mounts: z.tuple([z.object({
        Type: z.literal("bind"),
        Source: z.literal(stage.Source),
        Target: z.literal(stage.Target),
        ReadOnly: z.literal(true),
        BindOptions: z.object({
          Propagation: z.literal("rprivate"),
          ReadOnlyForceRecursive: z.literal(true),
          NonRecursive: z.literal(false).optional(),
          ReadOnlyNonRecursive: z.literal(false).optional(),
        }),
      })]),
      Tmpfs: z.object({ "/scratch": z.literal(config.HostConfig.Tmpfs["/scratch"]) }).strict(),
      NetworkMode: z.literal("none"),
      PidMode: z.literal(""),
      IpcMode: z.literal("none"),
      UTSMode: defaultMode,
      UsernsMode: defaultMode,
      Privileged: z.literal(false),
      ReadonlyRootfs: z.literal(true),
      Init: z.literal(false),
      AutoRemove: z.literal(false),
      SecurityOpt: z.tuple([z.literal("no-new-privileges")]),
      CapDrop: z.tuple([z.literal("ALL")]),
      CapAdd: emptyList,
      LogConfig: z.object({ Type: z.literal("none"), Config: emptyMap }),
      Binds: emptyList,
      VolumesFrom: emptyList,
      Devices: emptyList,
      DeviceRequests: emptyList,
      DeviceCgroupRules: emptyList,
      GroupAdd: emptyList,
      Links: emptyList,
      ExtraHosts: emptyList,
      Sysctls: emptyMap,
      Annotations: emptyMap,
      PublishAllPorts: z.literal(false).optional(),
      PortBindings: emptyMap,
      RestartPolicy: z.object({ Name: z.enum(["", "no"]), MaximumRetryCount: z.literal(0) }),
      Runtime: z.literal("runc"),
    }),
    Mounts: z.tuple([z.object({
      Type: z.literal("bind"),
      Source: z.literal(stage.Source),
      Destination: z.literal(stage.Target),
      RW: z.literal(false),
      Propagation: z.literal("rprivate"),
    })]),
  }).parse(reply);
}


async function readJson(response: AsyncIterable<Buffer>): Promise<unknown> {
  const chunks: Buffer[] = [];
  let size = 0;
  for await (const chunk of response) {
    size += chunk.length;
    if (size > maxResponseBytes) throw new Error("Docker response exceeds limit");
    chunks.push(chunk);
  }
  return JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(Buffer.concat(chunks, size)));
}

async function readLauncherFrame(stream: Duplex): Promise<LauncherOutcome> {
  const header = Buffer.alloc(8);
  const frame = Buffer.alloc(maxFrameBytes);
  let headerSize = 0;
  let frameSize = 0;
  let remaining = 0;
  for await (const chunk of stream as AsyncIterable<Buffer>) {
    let offset = 0;
    while (offset < chunk.length) {
      if (remaining === 0) {
        const size = Math.min(header.length - headerSize, chunk.length - offset);
        chunk.copy(header, headerSize, offset, offset + size);
        headerSize += size;
        offset += size;
        if (headerSize < header.length) continue;
        remaining = header.readUInt32BE(4);
        if (header.readUInt32BE(0) !== 0x01000000 || remaining === 0
          || remaining > maxFrameBytes - frameSize) {
          throw new Error("Invalid Docker launcher output stream");
        }
        headerSize = 0;
      }
      const size = Math.min(remaining, chunk.length - offset);
      chunk.copy(frame, frameSize, offset, offset + size);
      frameSize += size;
      offset += size;
      remaining -= size;
    }
  }
  if (headerSize !== 0 || remaining !== 0) throw new Error("Truncated Docker launcher output");

  // The Go launcher emits a compact JSON object with this exact field order.
  // Matching its wire form also rejects duplicate keys and extra lines.
  const line = frame.toString("latin1", 0, frameSize);
  if (line === '{"kind":"setup_failed"}\n') return setupFailed;
  if (line === '{"kind":"compile_failed"}\n') return { kind: "compile_failed" };
  if (line === '{"kind":"dependency_unavailable"}\n') return { kind: "dependency_unavailable" };
  const match = /^\{"kind":"test_completed","exitCode":(0|[1-9][0-9]{0,2}),"declaredCase":"(passed|failed|invalid)"\}\n/.exec(line);
  const exitCode = Number(match?.[1]);
  const declaredCase = match?.[2];
  if (match?.[0] !== line || exitCode > 255
    || (declaredCase !== "passed" && declaredCase !== "failed" && declaredCase !== "invalid")) {
    throw new Error("Invalid launcher frame");
  }
  return { kind: "test_completed", exitCode, declaredCase };
}

/** Connect to the trusted private Docker daemon; the owner supplies pod-scoped reservation. */
export function createHoldoutDockerClient(options: {
  readonly socketPath: string;
  readonly reserveLaunch: HoldoutDockerClient["reserveLaunch"];
}): HoldoutDockerClient {
  const { socketPath, reserveLaunch } = options;

  function call(
    method: string, path: string, signal: AbortSignal, status: number, body?: object, allowMissing = false,
  ): Promise<unknown> {
    const payload = body === undefined ? undefined : JSON.stringify(body);
    const headers = payload === undefined ? undefined : {
      "Content-Type": "application/json",
      "Content-Length": Buffer.byteLength(payload),
    };
    return new Promise((resolve, reject) => {
      const req = request({ socketPath, path: api + path, method, signal, headers, agent: false }, (res) => {
        if (res.statusCode === 404 && allowMissing) {
          res.destroy();
          resolve(null);
        } else if (res.statusCode !== status) {
          res.destroy();
          reject(new Error("Unexpected Docker response status"));
        } else if (status === 204) {
          res.resume();
          resolve(undefined);
        } else {
          void readJson(res).then(resolve, reject);
        }
      });
      req.once("error", reject);
      req.end(payload);
    });
  }

  function attach(path: string, signal: AbortSignal): Promise<Duplex> {
    const requestOptions: RequestOptions = {
      socketPath, path: api + path, method: "POST", signal, agent: false,
      headers: { Connection: "Upgrade", Upgrade: "tcp", "Content-Length": 0 },
    };
    return new Promise((resolve, reject) => {
      const req = request(requestOptions, (res) => {
        res.destroy();
        reject(new Error("Docker attach did not upgrade"));
      });
      req.once("error", reject);
      req.once("upgrade", (res, socket, head) => {
        if (res.statusCode !== 101 || res.headers.upgrade?.toLowerCase() !== "tcp") {
          socket.destroy();
          reject(new Error("Invalid Docker attach upgrade"));
          return;
        }
        if (head.length > 0) socket.unshift(head);
        resolve(socket);
      });
      req.end();
    });
  }

  return {
    reserveLaunch,

    async inspectLocalImage(reference, signal) {
      let lookup = reference;
      if (sha256.test(reference)) {
        const inventory = z.array(imageSummary).parse(
          await call("GET", "/images/json?digests=1", signal, 200),
        );
        const matches = new Set(inventory
          .filter((image) => image.RepoDigests?.some((digest) => digest.endsWith(`@${reference}`)))
          .map((image) => image.Id));
        if (matches.size !== 1) return null;
        lookup = [...matches][0]!;
      }
      const reply = await call("GET", `/images/${encodeURIComponent(lookup)}/json`, signal, 200, undefined, true);
      if (reply === null) return null;
      const image = localImage.parse(reply);
      if (sha256.test(reference) && image.Id !== lookup) return null;
      const repoDigests = image.RepoDigests ?? [];
      if (!repoDigests.some((digest) => sha256.test(reference)
        ? digest.endsWith(`@${reference}`)
        : digest === reference)) return null;
      return { id: image.Id, repoDigests, volumes: Object.keys(image.Config.Volumes ?? {}) };
    },

    async create(spec, signal) {
      const info = z.object({ SecurityOptions: z.array(z.string()) }).parse(
        await call("GET", "/info", signal, 200),
      );
      if (!info.SecurityOptions.includes("name=rootless")) {
        throw new Error("Docker daemon does not advertise rootless operation");
      }
      if (spec.seccomp !== "docker-default" || !info.SecurityOptions.includes("name=seccomp,profile=builtin")) {
        throw new Error("Docker built-in seccomp profile is unavailable");
      }
      const image = await call("GET", `/images/${encodeURIComponent(spec.config.Image)}/json`, signal, 200);
      const env = sanitizedEnvironment(image, spec.config.Image, spec.config.Env[0]);
      const created = z.object({ Id: containerId, Warnings: z.array(z.string()).nullish() }).parse(
        await call("POST", `/containers/create?name=${encodeURIComponent(spec.name)}`, signal, 201, {
          ...spec.config, Env: env,
        }),
      );
      if (created.Warnings?.length) throw new Error("Docker reported create warnings");
      checkCreatedContainer(
        await call("GET", "/containers/" + created.Id + "/json", signal, 200), created.Id, spec, env,
      );
      signal.throwIfAborted();
      return { id: created.Id };
    },

    async startAndWait(id, launcherInput, signal, trial) {
      if (!/^[0-9a-f]{64}$/.test(id) || launcherInput.length === 0 || launcherInput.length > maxManifestBytes) {
        return setupFailed;
      }
      const path = `/containers/${id}`;
      const operation = new AbortController();
      const operationSignal = AbortSignal.any([signal, operation.signal]);
      let stream: Duplex | undefined;
      const abort = () => stream?.destroy(new Error("Docker attach aborted"));
      try {
        stream = await attach(`${path}/attach?stream=1&stdin=1&stdout=1&stderr=1&logs=0`, operationSignal);
        const attached = stream;
        operationSignal.throwIfAborted();
        operationSignal.addEventListener("abort", abort, { once: true });
        const frame = readLauncherFrame(attached);
        const [outcome, { wait, inputSent }] = await Promise.all([
          // An OOM may stop the launcher halfway through its frame. On a
          // trial, still wait for Docker's exit and inspect evidence.
          trial ? frame.catch(() => undefined) : frame,
          (async () => {
            await call("POST", `${path}/start`, operationSignal, 204);
            operationSignal.throwIfAborted();
            // Half-close the hijacked socket to deliver EOF while retaining stdout.
            let inputSent = false;
            if (attached.writable) {
              const inputFinished = finished(attached, { readable: false, signal: operationSignal, cleanup: true });
              attached.end(launcherInput);
              inputSent = await inputFinished.then(() => true, error => {
                if (!trial) throw error;
                return false;
              });
            } else if (!trial) {
              throw new Error("Docker attach input closed before write");
            }
            const wait = z.object({
              StatusCode: trial ? z.number().int().min(0).max(255) : z.literal(0),
              Error: z.null().optional(),
            }).parse(await call("POST", `${path}/wait?condition=not-running`, operationSignal, 200));
            return { wait, inputSent };
          })(),
        ]);
        const { State: state } = z.object({
          Id: trial ? z.literal(id) : z.string().optional(),
          State: z.object({
            Status: z.literal("exited"), ExitCode: z.literal(wait.StatusCode), OOMKilled: z.boolean(), Error: z.literal(""),
          }),
        }).parse(await call("GET", `${path}/json`, operationSignal, 200));
        operationSignal.throwIfAborted();
        if (state.OOMKilled) return trial ? { kind: "oom" } : setupFailed;
        return inputSent && wait.StatusCode === 0 && outcome ? outcome : setupFailed;
      } catch {
        return setupFailed;
      } finally {
        operationSignal.removeEventListener("abort", abort);
        operation.abort();
        stream?.destroy();
      }
    },
  };
}
