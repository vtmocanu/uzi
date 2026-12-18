// Issue #5142 (D10.6): the shared rig of the eval-artifact capture flight tests (eval-wall-capture.test.ts for a stub
// executor, eval-wall-capture-codex.test.ts for a Codex one). One real runner flight per test over the FakeApi's eval-wall
// routes; the client transport records, in order, every acknowledgement and artifact upload the trial sends, and lets a
// test hold the upload, the message flush or a state report. The poll interval is the test-only
// RunnerOptions.evalWallPollMs. Real time is spent only waiting for an original wall (about 3 s) to pass; the margins keep a
// slow clone from expiring it before the phase under test is reached.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { beforeEach, type TestContext } from "node:test";
import { EVAL_WALL_EXTEND_FEATURE } from "../src/eval-wall.js";
import { gitEnv, type GitCache } from "../src/git.js";
import type { RunContext } from "../src/executor.js";
import type { ClaimResponse } from "../src/protocol.js";
import { api, client, fakeGitlab, fx, git, gitlabClaim, installHarness, runner } from "./runner-harness.js";

const NONCE = "w".repeat(43);
const POLL_MS = 15;

/** What a test changes per case; reset before each one. */
export const hooks = {
  /** In request order: `ack armed=<text> refused=<text|none>` when its reply arrived, and `upload` when the request began. */
  events: [] as string[],
  /** The bodies the trial uploaded as its artifact (patch then pack). */
  uploads: [] as Buffer[],
  stateGate: undefined as ((body: { status?: string }) => Promise<void>) | undefined,
  /** Held while a message flush is open; `signal` is the request's own. */
  messagesGate: undefined as ((signal: AbortSignal) => Promise<void>) | undefined,
  /** Held while the upload request is open; `signal` is the request's own, so a gate can end the way a real transport would. */
  artifactGate: undefined as ((signal: AbortSignal) => Promise<void>) | undefined,
  features: [] as string[],
};

/** Registers the per-test harness and the per-case reset; call once at the top level of a test file. */
export function installCaptureHarness(): void {
  installHarness({
    fetch: async (url, init) => {
      const target = new URL(String(url));
      if (target.pathname.endsWith("/eval-artifact")) {
        hooks.events.push("upload");
        hooks.uploads.push(Buffer.from(init?.body as Uint8Array));
        await hooks.artifactGate?.(init?.signal ?? new AbortController().signal);
        return new Response(null, { status: 204 });
      }
      if (hooks.stateGate && target.pathname.endsWith("/state")) await hooks.stateGate(JSON.parse(String(init?.body)) as { status?: string });
      if (hooks.messagesGate && target.pathname.endsWith("/messages")) await hooks.messagesGate(init?.signal ?? new AbortController().signal);
      const reply = await fetch(url, init);
      if (target.pathname.endsWith("/eval-wall") && init?.method === "POST") {
        const body = JSON.parse(String(init.body)) as { armed_deadline_at: string; refused_deadline_at?: string };
        hooks.events.push(`ack armed=${body.armed_deadline_at} refused=${body.refused_deadline_at ?? "none"}`);
      }
      if (target.pathname.endsWith("/messages") && reply.status === 200) {
        await reply.body?.cancel();
        return new Response(null, { status: 204 });
      }
      return reply;
    },
  });
  beforeEach(async () => {
    hooks.features = [EVAL_WALL_EXTEND_FEATURE, "claim_generation_fence"];
    hooks.events = [];
    hooks.uploads = [];
    hooks.stateGate = hooks.messagesGate = hooks.artifactGate = undefined;
    api.setRegisterProtocolFeatures(hooks.features);
    api.registerNonce = NONCE;
    await client.register("worker", "base", 1);
  });
}

/** An RFC3339Nano instant for `ms` with sub-millisecond digits Date.parse drops. */
export const stamp = (ms: number, subMs = "456"): string => new Date(ms).toISOString().replace("Z", `${subMs}Z`);
export const wait = (ms: number): Promise<void> => new Promise(resolve => setTimeout(resolve, ms));
const head = (): string => execFileSync("git", ["-C", fx.originPath, "rev-parse", "HEAD"], { env: gitEnv(), encoding: "utf8" }).trim();

export async function until(condition: () => boolean, what: string, ms = 15_000): Promise<void> {
  for (const deadline = Date.now() + ms; !condition(); await wait(5)) {
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
  }
}

/** Resolves a promise by hand. */
export function latch() {
  let open!: () => void;
  const opened = new Promise<void>(resolve => { open = resolve; });
  return { opened, open };
}

/** An extendable eval trial claim whose wall is `wallText`, registered with the FakeApi. */
export function trialClaim(wallText: string): ClaimResponse {
  const claim = gitlabClaim(1, {
    kind: "eval_trial",
    issue_iid: null,
    claim_generation: 1,
    auto_approve: true,
    plan_approved: true,
    eval_trial: { base_sha: head(), wall_deadline_at: wallText, wall_extendable: true },
    secrets: { forge_pat: "", forge_fetch_pat: "fetch-only-fixture" },
  });
  api.openEvalWall(claim.run_id, wallText, 1);
  return claim;
}

export const startRunner = (executor: Parameters<typeof runner>[0], extra: Parameters<typeof runner>[3] = {}) =>
  runner(executor, fakeGitlab().gitlab, undefined, { evalWallPollMs: POLL_MS, ...extra });

const states = (runId: string) => api.states.filter(state => state.runId === runId).map(state => state.body);
const evalWallBodies = (runId: string, method: "GET" | "POST") =>
  api.evalWallRequests.filter(request => request.runId === runId && request.method === method);
/** The bodies of every acknowledgement the api received for the run, in order. */
export const ackBodies = (runId: string): Array<Record<string, unknown>> =>
  evalWallBodies(runId, "POST").map(request => request.body ?? {});

/** The trial ended with exactly one artifact upload and no failed report. */
export function assertCompleted(runId: string): void {
  assert.equal(hooks.uploads.length, 1, `uploads; reports: ${JSON.stringify(states(runId).map(body => [body.status, body.failure_reason]))}`);
  assert.deepEqual(states(runId).filter(body => body.status === "failed"), []);
}

/**
 * What the api was told while a capture followed an extension: while the capture held the acknowledgement back, only the
 * deadline already honoured (`original`, the claim's own string) was claimed as armed; `delivered` was claimed once, never
 * refused, and the api recorded that before the artifact upload began.
 */
export function assertAckedBeforeUpload(runId: string, original: string, delivered: string): void {
  const bodies = ackBodies(runId);
  assert.equal(new Set(bodies.map(body => JSON.stringify(body))).size, bodies.length, "no acknowledgement is repeated");
  assert.ok(bodies.every(body => !("refused_deadline_at" in body)), "nothing is refused");
  assert.equal(bodies.at(-1)?.armed_deadline_at, delivered, "the last acknowledgement names the api's own string");
  assert.ok(bodies.slice(0, -1).every(body => body.armed_deadline_at === original), "an earlier one names only the deadline already honoured");
  assert.deepEqual(api.evalWallRows(runId), [{ target: delivered, state: "applied" }]);
  const ack = hooks.events.indexOf(`ack armed=${delivered} refused=none`);
  const upload = hooks.events.indexOf("upload");
  assert.ok(ack >= 0 && upload >= 0 && ack < upload, `acknowledgement before the upload; events: ${JSON.stringify(hooks.events)}`);
}

export const writeWork = (ctx: RunContext): void => fs.writeFileSync(path.join(ctx.worktreePath, "eval.txt"), "trial work\n");

/** Holds the capture's Git work at `gate`, then runs `before` (which may throw) and the real capture. */
export function holdCapture(t: TestContext, entered: ReturnType<typeof latch>, gate: Promise<void>, before?: () => void): void {
  const original = git.captureEvalArtifact;
  t.mock.method(git, "captureEvalArtifact", async function (this: GitCache, ...args: Parameters<GitCache["captureEvalArtifact"]>) {
    entered.open();
    await gate;
    before?.();
    return original.apply(this, args);
  } as never);
}

export const lastReport = (runId: string) => states(runId).at(-1);

/** The text of the uploaded patch: the part of the body before the pack. */
export function uploadedPatch(): string {
  const body = hooks.uploads[0];
  assert.ok(body, "an artifact was uploaded");
  const pack = body.indexOf("PACK");
  return (pack < 0 ? body : body.subarray(0, pack)).toString("latin1");
}
