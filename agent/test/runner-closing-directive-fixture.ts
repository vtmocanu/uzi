// issue #5042 — shared scaffolding of the runner-closing-directive-*.test.ts files: a real runner over the
// harness's real git, with a fake clock, a captured mid-turn tick timer and a recording checkpoint upload.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { AsyncResource } from "node:async_hooks";
import type { Readable } from "node:stream";
import type { RunContext } from "../src/executor.js";
import type { RunRunner } from "../src/runner.js";
import { api, client, fakeGitHub, fakeGitlab, git, gitlabClaim, runnerWith } from "./runner-harness.js";
import { followSuccessfulPush } from "./publication-fixture.js";
import type { CodexExecutionSafety } from "../src/harness.js";
import type { Logger } from "../src/log.js";

export const TICK_MS = 424_242;
export const INTERVAL_MS = 1_000;
export const ENV = { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_TERMINAL_PROMPT: "0" };
export const IDENT = ["-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"];

export function gitIn(dir: string, args: string[], extraEnv: Record<string, string> = {}): string {
  return execFileSync("git", ["-C", dir, ...args], { env: { ...ENV, ...extraEnv }, encoding: "utf8" }).trim();
}

/** Commit `file` with the message `msg`; returns the new HEAD. */
export function commitMsg(tree: string, file: string, msg: string): string {
  fs.mkdirSync(path.dirname(path.join(tree, file)), { recursive: true });
  fs.writeFileSync(path.join(tree, file), `${file}\n`);
  gitIn(tree, ["add", file]);
  gitIn(tree, [...IDENT, "commit", "-q", "-m", msg]);
  return gitIn(tree, ["rev-parse", "HEAD"]);
}

export const amend = (tree: string, msg: string): string => {
  gitIn(tree, [...IDENT, "commit", "-q", "--amend", "--only", "-m", msg]);
  return gitIn(tree, ["rev-parse", "HEAD"]);
};

export type Flight = Record<string, unknown> & {
  runId: string;
  barePath: string;
  batcher: { flush: () => Promise<void> };
  steering: { markCancelled: () => void };
  closingDirective: {
    attempts: number; released: Set<string>; heldPublishes: number; heldSince?: number; trigger?: { shas: string[] };
    uploadedTips: string[]; uploadOverflow: boolean; snapshot?: { has: (s: string) => boolean };
  };
};
export type Decision = { action: string; followUp?: string };

export interface Scene {
  ctx: RunContext;
  f: Flight;
  r: RunRunner;
  iid: number;
  claim: ReturnType<typeof gitlabClaim>;
  clock: { t: number };
  /** Every tip the run uploaded, in order. */
  uploads: string[];
  /** Worker status lines on the run feed so far. */
  feed: () => Promise<string[]>;
  /** Fire the captured mid-turn tick and resolve with its outcome. */
  tick: () => Promise<string>;
  done: () => Promise<Decision>;
  midRun: () => Promise<Decision>;
  routine: () => Promise<void>;
  /** Advance the fake clock past the checkpoint interval. */
  elapse: (ms?: number) => void;
  /** Fields merged into the executor's result when the body returns. */
  result: Record<string, unknown>;
  /** End the executor by throwing `error` once the body returns (a limit park, a credential switch, a shutdown). */
  endWith: (error: unknown) => void;
}

let nextIid = 5_042_000;

export interface Options {
  claim?: Record<string, unknown>;
  /** Answer for the Nth upload (default: confirmed). */
  publish?: (n: number, tip: string) => unknown;
  /** Wait for the run to end; otherwise the test body's own outcome is returned. */
  tickRig?: boolean;
  /** Reuse an issue number (a second run on the same branch). */
  iid?: number;
  /** Extra checkpoint test hooks. */
  hooks?: Record<string, unknown>;
  /** Fields merged into the executor's result (e.g. a declared `nonClosing`). */
  result?: Record<string, unknown>;
  /** Let the fake forge follow the finalize push, so a clean run reaches `completed`. */
  follow?: boolean;
  /** A Codex-style execution safety on the executor (checkpoint permits). */
  safety?: CodexExecutionSafety;
  /** Use the fake GitHub client (a GitHub claim must be passed in `claim`). */
  github?: boolean;
  /** A recording logger for the runner (assert on its log lines). */
  logger?: Logger;
}

export const CONFIRMED = { ok: true, body: { published: true, ref: "refs/uzi-checkpoints/fixture" } };

/** Drives one run: the body runs inside the executor's turn, after the flight is captured. */
export async function scenario(opts: Options, body: (s: Scene) => Promise<void>): Promise<{ runId: string; iid: number; status: string | undefined; uploads: string[] }> {
  const iid = opts.iid ?? nextIid++;
  const uploads: string[] = [];
  client.publishCheckpoint = async (_id, tip, pack: Readable) => {
    for await (const _chunk of pack) { /* drain the real producer */ }
    const n = uploads.length;
    uploads.push(tip);
    return (opts.publish?.(n, tip) ?? CONFIRMED) as never;
  };
  const clock = { t: 1_000_000 };
  let tickCb: (() => void) | undefined;
  const outcomes: string[] = [];
  const waiters: Array<(o: string) => void> = [];
  let failure: unknown;
  let ending: unknown;
  let flight: Flight | undefined;
  const { gitlab, pr } = fakeGitlab();
  if (opts.follow) followSuccessfulPush(git, pr, true);
  const { github } = fakeGitHub();
  const result: Record<string, unknown> = { ...opts.result };
  const claim = gitlabClaim(iid, opts.claim ?? {});
  const runner = runnerWith(() => ({
    executor: {
      run: async (ctx: RunContext) => {
        try {
          await ctx.secretRemediationGate!();
          assert.ok(flight, "flight captured");
          const f = flight;
          const feed = async (): Promise<string[]> => {
            // flush() returns at once while the batcher's periodic send is in flight and leaves anything emitted
            // after that send started unsent, so under load a fresh line could be missing. flushOwnedMessages joins
            // the in-flight send first, then sends the rest; it reports whether nothing was left buffered.
            let drained = false;
            for (let i = 0; i < 20 && !drained; i++) {
              const owned = (f.batcher as unknown as { flushOwnedMessages: (signal: AbortSignal) => Promise<boolean> }).flushOwnedMessages;
              drained = await owned.call(f.batcher, new AbortController().signal);
            }
            assert.ok(drained, "the batcher drained within 20 flushes");
            return api.messages(f.runId).filter((m) => m.kind === "status" && m.agent === "worker").map((m) => String(m.payload.text));
          };
          await body({
            ctx, f, r: runner, iid, claim, clock, uploads, feed,
            tick: () => {
              assert.ok(tickCb, "the tick timer is armed");
              const next = new Promise<string>((resolve) => waiters.push(resolve));
              tickCb();
              return next;
            },
            done: async () => (await ctx.secretRemediationGate!()) as Decision,
            midRun: async () => (await ctx.midRunSecretRemediation!()) as Decision,
            routine: async () => { await ctx.checkpoint!({ reap: false }); },
            elapse: (ms = INTERVAL_MS + 1) => { clock.t += ms; },
            result,
            endWith: (error) => { ending = error; },
          });
        } catch (e) {
          failure = e;
          throw e;
        }
        if (ending !== undefined) throw ending;
        return { branch: ctx.branch, ...result };
      },
      ...(opts.safety ? { safety: opts.safety } : {}),
    },
  }), gitlab, undefined, opts.logger, {
    ...(opts.github ? { github } : {}),
    checkpointIntervalMs: INTERVAL_MS,
    now: () => clock.t,
    checkpointTestHooks: {
      retryBackoffMs: [0, 0] as const,
      ...(opts.tickRig
        ? { onTickOutcome: (o: string) => { outcomes.push(o); waiters.shift()?.(o); } }
        : {}),
      ...opts.hooks,
    },
    ...(opts.tickRig
      ? {
          checkpointTickIntervalMs: TICK_MS,
          setTickTimer: (cb: () => void) => {
            tickCb = AsyncResource.bind(cb);
            return () => undefined;
          },
        }
      : {}),
  });
  const originalGate = (runner as unknown as { runSecretRemediationGate: (f: Flight, ...a: unknown[]) => Promise<unknown> }).runSecretRemediationGate.bind(runner);
  (runner as unknown as { runSecretRemediationGate: unknown }).runSecretRemediationGate = async (f: Flight, ...rest: unknown[]) => {
    flight = f;
    return originalGate(f, ...rest);
  };
  await runner.execute(claim);
  if (failure) throw failure;
  const status = api.states.filter((s) => s.runId === claim.run_id).map((s) => String(s.body.status))
    .filter((st) => st === "completed" || st === "failed")[0];
  return { runId: claim.run_id, iid, status, uploads };
}

export const CLOSING = (iid: number): string => `Fix the thing\n\nCloses #${iid}\n`;
export const REFS = (iid: number): string => `Fix the thing\n\nRefs #${iid}\n`;
export const lines = (feed: string[], re: RegExp): string[] => feed.filter((t) => re.test(t));
