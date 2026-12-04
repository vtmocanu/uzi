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
import { createHoldoutStager, isHoldoutOverlayConflict } from "./eval-holdout-stage.js";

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
const trialProtocol = "eval_holdout_v2";
const sha = z.string().length(40).regex(/^[a-f0-9]{40}$/).refine(value => value !== "0".repeat(40));
const hexDigest = z.string().length(64).regex(/^[a-f0-9]{64}$/);
const source = z.strictObject({
  repo_url: z.string().max(receiptBytes),
  authorization: z.string().max(receiptBytes).regex(/^Basic [A-Za-z0-9+/]+={0,2}$/)
    .refine(value => value.trim() === value),
});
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
  base_sha: sha,
  bundle_digest: hexDigest,
  deadline_at: z.iso.datetime({ offset: true }),
});
const baseReceipt = receipt.extend({ source });
const trialReceipt = receipt.extend({
  trial: z.literal(true),
  trial_id: uuid,
  artifact_receipt_id: uuid,
  artifact_digest: hexDigest,
  patch_sha: hexDigest,
  tree_sha: sha,
  local_image_id: digest,
});
const launchReceipt = z.strictObject({ local_image_id: digest });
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

type AcquisitionSource = { repoUrl: string; authorization: string; sha: string };
type Acquisition = AcquisitionSource & ({ treeSha: string; patch: Buffer } | { treeSha?: never; patch?: never });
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
  const { patch, ...header } = input;
  const payload = JSON.stringify(header);
  if (Buffer.byteLength(payload) + (patch ? 1 : 0) > receiptBytes || (patch && patch.length > bundleBytes)) refused();
  return new Promise((resolve, reject) => {
    const child = spawn("/usr/local/bin/uzi-holdout-acquire", patch ? ["--trial"] : [], {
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
    if (patch) {
      child.stdin.write(payload + "\n");
      child.stdin.end(patch);
    } else {
      child.stdin.end(payload);
    }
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
    const [attemptId, runId, workerId, imageDigest, protocol] = z.tuple([
      uuid, uuid, uuid, digest, z.literal(trialProtocol).optional(),
    ]).parse(args);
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

    if (protocol) headers.set("X-Uzi-Holdout-Protocol", protocol);

    async function request(
      route: "claim" | "artifact" | "artifact-verified" | "bundle" | "stage-verified" | "launch" | "result",
      signal: AbortSignal, body?: string,
    ): Promise<Response> {
      signal.throwIfAborted();
      const response = await deps.fetch(new URL(`/api/holdout-worker/${attemptId}/${route}`, base), {
        method: route === "bundle" || route === "artifact" ? "GET" : "POST",
        headers: body === undefined ? headers : new Headers([...headers, ["Content-Type", "application/json"]]),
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

    async function claimOnceBound() {
      const budget = AbortSignal.timeout(60_000);
      // Only definitive pre-claim refusals can be retried. Both the attempt
      // count and wall clock bound this wait, including the response bodies.
      for (let attempt = 0; attempt < 60; attempt++) {
        const signal = AbortSignal.any([budget, AbortSignal.timeout(transportMs)]);
        const response = await request("claim", signal);
        if (response.status === 200) {
          const claim = (protocol ? trialReceipt : baseReceipt).parse(parseJson(await readBody(response, receiptBytes)));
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
        deadline <= deps.now() || deadline - deps.now() > 300_000) refused();
    if ("source" in claim) endpoint(claim.source.repo_url, true);
    const trial = "trial" in claim ? claim : undefined;
    headers.set("X-Uzi-Holdout-Generation", String(claim.claim_generation));

    // Leave a short transport window before the API's attempt deadline.
    const authority = AbortSignal.timeout(Math.max(1, deadline - deps.now() - transportMs));
    const preparationEnd = performance.now() + preparationMs;
    const preparation = AbortSignal.any([authority, AbortSignal.timeout(preparationMs)]);
    const launch = { requested: false, reserved: false };
    let releaseUnconfirmed = false;

    function preparationTransport(): AbortSignal {
      return AbortSignal.any([preparation, AbortSignal.timeout(transportMs)]);
    }

    async function submitProof(route: "artifact-verified" | "stage-verified", body: string): Promise<void> {
      const transport = preparationTransport();
      releaseUnconfirmed = true;
      const response = await request(route, transport, body);
      discard(response);
      if (response.status !== 204 || transport.aborted) refused();
      releaseUnconfirmed = false;
    }

    const docker = deps.docker(async signal => {
      if (deadline - deps.now() <= transportMs) return false;
      launch.requested = true;
      const transport = AbortSignal.any([signal, authority, AbortSignal.timeout(transportMs)]);
      const response = await request("launch", transport);
      if (trial && response.status === 200) {
        const grant = launchReceipt.parse(parseJson(await readBody(response, receiptBytes)));
        if (grant.local_image_id !== trial.local_image_id) return false;
      } else {
        discard(response);
        if (trial || response.status !== 204) return false;
      }
      if (transport.aborted) return false;
      launch.reserved = true;
      return true;
    });

    let elapsed = 0;
    const setupFailure = trial ? "setup_failed" : "base_setup_failed";
    let verdict: "red" | "green" | "pass" | "fail" | "ungradable" = "ungradable";
    let reason: typeof setupFailure | "inconsistent_result" | "overlay_conflict" |
      "compile_failed" | "dependency_unavailable" | "timeout" | "oom" | undefined = setupFailure;
    let frame: Frame | undefined;
    const proof = trial && JSON.stringify({
      attempt_id: attemptId,
      artifact_receipt_id: trial.artifact_receipt_id,
      artifact_digest: trial.artifact_digest,
      tree_sha: trial.tree_sha,
    });

    try {
      if (deadline - deps.now() <= transportMs) refused();
      preparation.throwIfAborted();
      const image = await docker.inspectLocalImage(imageDigest, preparation);
      if (!image || !digest.safeParse(image.id).success || image.volumes.length !== 0 ||
          (trial && image.id !== trial.local_image_id) ||
          !image.repoDigests.some(ref => ref.endsWith(`@${imageDigest}`))) refused();

      if ("source" in claim) {
        await deps.acquire({
          repoUrl: claim.source.repo_url,
          authorization: claim.source.authorization,
          sha: claim.base_sha,
        }, preparation);
      } else {
        const transport = preparationTransport();
        releaseUnconfirmed = true;
        const response = await request("artifact", transport);
        if (response.status !== 200) {
          discard(response);
          refused();
        }
        const artifact = await readBody(response, receiptBytes + bundleBytes);
        const sourceEnd = artifact.indexOf(0x0a);
        const patch = artifact.subarray(sourceEnd + 1);
        // Refuse malformed or over-limit frames before accepting release.
        if (sourceEnd < 1 || sourceEnd >= receiptBytes || patch.length > bundleBytes) refused();
        transport.throwIfAborted();
        releaseUnconfirmed = false;
        if (response.headers.get("content-type") !== "application/octet-stream" ||
            createHash("sha256").update(patch).digest("hex") !== claim.patch_sha) refused();
        const fetchSource = source.parse(parseJson(artifact.subarray(0, sourceEnd)));
        endpoint(fetchSource.repo_url, true);
        preparation.throwIfAborted();
        await deps.acquire({
          repoUrl: fetchSource.repo_url,
          authorization: fetchSource.authorization,
          sha: claim.base_sha,
          treeSha: claim.tree_sha,
          patch,
        }, preparation);
      }
      const prepared = await docker.inspectLocalImage(imageDigest, preparation);
      if (!prepared || prepared.id !== image.id || prepared.volumes.length !== 0 ||
          !prepared.repoDigests.some(ref => ref.endsWith(`@${imageDigest}`))) refused();
      if (proof) await submitProof("artifact-verified", proof);
      const transport = preparationTransport();
      releaseUnconfirmed = true;
      const response = await request("bundle", transport);
      if (response.status !== 200) {
        discard(response);
        refused();
      }
      const bytes = await readBody(response, bundleBytes);
      transport.throwIfAborted();
      releaseUnconfirmed = false;
      if (response.headers.get("content-type") !== "application/json" ||
          createHash("sha256").update(bytes).digest("hex") !== claim.bundle_digest) refused();

      const manifest = manifestSchema.parse(parseJson(bytes));
      if (manifest.image_digest !== imageDigest) refused();
      const stageBudget = Math.floor(Math.min(preparationEnd - performance.now(), deadline - deps.now() - transportMs));
      if (stageBudget < 1) refused();
      preparation.throwIfAborted();
      const stagePath = await deps.stage({
        commit: claim.base_sha, files: manifest.files, ...(trial ? { treeSha: trial.tree_sha } : {}),
      }, stageBudget);
      if (deps.retireAcquisition) await deps.retireAcquisition();
      else await rm(acquiredGitPath, { recursive: true, force: true });
      preparation.throwIfAborted();
      if (proof) await submitProof("stage-verified", proof);

      const run = createHoldoutRunner({
        ...docker,
        // Launch by the immutable ID resolved before acquisition and bundle release.
        inspectLocalImage: async () => image,
        async startAndWait(id, input, signal, trialMode) {
          const outcome = await docker.startAndWait(id, input, signal, trialMode);
          signal.throwIfAborted();
          frame = outcome;
          return outcome;
        },
      });
      const started = performance.now();
      const result = await run({
        manifest,
        stagePath,
        ...(trial ? { trial: true } : {}),
        // Fixed profile ceilings. The API checks controller evidence before
        // launch. Results are fenced by custody, policy and result deadline.
        outerLimits: { cpuMillis: 1000, memoryBytes: 2 * 1024 ** 3, pids: 128 },
      });
      elapsed = result.verdict === "timeout" ? executionMs : Math.min(executionMs, Math.floor(performance.now() - started));
      switch (result.verdict) {
        case "base_red":
          verdict = trial ? "fail" : "red";
          reason = undefined;
          break;
        case "base_green":
          verdict = trial ? "pass" : "green";
          reason = undefined;
          break;
        case "compile_failed":
          verdict = "fail";
          reason = "compile_failed";
          break;
        case "inconsistent_result":
        case "dependency_unavailable":
        case "oom":
        case "timeout":
          reason = result.verdict;
          break;
      }
      // The pod owner fences and tears down the private daemon, including
      // containers that might have been created after an ambiguous Docker reply.
    } catch (error) {
      if (trial && isHoldoutOverlayConflict(error)) reason = "overlay_conflict";
    }
    // Successful reservation opens a separate result window on the server.
    // The receipt's preparation deadline still governs results sent before launch.
    if (releaseUnconfirmed || (launch.requested && !launch.reserved)) return 1;
    const remaining = launch.reserved ? transportMs : Math.min(transportMs, deadline - deps.now());
    if (remaining < 1) return 1;

    let evidence: object | undefined;
    if (frame?.kind === "test_completed" &&
        (reason === undefined || reason === "inconsistent_result" ||
          (reason === setupFailure && frame.declaredCase === "invalid"))) {
      evidence = { build_succeeded: true, exit_code: frame.exitCode, declared_case: frame.declaredCase };
    } else if (reason === "compile_failed" || reason === "dependency_unavailable") {
      evidence = { build_failure: reason };
    }
    if ((reason === undefined || reason === "inconsistent_result") && !evidence) refused();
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
