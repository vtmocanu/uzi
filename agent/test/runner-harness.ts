// issue #1783 — install the hermetic quiescence view (an empty fake proc root) for any test file
// importing this module, so a bare single-file run (`node --import tsx --test test/<file>.test.ts`,
// which has no `npm test` preload) never reaps against the host's live process table. The module is
// evaluated once per process (it is the same module the preload loads), so this import neither
// re-runs nor clobbers a view a test later installs explicitly.
import { resetResidueQuarantineAfterEach } from "./setup/hermetic-proc.js";
import { afterEach, beforeEach, type TestContext } from "node:test";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type { SDKMessage } from "@anthropic-ai/claude-agent-sdk";
import { FakeApi } from "./fake-api.js";
import { makeFixture, type Fixture } from "./fixture-repo.js";
import { makeClaim, nullLogger, testGitCacheOptions } from "./helpers.js";
import { WorkerClient } from "../src/client.js";
import { GitCache, type GitCacheOptions } from "../src/git.js";
import { MessageBatcher } from "../src/batcher.js";
import { defaultGitleaksShim } from "./gitleaks-shim.js";
import {
  type Executor,
  type RunContext,
  type ExecutorResult,
} from "../src/executor.js";
import { type SdkQueryFn } from "../src/sdk-executor.js";
import {
  GitLabClient,
  ForgejoClient,
  GitHubClient,
  type FetchFn,
  type FetchResponse,
} from "../src/forge.js";
import {
  RunRunner,
  type ExecutorFactory,
  type RunnerOptions,
} from "../src/runner.js";
import type { PlanVerdict } from "../src/steering.js";
import type { Logger } from "../src/log.js";
import { portableTeardownTestDeps } from "./teardown-fixtures.js";
import type { UserInput } from "../src/protocol.js";

export const TOKEN = "tkn-runner-123456";

export let api: FakeApi;
export let baseUrl: string;
export let fx: Fixture;
export let git: GitCache;
export let client: WorkerClient;
export let homeDir: string;

/**
 * Register the per-test harness. Call ONCE at the top level of each
 * runner-*.test.ts. The exported bindings above are ES live bindings, so a
 * test body reads whatever this hook most recently assigned -- which is why
 * splitting runner.test.ts needed no edits inside any test body.
 */
export function installHarness(
  clientOptions: { httpTimeoutMs?: number; fetch?: typeof fetch } = {},
  beforeCleanup?: () => Promise<void>,
): void {
  // issue #2213: a runner flow over a planted unreadable process latches the worker-wide quarantine.
  resetResidueQuarantineAfterEach();
  beforeEach(async (t) => { await setUpHarness(t, clientOptions); });

  afterEach(async () => {
    // Node runs afterEach before t.after. Join test-owned flights while their API and paths
    // still exist; a t.after join alone can otherwise recreate a fixture after its removal.
    await tearDownHarness(beforeCleanup);
  });
}

/** The per-test setup installHarness registers as beforeEach; exported so one test can tear down and rebuild a fresh scene. */
export async function setUpHarness(
  t: { fullName?: string; name: string },
  clientOptions: { httpTimeoutMs?: number; fetch?: typeof fetch } = {},
): Promise<void> {
  api = new FakeApi(TOKEN);
  baseUrl = await api.listen();
  fx = makeFixture({}, { testName: t.fullName ?? t.name });
  git = new GitCache(fx.dataDir, nullLogger(), undefined, testGitCacheOptions({ gitleaksBin: defaultGitleaksShim() }));
  homeDir = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), "uzi-runnerhome-"));
  client = new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
    sleep: async () => {},
    terminalRetrySchedule: [1, 1],
    ...clientOptions,
  });
}

/** The per-test teardown installHarness registers as afterEach. */
export async function tearDownHarness(beforeCleanup?: () => Promise<void>): Promise<void> {
  try {
    if (beforeCleanup) await beforeCleanup();
  } finally {
    try {
      await api.close();
    } finally {
      try {
        fx.cleanup();
      } finally {
        fs.rmSync(homeDir, { recursive: true, force: true });
      }
    }
  }
}

/**
 * A brand new GitCache over the same data dir with its own options (e.g. process nonce): no
 * in-process refusal state of the GitCache survives. The WorkerClient (and anything installed on
 * it), the fake api and module-level state persist, so this is not a full process restart.
 */
export function restartGitCache(opts: GitCacheOptions = {}): GitCache {
  git = new GitCache(fx.dataDir, nullLogger(), undefined,
    testGitCacheOptions({ gitleaksBin: defaultGitleaksShim(), ...opts }));
  return git;
}

// PRD #51 M3 (b): the run's working tree is the RUNNER CLONE under runner/, not a
// linked worktree under worktrees/.
export function worktreeDirFor(iid: number): string {
  const repoDir = path
    .basename(git.barePathFor(fx.originPath))
    .replace(/\.git$/, "");
  return path.join(fx.dataDir, "runner", repoDir, `issue-${iid}`);
}

/**
 * issue #2213: run `plant` right AFTER the run's clone fetch returns. The worker-wide residue check
 * (RunRunner.checkWorkerResidueBeforeFetch) now runs before every fetch and refuses a planted
 * unreadable, unattributed process there, so a test of a LATER proof site (the seed, a park, the
 * finalize gate, the terminal retire) plants its process after the fetch, exactly where a survivor
 * the earlier scans missed would appear. Patches this test's own GitCache (the harness builds a
 * fresh one per test), so nothing needs restoring.
 */
export function plantAfterFetch(plant: () => void): void {
  const real = git.ensureClone.bind(git);
  git.ensureClone = (async (...a: Parameters<typeof real>) => {
    const out = await real(...a);
    plant();
    return out;
  }) as typeof git.ensureClone;
}

export function isAlive(pid: number): boolean {
  try {
    process.kill(pid, 0);
    return true;
  } catch {
    return false;
  }
}

export async function waitDead(pid: number, timeoutMs = 2000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (isAlive(pid) && Date.now() < deadline)
    await new Promise((r) => setTimeout(r, 10));
}

export interface MrCall {
  url: string;
  method: string;
  headers: Record<string, string>;
  body?: string;
}

/** PRD #1798 M6: the fake forge's single PR, as the detail read (getMergeRequest) reports it. A
 *  successful create POST sets `description` (unless the PR was adopted, `existing`), and every
 *  successful body write replaces it, so a read after a write sees what was written. */
export interface FakePr {
  head: string;
  target: string;
  description: string;
  /** The PR title: set from the create POST (unless adopted), `existingTitle` for an adopted PR,
   *  and replaced by every successful title write. */
  title: string;
}

/** PRD #1226 M4 (D5): options for the PR-head read (getMergeRequestHead). `head` is the SHA the
 *  fake answers on the single-item GET; `headStatus` (default 200) models an unverifiable read (a
 *  non-200 makes getMergeRequestHead throw a ForgeError). Absent ⇒ the GET answers an empty head,
 *  which every read refuses (legacy behavior: no head is verified, no description is read). */
export interface FakeForgeOpts {
  head?: string;
  headStatus?: number;
  /** Status for the body-rewrite PUT/PATCH (default 200); a non-2xx makes updateMergeRequestDescription throw a ForgeError (the add-Closes reconcile failure). */
  putStatus?: number;
  /** PRD #1798 M6: the PR's target branch (default "main"). */
  target?: string;
  /** PRD #1798 M6: an ADOPTED PR. The PR already carries this description, and the create POST
   *  (which a real forge answers with the existing PR) leaves it unchanged. */
  existing?: string;
  /** The title an ADOPTED PR (`existing`) already carries (default "Existing PR title"). */
  existingTitle?: string;
  /** Leave `title` out of the GET detail, as a forge answering without one would. */
  omitTitle?: boolean;
  /** Status for a title-only PUT/PATCH (default 200); a non-2xx leaves the title unchanged and
   *  makes updateMergeRequestTitle throw a ForgeError. Description writes keep `putStatus`. */
  titleWriteStatus?: number;
  /** Per-write statuses for title-only writes, consumed in order before `titleWriteStatus` applies. */
  titleWriteStatuses?: number[];
  /** A title-only write answers 2xx but leaves the title unchanged (a forge that drops the edit). */
  titleWriteIgnored?: boolean;
  /** PRD #1798 M6: called after each successful body write with the fake PR (already updated), so a
   *  test can move the head or edit the description at a given write (or, by changing `headStatus`
   *  on the options object it passed, make later reads fail). */
  onWrite?: (pr: FakePr, description: string) => void;
  /** PRD #1798 M6: answers a request before the fake does (the request is still recorded). Return
   *  undefined to let the fake answer. A test uses it for a response the options cannot express (a
   *  real streamed Response over a byte cap, a slow create). */
  intercept?: (req: { method: string; url: string }, pr: FakePr) => Promise<FetchResponse | undefined> | FetchResponse | undefined;
}

/** A captured fake forge. `calls` holds the create POSTs and the body writes (PUT/PATCH), `reads`
 *  the single-item GETs, and `all` every request in order. PRD #1798 M6: the description publisher
 *  reads every PR it opens, so a count of the MRs a run opened reads `calls`, and a test of the
 *  interlock's read/write order reads `all`. */
export interface FakeForge {
  calls: MrCall[];
  reads: MrCall[];
  all: MrCall[];
  pr: FakePr;
}

/** The shared transport of the three driver fakes: `detail` renders the GET body, `created` the
 *  create response, `field` names the create/update body field that carries the description. */
function fakeTransport(
  opts: FakeForgeOpts,
  detail: (pr: FakePr, head: string) => unknown,
  created: () => unknown,
  field: "description" | "body",
): FakeForge & { fetchFn: FetchFn } {
  const calls: MrCall[] = [];
  const reads: MrCall[] = [];
  const all: MrCall[] = [];
  const pr: FakePr = { head: opts.head ?? "", target: opts.target ?? "main", description: opts.existing ?? "",
    title: opts.existingTitle ?? (opts.existing !== undefined ? "Existing PR title" : ""),
  };
  const fetchFn: FetchFn = async (url, init) => {
    const call = { url, method: init.method, headers: init.headers, body: init.body };
    all.push(call);
    const answer = await opts.intercept?.({ method: init.method, url }, pr);
    if (answer) {
      (init.method === "GET" ? reads : calls).push(call);
      return answer;
    }
    if (init.method === "GET") {
      reads.push(call);
      const status = opts.headStatus ?? 200;
      const body = detail(pr, pr.head) as Record<string, unknown>;
      if (!opts.omitTitle) body["title"] = pr.title;
      return { status, text: async () => JSON.stringify(body) };
    }
    calls.push(call);
    // PRD #1225 (CodeRabbit !1254): the interlock reconcile rewrites the MR body (GitLab PUT,
    // Forgejo/GitHub PATCH). Answer 2xx so updateMergeRequestDescription succeeds.
    if (init.method === "PUT" || init.method === "PATCH") {
      const sent = JSON.parse(init.body ?? "{}") as Record<string, unknown>;
      // A write carries a description, a title, or both; each field present is applied on its own
      // (a title-only write never touches the description, a description-only write never the title).
      const hasDescription = field in sent || !("title" in sent);
      const hasTitle = "title" in sent;
      let status = 200;
      if (hasDescription) {
        status = opts.putStatus ?? 200;
        if (status >= 200 && status < 300) {
          const next = String(sent[field] ?? "");
          pr.description = next;
          opts.onWrite?.(pr, next);
        }
      }
      if (hasTitle) {
        const titleStatus = hasDescription ? status : (opts.titleWriteStatuses?.shift() ?? opts.titleWriteStatus ?? 200);
        if (titleStatus >= 200 && titleStatus < 300 && (hasDescription || !opts.titleWriteIgnored)) pr.title = String(sent["title"]);
        status = titleStatus;
      }
      return { status, text: async () => "{}" };
    }
    if (opts.existing === undefined) {
      const sent = JSON.parse(init.body ?? "{}") as Record<string, unknown>;
      pr.description = String(sent[field] ?? "");
      pr.title = String(sent["title"] ?? "");
    }
    return { status: 201, text: async () => JSON.stringify(created()) };
  };
  return { calls, reads, all, pr, fetchFn };
}

/** A GitLab client whose transport is captured; opens MR !42 with no network. The GET answers the
 *  MR detail (`sha`, `target_branch`, `description`, `state`) at `headStatus`, so an interlocked run
 *  can verify (or fail to verify) H and the publisher can read the description. */
export function fakeGitlab(opts: FakeForgeOpts = {}): { gitlab: GitLabClient } & FakeForge {
  const t = fakeTransport(
    opts,
    (pr, sha) => ({ sha, target_branch: pr.target, description: pr.description, state: "opened" }),
    () => ({ iid: 42, web_url: "https://gitlab.example.test/org/repo/-/merge_requests/42" }),
    "description",
  );
  return { gitlab: new GitLabClient({ fetchFn: t.fetchFn }), calls: t.calls, reads: t.reads, all: t.all, pr: t.pr };
}

/** A Forgejo client whose transport is captured; opens PR #42 with no network. The GET answers
 *  `{ head: { sha }, base: { ref }, body, state }` at `headStatus`. */
export function fakeForgejo(opts: FakeForgeOpts = {}): { forgejo: ForgejoClient } & FakeForge {
  const t = fakeTransport(
    opts,
    (pr, sha) => ({ head: { sha }, base: { ref: pr.target }, body: pr.description, state: "open", merged: false }),
    () => ({ number: 42, html_url: "https://forgejo.example.test/org/repo/pulls/42" }),
    "body",
  );
  return { forgejo: new ForgejoClient({ fetchFn: t.fetchFn }), calls: t.calls, reads: t.reads, all: t.all, pr: t.pr };
}

/** A GitHub client whose transport is captured; opens PR #42 with no network. The GET answers
 *  `{ head: { sha }, base: { ref }, body, state }` at `headStatus`. */
export function fakeGitHub(opts: FakeForgeOpts = {}): { github: GitHubClient } & FakeForge {
  const t = fakeTransport(
    opts,
    (pr, sha) => ({ head: { sha }, base: { ref: pr.target }, body: pr.description, state: "open", merged: false }),
    () => ({ number: 42, html_url: "https://github.com/org/repo/pull/42" }),
    "body",
  );
  return { github: new GitHubClient({ fetchFn: t.fetchFn }), calls: t.calls, reads: t.reads, all: t.all, pr: t.pr };
}

export function runner(
  executor: Executor,
  gitlab: GitLabClient,
  joinToken?: string,
  extra?: Partial<RunnerOptions>,
): RunRunner {
  // Wrap the single executor as a factory (PRD #42): each execute() gets it back.
  // The per-run-executor tests below inject a real per-run factory instead.
  return runnerWith(() => ({ executor }), gitlab, joinToken, nullLogger(), extra);
}

export function runnerWith(
  makeExecutor: ExecutorFactory,
  gitlab: GitLabClient,
  joinToken?: string,
  log: Logger = nullLogger(),
  extra?: Partial<RunnerOptions>,
): RunRunner {
  return new RunRunner(client, git, makeExecutor, log, 20, joinToken, {
    pollMs: 5,
    planApprovalTimeoutMs: 0, // disabled — the gate resolves from injected inputs
    // PRD #88 D-W. NOT a speed knob, and deliberately NOT 0 (which disables the
    // deadline the way planApprovalTimeoutMs above is disabled). A clarification park
    // blocks by design, so every way of breaking it — an autopilot run that stops
    // short-circuiting, an id that stops being re-used — makes the park never resolve.
    // On the 24h production default that surfaces as a wall-clock TEST TIMEOUT, and
    // `node --test` prints `ℹ fail 0` while timing out (CLAUDE.md, measured twice on
    // PRD #121). So the mutation controls for the ask_user tests below would have
    // "reddened" in exactly the shape this repo warns is unreadable. A bounded
    // deadline turns each of those hangs into a NAMED failure: the run fails with
    // REASON_QUESTION_TIMEOUT and the assertion that fires says which property broke.
    // Generous relative to the 5ms poll, so it is never reached while an answer is
    // actually being delivered.
    questionTimeoutMs: 600,
    // PRD #1798 M6: no wall-clock wait before the publisher re-reads a PR whose head lags.
    prDescriptionHeadLagMs: 0,
    gitlab,
    teardownTestDeps: portableTeardownTestDeps,
    // Spread LAST so a test can override checkpointIntervalMs / now (PRD #267) and any
    // other RunnerOptions field. Optional: existing call sites pass nothing.
    ...extra,
    // Checkpoint publish retries (HTTP 5xx) wait no real backoff; a test that passes its own
    // checkpointTestHooks keeps this default unless it sets retryBackoffMs itself.
    checkpointTestHooks: { retryBackoffMs: [0, 0], ...extra?.checkpointTestHooks },
  });
}

/**
 * issue #279: the UNDECLARED zero-diff guard fails an ISSUE run whose agent committed
 * NOTHING (a confirmed-empty diff, changedFiles → []). The fake executors/queries in
 * these tests drive a run to completion WITHOUT writing to the runner clone, so a real
 * diff is empty and would now trip the guard. A test modelling a run that COMMITTED work
 * calls this to make the diff non-empty, exactly as a real committing run would produce.
 * (StubExecutor commits a real file, so its tests exercise the REAL changedFiles and do
 * not need this.)
 */
export function simulateCommittedWork(files: string[] = ["src/impl.ts"]): void {
  git.changedFiles = (async () => files) as typeof git.changedFiles;
}

export const gitlabClaim = (iid: number, overrides = {}) =>
  makeClaim({
    issue_iid: iid,
    issue_title: `Fix thing ${iid}`,
    repo: {
      id: "r1",
      url: "https://gitlab.example.test/org/repo",
      clone_url: fx.originPath,
      default_branch: "main",
    },
    last_seq: 0,
    secrets: {
      forge_pat: "fixture-forge-pat-000000",
      anthropic_oauth_token: "dummy-oauth-do-not-scan",
    },
    ...overrides,
  });


// --- end-to-end: the real SdkExecutor driven through the runner --------------

export function assistant(content: unknown[], sessionId = "sess-e2e"): SDKMessage {
  return {
    type: "assistant",
    session_id: sessionId,
    message: { content },
  } as unknown as SDKMessage;
}
export function resultOk(sessionId = "sess-e2e"): SDKMessage {
  return {
    type: "result",
    subtype: "success",
    is_error: false,
    num_turns: 1,
    session_id: sessionId,
  } as unknown as SDKMessage;
}
/** A queryFn that yields the plan turn, then the done turn. */
export function planThenDoneQuery(): SdkQueryFn {
  const scripts: SDKMessage[][] = [
    [
      assistant([
        {
          type: "tool_use",
          id: "p",
          name: "mcp__uzi__submit_plan",
          input: { plan_md: "# PLAN\n- do it" },
        },
      ]),
      resultOk(),
    ],
    [
      assistant([
        { type: "text", text: "done implementing" },
        { type: "tool_use", id: "d", name: "mcp__uzi__signal_done", input: {} },
      ]),
      resultOk(),
    ],
  ];
  let i = 0;
  return (params) => {
    const script = scripts[Math.min(i, scripts.length - 1)]!;
    i++;
    return (async function* () {
      for await (const _ of params.prompt) {
        /* drain */
      }
      for (const m of script) yield m;
    })();
  };
}

/** Like planThenDoneQuery, but the submit_plan call carries a `milestones` list
 *  (PRD #122 M1). Passing `undefined` omits the field entirely, proving the
 *  back-compat "no milestones" shape. */
export function planWithMilestonesThenDoneQuery(
  milestones: Array<{ id: string; title: string }> | undefined,
): SdkQueryFn {
  const planInput: Record<string, unknown> = { plan_md: "# PLAN\n- do it" };
  if (milestones !== undefined) planInput["milestones"] = milestones;
  const scripts: SDKMessage[][] = [
    [
      assistant([
        { type: "tool_use", id: "p", name: "mcp__uzi__submit_plan", input: planInput },
      ]),
      resultOk(),
    ],
    [
      assistant([
        { type: "text", text: "done implementing" },
        { type: "tool_use", id: "d", name: "mcp__uzi__signal_done", input: {} },
      ]),
      resultOk(),
    ],
  ];
  let i = 0;
  return (params) => {
    const script = scripts[Math.min(i, scripts.length - 1)]!;
    i++;
    return (async function* () {
      for await (const _ of params.prompt) {
        /* drain */
      }
      for (const m of script) yield m;
    })();
  };
}

export function input(kind: UserInput["kind"], body?: string): UserInput {
  return { id: 1, kind, body: body ?? null };
}



export type PlanVerdictKind = PlanVerdict["kind"];

// --- PRD #42 M1: per-run executor + HOME isolation + secret eviction ----------

export interface Deferred {
  promise: Promise<void>;
  resolve: () => void;
}
export function deferred(): Deferred {
  let resolve!: () => void;
  const promise = new Promise<void>((r) => (resolve = () => r()));
  return { promise, resolve };
}

/** Resolves once `n` participants have arrived (idempotent past n). */
export function barrier(n: number): { arrive: () => void; ready: Promise<void> } {
  let count = 0;
  const d = deferred();
  return {
    arrive: () => {
      if (++count >= n) d.resolve();
    },
    ready: d.promise,
  };
}

/**
 * A fake executor modelling the B1 reap: run() "spawns" its injected pids into a
 * PRIVATE set (mirroring SdkExecutor.spawnedPids), signals it is mid-run, then
 * blocks on a gate so the test can hold two runs live at once; killAgentTree reaps
 * ITS set into a shared log and clears it. One instance per run (from the factory)
 * is the whole point — a single shared instance would let one run's reap clear
 * another's set (the pre-#42 hazard).
 */
export class FakeReapExecutor implements Executor {
  private readonly live = new Set<number>();
  constructor(
    private readonly runId: string,
    private readonly injected: readonly number[],
    private readonly killLog: Array<{ runId: string; pid: number }>,
    private readonly onSpawned: () => void,
    private readonly gate: Promise<void>,
  ) {}
  async run(ctx: RunContext): Promise<ExecutorResult> {
    for (const p of this.injected) this.live.add(p);
    this.onSpawned();
    await this.gate;
    return { branch: ctx.branch };
  }
  killAgentTree(): void {
    for (const pid of this.live) this.killLog.push({ runId: this.runId, pid });
    this.live.clear();
  }
  livePids(): number[] {
    return [...this.live].sort((a, b) => a - b);
  }
}

/** A logger that records every secret registered/evicted, for the eviction tests. */
export function secretRecordingLogger(): {
  logger: Logger;
  added: string[];
  removed: string[];
} {
  const added: string[] = [];
  const removed: string[] = [];
  const self: Logger = {
    debug() {},
    info() {},
    warn() {},
    error() {},
    addSecret: (s) => {
      added.push(s);
    },
    removeSecret: (s) => {
      removed.push(s);
    },
    child: () => self,
  };
  return { logger: self, added, removed };
}

// Issue #5275: drive a status message's network send by hand so a test can prove a runner flush JOINS it.
// The batch timer's setTimeout is captured while scheduleFlush arms it, so the timer callback is fired at the
// flush's entry (the status is still buffered) and its POST is the one the join must wait for, with no sleeps.
function captureBatchTimers(t: TestContext): { batchers: Set<MessageBatcher>; fire: () => void } {
  const captured: (() => void)[] = [];
  const batchers = new Set<MessageBatcher>();
  const original = (MessageBatcher.prototype as any).scheduleFlush as () => void;
  t.mock.method(MessageBatcher.prototype as any, "scheduleFlush", function (this: unknown) {
    const orig = globalThis.setTimeout;
    globalThis.setTimeout = ((cb: () => void) => {
      captured.push(cb);
      return { unref() {} };
    }) as unknown as typeof setTimeout;
    batchers.add(this as unknown as MessageBatcher);
    try { return original.call(this); } finally { globalThis.setTimeout = orig; }
  });
  return { batchers, fire: () => { for (const cb of captured.splice(0)) cb(); } };
}

export interface StatusSendHold {
  /** Ordered markers: status-start, status-settled:ack|rejected, state-call. */
  readonly order: string[];
  /** Why the held POST was released: "joined" (a flushJoined waiter registered), "state-call", "watchdog" or "cleanup". */
  readonly reason: "joined" | "state-call" | "watchdog" | "cleanup" | undefined;
  /** True when the carrying POST started synchronously inside the fired batch-timer callback. */
  readonly startedInTimer: boolean;
  readonly statusSeq: number | undefined;
  /** Whether the status seq was still buffered in a batcher when the state call began. */
  readonly bufferedAtStateCall: boolean;
  /** Call at entry of the state-call mock: records it and releases the held POST. */
  stateCall(): void;
  /** Call from the test's finally: releases the held POST and stops the watchdog and poll (idempotent). */
  cleanup(): void;
}

/**
 * Hold the first POST carrying a status message matching `match` open until either the runner's flush has
 * JOINED it (a flushJoined waiter is registered for its seq) or the state call starts, whichever is first.
 * The flush wrapper fires the captured batch timers when the flush starts with that status still buffered,
 * so the timer owns the send. `failOnce` makes the held POST reject once released instead of delivering.
 */
export function holdStatusSend(t: TestContext, client: WorkerClient, opts: { match: RegExp; failOnce?: boolean }): StatusSendHold {
  const carries = (m: { kind?: string; payload?: unknown }): boolean =>
    m.kind === "status" && opts.match.test(String((m.payload as { text?: unknown } | undefined)?.text));
  const timers = captureBatchTimers(t);
  const state = {
    order: [] as string[],
    reason: undefined as StatusSendHold["reason"],
    startedInTimer: false,
    statusSeq: undefined as number | undefined,
    bufferedAtStateCall: false,
  };
  let released = false;
  let firing = false;
  let fired = false;
  let seen = false;
  let poll: NodeJS.Immediate | undefined;
  let open!: () => void;
  const gate = new Promise<void>((resolve) => { open = resolve; });
  const release = (reason: NonNullable<StatusSendHold["reason"]>): void => {
    if (released) return;
    released = true;
    state.reason = reason;
    clearTimeout(watchdog);
    if (poll) clearImmediate(poll);
    open();
  };
  const watchdog = setTimeout(() => release("watchdog"), 10_000);
  watchdog.unref();
  t.after(() => release("cleanup"));

  const post = client.postMessages.bind(client);
  t.mock.method(client, "postMessages", async (...args: Parameters<typeof post>) => {
    const msg = args[1].find(carries);
    if (msg === undefined || seen) return post(...args);
    seen = true;
    state.statusSeq = msg.seq;
    if (firing) state.startedInTimer = true;
    state.order.push("status-start");
    await gate;
    if (opts.failOnce) {
      state.order.push("status-settled:rejected");
      throw new Error("network down");
    }
    const result = await post(...args);
    state.order.push("status-settled:ack");
    return result;
  });

  const flush = (MessageBatcher.prototype as any).flush as (...a: unknown[]) => Promise<void>;
  t.mock.method(MessageBatcher.prototype as any, "flush", async function (this: any, ...args: unknown[]) {
    const holds = !fired && (this.buffer as { msg: { kind?: string; payload?: unknown } }[]).some((b) => carries(b.msg));
    if (!holds) return flush.apply(this, args);
    fired = true;
    firing = true;
    try { timers.fire(); } finally { firing = false; }
    try {
      return await flush.apply(this, args);
    } finally {
      // The flush has returned; a joining caller registers its waiter before the next macrotask.
      const arm = (): void => {
        poll = setImmediate(() => {
          if (released) return;
          const waiters = this.ackWaiters as Set<{ seq: number }>;
          if ([...waiters].some((w) => w.seq === state.statusSeq)) release("joined");
          else arm();
        });
      };
      arm();
    }
  });

  return Object.assign(state, {
    stateCall(): void {
      state.order.push("state-call");
      state.bufferedAtStateCall = [...timers.batchers].some((b) =>
        (b as unknown as { buffer: { msg: { seq: number } }[] }).buffer.some((x) => x.msg.seq === state.statusSeq));
      release("state-call");
    },
    cleanup(): void { release("cleanup"); },
  });
}
