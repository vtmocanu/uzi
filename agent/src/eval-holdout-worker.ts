import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { constants } from "node:fs";
import { open, rm } from "node:fs/promises";
import { isAbsolute } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { z } from "zod";
import { createHoldoutDockerClient } from "./eval-holdout-docker.js";
import { createHoldoutRunner } from "./eval-holdout-runner.js";
import type { HoldoutDockerClient } from "./eval-holdout-runner.js";
import { createHoldoutStager } from "./eval-holdout-stage.js";

const acquisitionGitPath = "/var/lib/uzi-holdout/acquisition/git";
const socketPath = "/run/dind/docker.sock";
const executionMs = 180_000;
const preparationMs = 120_000;
const transportMs = 5_000;
const bundleBytes = 2 * 1024 ** 2;
const receiptBytes = 16 * 1024;
const uuid = z.string().length(36).regex(/^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/);
const digest = z.string().length(71).regex(/^sha256:[a-f0-9]{64}$/);
const tokenPattern = /^[A-Za-z0-9_-]{1,128}$/;
const receipt = z.strictObject({
  attempt_id: uuid,
  run_id: uuid,
  worker_id: uuid,
  owner_id: uuid,
  eval_id: uuid,
  repo_id: uuid,
  version: z.number().int().positive().max(2 ** 31 - 1),
  image_digest: digest,
  claim_generation: z.literal(1),
  base_sha: z.string().length(40).regex(/^[a-f0-9]{40}$/).refine(sha => sha !== "0".repeat(40)),
  bundle_digest: z.string().length(64).regex(/^[a-f0-9]{64}$/),
  deadline_at: z.iso.datetime({ offset: true }),
  source: z.strictObject({
    repo_url: z.string().max(receiptBytes),
    authorization: z.string().max(receiptBytes).regex(/^Basic [A-Za-z0-9+/]+={0,2}$/),
  }),
});
const argument = z.string().refine(value =>
  Buffer.byteLength(value) <= 512 && !/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}\p{Cs}]/u.test(value));
const argv = z.array(argument).min(1).max(32).refine(args => Boolean(args[0]?.trim()));
const manifestSchema = z.strictObject({
  version: z.literal(1),
  image_digest: digest,
  files: z.array(z.strictObject({ path: z.string(), content: z.string() })).max(64),
  build_argv: argv,
  test_argv: argv,
  assertion: z.string().refine(value =>
    value.trim().slice(1, -1).includes(".") && !/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}\p{Cs}]/u.test(value)),
});

type Acquisition = { repoUrl: string; authorization: string; sha: string };
type StageInput = Parameters<ReturnType<typeof createHoldoutStager>>[0];
type Frame = Awaited<ReturnType<HoldoutDockerClient["startAndWait"]>>;
type ReserveLaunch = HoldoutDockerClient["reserveLaunch"];
interface Dependencies {
  now(): number;
  readToken(path: string): Promise<string>;
  fetch: typeof fetch;
  wait(ms: number, signal: AbortSignal): Promise<void>;
  docker(reserve: ReserveLaunch): HoldoutDockerClient;
  acquire(input: Acquisition, signal: AbortSignal): Promise<void>;
  stage(input: StageInput, timeoutMs: number): Promise<string>;
  retireAcquisition?(): Promise<void>;
}

function refused(): never {
  throw new Error("Holdout worker operation refused");
}

function endpoint(raw: string, httpsOnly = false): URL {
  if (raw.length > 4096 || !/^https?:\/\/[^/]/.test(raw) || /[^!-~]|[?#@\\]/.test(raw)) refused();
  const url = new URL(raw);
  if (!url.hostname || url.username || url.password ||
      (url.protocol !== "https:" && (httpsOnly || url.protocol !== "http:"))) refused();
  return url;
}

async function readBody(response: Response, limit: number): Promise<Buffer> {
  if (!response.body) refused();
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let bytes = 0;
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return Buffer.concat(chunks, bytes);
      bytes += value.byteLength;
      if (bytes > limit) refused();
      chunks.push(value);
    }
  } finally {
    void reader.cancel().catch(() => {});
    reader.releaseLock();
  }
}

function parseJson(body: Buffer): unknown {
  return JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(body));
}

async function readToken(path: string): Promise<string> {
  // Kubernetes projects the mounted Secret through symlinks.
  const handle = await open(path, constants.O_RDONLY | constants.O_NONBLOCK);
  try {
    if (!(await handle.stat()).isFile()) refused();
    const bytes = Buffer.alloc(131);
    let offset = 0;
    while (offset < bytes.length) {
      const { bytesRead } = await handle.read(bytes, offset, bytes.length - offset, offset);
      if (!bytesRead) break;
      offset += bytesRead;
    }
    if (offset === bytes.length) refused();
    return new TextDecoder("utf-8", { fatal: true }).decode(bytes.subarray(0, offset)).trim();
  } finally {
    await handle.close();
  }
}

function acquire(input: Acquisition, signal: AbortSignal): Promise<void> {
  const payload = JSON.stringify(input);
  if (Buffer.byteLength(payload) > receiptBytes) refused();
  return new Promise((resolve, reject) => {
    const child = spawn("/usr/local/bin/uzi-holdout-acquire", [], {
      env: {},
      stdio: ["pipe", "ignore", "ignore"],
      signal,
    });
    // On abort, wait for the helper to close after its cancellation cleanup.
    let failed = false;
    child.once("error", () => { failed = true; });
    child.stdin.once("error", () => { failed = true; });
    child.once("close", code => {
      if (code === 0 && !failed && !signal.aborted) resolve();
      else reject(new Error("Holdout acquisition failed"));
    });
    child.stdin.end(payload);
  });
}

const production: Dependencies = {
  now: Date.now,
  readToken,
  fetch: globalThis.fetch,
  wait: (ms, signal) => sleep(ms, undefined, { signal }),
  docker: reserveLaunch => createHoldoutDockerClient({ socketPath, reserveLaunch }),
  acquire,
  stage: (input, timeoutMs) => createHoldoutStager(acquisitionGitPath, {
    limits: { timeoutMs },
  })(input),
};

/** Return the exit status for a single execution of the dedicated pod command. */
export async function runHoldoutWorker(
  args: readonly string[],
  env: NodeJS.ProcessEnv,
  deps: Dependencies = production,
  acquiredGitPath = acquisitionGitPath,
): Promise<0 | 1> {
  try {
    const [attemptId, runId, workerId, imageDigest] = z.tuple([uuid, uuid, uuid, digest]).parse(args);
    const podUid = z.string().min(1).max(128).refine(uid => !/[^A-Za-z0-9._-]/.test(uid)).parse(env.UZI_POD_UID);
    const base = endpoint(env.UZI_API_URL ?? "");
    const tokenPath = env.UZI_WORKER_TOKEN_FILE ?? "";
    if (base.pathname !== "/" || !isAbsolute(tokenPath) || tokenPath.length > 4096 ||
        /[\p{Cc}]/u.test(tokenPath) || env.DOCKER_HOST !== `unix://${socketPath}`) refused();
    const token = await deps.readToken(tokenPath);
    if (!tokenPattern.test(token) || token.trim() !== token) refused();

    const headers = new Headers({
      Authorization: `Bearer ${token}`,
      "X-Uzi-Holdout-Run": runId,
      "X-Uzi-Holdout-Worker": workerId,
      "X-Uzi-Holdout-Pod": podUid,
      "X-Uzi-Holdout-Image": imageDigest,
    });

    async function request(
      route: "claim" | "bundle" | "launch" | "result", signal: AbortSignal, body?: string,
    ): Promise<Response> {
      signal.throwIfAborted();
      const response = await deps.fetch(new URL(`/api/holdout-worker/${attemptId}/${route}`, base), {
        method: route === "bundle" ? "GET" : "POST",
        headers,
        body,
        signal,
        redirect: "error",
        cache: "no-store",
        credentials: "omit",
      });
      if (signal.aborted || response.redirected || response.headers.get("cache-control") !== "no-store") {
        discard(response);
        refused();
      }
      return response;
    }

    function discard(response: Response): void {
      void response.body?.cancel().catch(() => {});
    }

    async function claimOnceBound(): Promise<z.infer<typeof receipt>> {
      const budget = AbortSignal.timeout(60_000);
      // Only definitive pre-claim refusals can be retried. Both the attempt
      // count and wall clock bound this wait, including the response bodies.
      for (let attempt = 0; attempt < 60; attempt++) {
        const signal = AbortSignal.any([budget, AbortSignal.timeout(transportMs)]);
        const response = await request("claim", signal);
        if (response.status === 200) {
          const claim = receipt.parse(parseJson(await readBody(response, receiptBytes)));
          signal.throwIfAborted();
          return claim;
        }
        if (response.status === 409) {
          const conflict = z.object({ reason: z.enum(["instance_intake_paused", "holdout_placement_busy"]) });
          if (!conflict.safeParse(parseJson(await readBody(response, 4096))).success) refused();
        } else {
          discard(response);
          if (response.status !== 401) refused();
        }
        signal.throwIfAborted();
        if (attempt < 59) await deps.wait(1000, budget);
      }
      return refused();
    }

    const claim = await claimOnceBound();
    const deadline = Date.parse(claim.deadline_at);
    if (claim.attempt_id !== attemptId || claim.run_id !== runId || claim.worker_id !== workerId ||
        claim.image_digest !== imageDigest || !Number.isFinite(deadline) ||
        deadline <= deps.now() || deadline - deps.now() > 300_000 ||
        claim.source.authorization.trim() !== claim.source.authorization) refused();
    endpoint(claim.source.repo_url, true);
    headers.set("X-Uzi-Holdout-Generation", String(claim.claim_generation));

    // Leave a short transport window before the API's attempt deadline.
    const authority = AbortSignal.timeout(Math.max(1, deadline - deps.now() - transportMs));
    const preparationEnd = performance.now() + preparationMs;
    const preparation = AbortSignal.any([authority, AbortSignal.timeout(preparationMs)]);
    const launch = { requested: false, reserved: false };
    const docker = deps.docker(async signal => {
      if (deadline - deps.now() <= transportMs) return false;
      launch.requested = true;
      const transport = AbortSignal.any([signal, authority, AbortSignal.timeout(transportMs)]);
      const response = await request("launch", transport);
      discard(response);
      if (response.status !== 204 || transport.aborted) return false;
      launch.reserved = true;
      return true;
    });

    let elapsed = 0;
    let verdict: "red" | "green" | "ungradable" = "ungradable";
    let reason: "base_setup_failed" | "inconsistent_result" | undefined = "base_setup_failed";
    let frame: Frame | undefined;
    let bundleUnconfirmed = false;

    try {
      if (deadline - deps.now() <= transportMs) refused();
      preparation.throwIfAborted();
      const image = await docker.inspectLocalImage(imageDigest, preparation);
      if (!image || !digest.safeParse(image.id).success || image.volumes.length !== 0 ||
          !image.repoDigests.some(ref => ref.endsWith(`@${imageDigest}`))) refused();

      await deps.acquire({
        repoUrl: claim.source.repo_url,
        authorization: claim.source.authorization,
        sha: claim.base_sha,
      }, preparation);
      const prepared = await docker.inspectLocalImage(imageDigest, preparation);
      if (!prepared || prepared.id !== image.id || prepared.volumes.length !== 0 ||
          !prepared.repoDigests.some(ref => ref.endsWith(`@${imageDigest}`))) refused();
      const transport = AbortSignal.any([preparation, AbortSignal.timeout(transportMs)]);
      bundleUnconfirmed = true;
      const response = await request("bundle", transport);
      if (response.status !== 200) {
        discard(response);
        refused();
      }
      const bytes = await readBody(response, bundleBytes);
      transport.throwIfAborted();
      bundleUnconfirmed = false;
      if (response.headers.get("content-type") !== "application/json" ||
          createHash("sha256").update(bytes).digest("hex") !== claim.bundle_digest) refused();

      const manifest = manifestSchema.parse(parseJson(bytes));
      if (manifest.image_digest !== imageDigest) refused();
      const stageBudget = Math.floor(Math.min(preparationEnd - performance.now(), deadline - deps.now() - transportMs));
      if (stageBudget < 1) refused();
      preparation.throwIfAborted();
      const stagePath = await deps.stage({ commit: claim.base_sha, files: manifest.files }, stageBudget);
      if (deps.retireAcquisition) await deps.retireAcquisition();
      else await rm(acquiredGitPath, { recursive: true, force: true });
      preparation.throwIfAborted();

      const run = createHoldoutRunner({
        ...docker,
        // Launch by the immutable ID resolved before acquisition and bundle release.
        inspectLocalImage: async () => image,
        async startAndWait(id, input, signal) {
          const outcome = await docker.startAndWait(id, input, signal);
          signal.throwIfAborted();
          frame = outcome;
          return outcome;
        },
      });
      const started = performance.now();
      const result = await run({
        manifest,
        stagePath,
        // Fixed profile ceilings. The API checks controller evidence before
        // launch. Results are fenced by custody, policy and result deadline.
        outerLimits: { cpuMillis: 1000, memoryBytes: 2 * 1024 ** 3, pids: 128 },
      });
      elapsed = Math.min(executionMs, Math.floor(performance.now() - started));
      if (result.verdict === "base_red" || result.verdict === "base_green") {
        verdict = result.verdict === "base_red" ? "red" : "green";
        reason = undefined;
      } else if (result.verdict === "inconsistent_result") {
        reason = "inconsistent_result";
      }
      // The pod owner fences and tears down the private daemon, including
      // containers that might have been created after an ambiguous Docker reply.
    } catch {
      // Preparation failures after a confirmed claim have a fixed result.
    }
    // Successful reservation opens a separate result window on the server.
    // The receipt's preparation deadline still governs results sent before launch.
    if (bundleUnconfirmed || (launch.requested && !launch.reserved)) return 1;
    const remaining = launch.reserved ? transportMs : Math.min(transportMs, deadline - deps.now());
    if (remaining < 1) return 1;

    const evidence = frame?.kind === "test_completed" &&
      (reason !== "base_setup_failed" || frame.declaredCase === "invalid")
      ? { build_succeeded: true, exit_code: frame.exitCode, declared_case: frame.declaredCase }
      : undefined;
    if (reason !== "base_setup_failed" && !evidence) refused();
    headers.set("Content-Type", "application/json");
    const signal = AbortSignal.timeout(remaining);
    const response = await request("result", signal, JSON.stringify({
      verdict, reason, elapsed_ms: elapsed, evidence,
    }));
    discard(response);
    return response.status === 204 ? 0 : 1;
  } catch {
    return 1;
  }
}

if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
  process.exitCode = await runHoldoutWorker(process.argv.slice(2), process.env);
}
