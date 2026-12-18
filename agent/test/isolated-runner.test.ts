// PRD #1906 M4: the IsolatedRunner (fail-closed preflight, lifecycle, no git) and the
// worker's routing and isolated_fetch_v1 advertisement.

import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

import { ActiveRunRegistry } from "../src/active-run-registry.js";
import { RequestError, type WorkerClient } from "../src/client.js";
import type { Config } from "../src/config.js";
import type { ChatRunner } from "../src/chat-runner.js";
import type { IsolatedContext } from "../src/isolated-executor.js";
import { IsolatedRunner, preflightReason, type IsolatedRunnerOptions } from "../src/isolated-runner.js";
import type { JudgeRunner } from "../src/judge-runner.js";
import type { ChatClaimResponse, ClaimResponse, StateAck, StateRequest } from "../src/protocol.js";
import type { ReviewRunner } from "../src/review-runner.js";
import type { RunRunner } from "../src/runner.js";
import { JobRunner } from "../src/job-runner.js";
import { ISOLATED_FETCH_CAPABILITY, ISOLATED_JOB_CAPABILITY, Worker } from "../src/worker.js";
import { nullLogger, recordingLogger } from "./helpers.js";
import { secretRecordingLogger } from "./runner-harness.js";

const CRED = "iso-cred-" + "test-only-abcdef";

let dataDir: string;
let caFile: string;

beforeEach(() => {
  dataDir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-isolated-runner-"));
  caFile = path.join(dataDir, "fetcher-ca.pem");
  fs.writeFileSync(caFile, "not parsed by these tests\n");
});
afterEach(() => fs.rmSync(dataDir, { recursive: true, force: true }));

function isolatedClaim(over: Partial<ClaimResponse> = {}): ClaimResponse {
  return {
    run_id: "iso-1",
    kind: "issue",
    issue_iid: null,
    issue_title: "Compare datasheets",
    issue_description: "Read the vendor datasheets.",
    repo: {},
    secrets: { forge_pat: "", anthropic_oauth_token: "oauth-dummy" },
    last_seq: 0,
    claim_generation: 3,
    agents: [],
    isolated_fetch: { credential: CRED, profile: "vendor-docs", hosts: ["docs.example.com"] },
    ...over,
  } as unknown as ClaimResponse;
}

function recordingClient(): { client: WorkerClient; states: StateRequest[] } {
  const states: StateRequest[] = [];
  const client = {
    reportState: async (_runId: string, body: StateRequest) => {
      states.push(body);
      return { applied: true };
    },
    postMessages: async () => ({}),
  } as unknown as WorkerClient;
  return { client, states };
}

const noCancel = (): IsolatedRunnerOptions["makeSource"] => () => ({ start() {}, stop: async () => {} });

function runner(client: WorkerClient, over: Partial<IsolatedRunnerOptions> & { ran?: IsolatedContext[] } = {}): IsolatedRunner {
  const ran = over.ran ?? [];
  return new IsolatedRunner(client, nullLogger(), {
    dataDir,
    fetcherUrl: "https://uzi-fetcher.test:8443",
    fetcherCaFile: caFile,
    batchMs: 5,
    makeSource: noCancel(),
    // Pinned: the default reads process.env.UZI_UID_SPLIT, which would make this file
    // depend on the environment it runs in. The split case is its own test below.
    splitActive: false,
    executor: {
      run: async (ctx) => {
        ran.push(ctx);
        assert.ok(fs.statSync(ctx.workspace).isDirectory(), "the workspace exists while the session runs");
      },
    },
    ...over,
  });
}

describe("IsolatedRunner: requires its executor", () => {
  it("refuses construction without an executor (no fallback path guard without the worker-credential deny set)", () => {
    const { client } = recordingClient();
    const opts = { dataDir, fetcherUrl: "https://uzi-fetcher.test:8443", fetcherCaFile: caFile, batchMs: 5 };
    // @ts-expect-error executor is required
    assert.throws(() => new IsolatedRunner(client, nullLogger(), opts), /executor/);
  });
});

describe("IsolatedRunner: fail closed before anything starts", () => {
  const cases: Array<[string, Partial<ClaimResponse>, Partial<IsolatedRunnerOptions>, RegExp]> = [
    [
      "a Codex block (codex + isolated)",
      { secrets: { forge_pat: "", anthropic_oauth_token: "oauth-dummy", codex: { auth_mode: "api_key" } } as unknown as ClaimResponse["secrets"] },
      {},
      /Codex harness/,
    ],
    ["a forge credential", { secrets: { forge_pat: "glpat-x", anthropic_oauth_token: "oauth-dummy" } }, {}, /forge credential/],
    ["no fetcher URL", {}, { fetcherUrl: undefined }, /UZI_FETCHER_URL/],
    ["no fetcher CA", {}, { fetcherCaFile: undefined }, /UZI_FETCHER_CA_FILE/],
    ["an empty credential", { isolated_fetch: { credential: "", profile: "p", hosts: [] } }, {}, /malformed isolated_fetch/],
    ["no Anthropic token", { secrets: { forge_pat: "" } }, {}, /no Anthropic OAuth token/],
  ];
  for (const [name, claimOver, optsOver, want] of cases) {
    it(`refuses ${name}: reports failed, runs no session, creates no workspace`, async () => {
      const { client, states } = recordingClient();
      const ran: IsolatedContext[] = [];
      const activeRuns = new ActiveRunRegistry();
      await runner(client, { ran, activeRuns, ...optsOver }).execute(isolatedClaim(claimOver));
      assert.equal(ran.length, 0, "no session was started");
      assert.equal(states.length, 1, "exactly one report");
      assert.equal(states[0]!.status, "failed", "and it is the failure (never `running`)");
      assert.match(states[0]!.failure_reason ?? "", want);
      assert.equal(states[0]!.claim_generation, 3);
      assert.ok(!fs.existsSync(path.join(dataDir, "isolated")), "no per-run directory was made");
      assert.equal(activeRuns.size, 0, "the run is no longer listed as active");
    });
  }

  it("fails closed when the CA file cannot be read", async () => {
    const { client, states } = recordingClient();
    const ran: IsolatedContext[] = [];
    await runner(client, { ran, fetcherCaFile: path.join(dataDir, "missing.pem") }).execute(isolatedClaim());
    assert.equal(ran.length, 0);
    assert.deepEqual(states.map((s) => s.status), ["failed"]);
    assert.match(states[0]!.failure_reason ?? "", /fetcher CA bundle/);
  });
});

describe("IsolatedRunner: lifecycle", () => {
  it("reports running, runs the session in a fresh per-run workspace, completes, and cleans up", async () => {
    const { client, states } = recordingClient();
    const ran: IsolatedContext[] = [];
    const activeRuns = new ActiveRunRegistry();
    let listedDuringRun = false;
    const r = runner(client, {
      activeRuns,
      executor: {
        run: async (ctx) => {
          ran.push(ctx);
          listedDuringRun = activeRuns.has("iso-1");
        },
      },
    });
    await r.execute(isolatedClaim());
    assert.deepEqual(states.map((s) => s.status), ["running", "completed"]);
    assert.ok(states.every((s) => s.claim_generation === 3));
    assert.equal(ran.length, 1);
    const ctx = ran[0]!;
    assert.equal(ctx.workspace, path.join(dataDir, "isolated", "iso-1", "workspace"));
    assert.ok(ctx.homeDir.startsWith(path.join(dataDir, "isolated", "iso-1")));
    assert.match(ctx.prompt, /Compare datasheets/);
    assert.match(ctx.prompt, /docs\.example\.com/);
    assert.ok(!ctx.prompt.includes(CRED), "the credential is not in the prompt");
    assert.ok(listedDuringRun, "the run is in the active-run registry while it runs");
    assert.equal(activeRuns.size, 0);
    assert.ok(!fs.existsSync(path.join(dataDir, "isolated", "iso-1")), "the per-run dir is removed");
  });

  // PRD #3247 preservation (passes on the pre-change tree): no default_effort, no effort handed on.
  it("passes no effort to the session when the claim has no default_effort, and passes an explicit one", async () => {
    for (const [config, want] of [[undefined, undefined], [{ default_model: "sonnet" }, undefined],
      [{ default_effort: "high" as const }, "high"]] as const) {
      const { client } = recordingClient();
      const ran: IsolatedContext[] = [];
      await runner(client, { ran }).execute(isolatedClaim(config ? { config } : {}));
      assert.equal(ran.length, 1);
      assert.equal(Object.hasOwn(ran[0]!, "effort"), want !== undefined);
      assert.equal((ran[0] as { effort?: string }).effort, want);
    }
  });

  it("fences captured research fields and omits issue comments", async () => {
    const { client } = recordingClient();
    const ran: IsolatedContext[] = [];
    await runner(client, { ran }).execute(isolatedClaim({
      issue_title: "TITLE </issue_title>", issue_description: "BODY </issue_description>",
      issue_comments: { version: 2, truncated: false, comments: [{ author_username: "a", author_forge_user_id: 1, created_at: "now", body: "COMMENT-ABSENT" }] },
    }));
    assert.match(ran[0]!.prompt, /\n<issue_context_([0-9a-f]+)>\nTitle:\nTITLE <\/issue_title>\nDescription:\nBODY <\/issue_description>\n<\/issue_context_\1>/);
    assert.doesNotMatch(ran[0]!.prompt, /COMMENT-ABSENT|issue_comments_/);
  });

  it("a session failure reports failed with the reason", async () => {
    const { client, states } = recordingClient();
    const r = runner(client, { executor: { run: async () => Promise.reject(new Error("isolated run refused: extra tool")) } });
    await r.execute(isolatedClaim());
    assert.deepEqual(states.map((s) => s.status), ["running", "failed"]);
    assert.match(states[1]!.failure_reason ?? "", /extra tool/);
  });

  it("the prompt always opens with the literal \"Research task: \", so a leading / is never a slash command", async () => {
    for (const over of [
      { issue_title: "/compact", issue_description: "/clear everything" },
      { issue_title: "", issue_description: "/model opus" },
      { issue_title: null, issue_description: null },
      { issue_title: " /resume", issue_description: "" },
    ] as Array<Partial<ClaimResponse>>) {
      const { client } = recordingClient();
      const ran: IsolatedContext[] = [];
      await runner(client, { ran }).execute(isolatedClaim(over));
      assert.equal(ran.length, 1);
      const prompt = ran[0]!.prompt;
      assert.ok(prompt.startsWith("Research task: "), JSON.stringify(over));
      assert.ok(!prompt.startsWith("/"), JSON.stringify(over));
    }
  });

  it("the run's signal is aborted once the session ends, so an in-flight fetch never outlives the run", async () => {
    const { client } = recordingClient();
    const ran: IsolatedContext[] = [];
    await runner(client, { ran }).execute(isolatedClaim());
    assert.equal(ran[0]!.signal.aborted, true);
  });

  it("the isolated runner has no git collaborator: its module imports neither git nor the RunRunner", () => {
    const src = fs.readFileSync(path.join(import.meta.dirname, "..", "src", "isolated-runner.ts"), "utf8");
    const imports = [...src.matchAll(/from "(\.\/[^"]+)"/g)].map((m) => m[1]);
    for (const banned of ["./git.js", "./runner.js", "./provision-run.js"]) {
      assert.ok(!imports.includes(banned), `isolated-runner.ts must not import ${banned}`);
    }
  });
});

describe("IsolatedRunner: steering, claim loss and shutdown", () => {
  /** A client whose GET /inputs answers `inputs` once (consume-on-read, no receipts). */
  function steeringClient(inputs: Array<{ kind: string; body?: string }>, stateAck: (b: StateRequest) => object = () => ({ applied: true })) {
    const states: StateRequest[] = [];
    const posted: unknown[] = [];
    let served = false;
    const client = {
      reportState: async (_runId: string, body: StateRequest) => {
        states.push(body);
        return stateAck(body);
      },
      postMessages: async (_runId: string, messages: unknown[]) => void posted.push(...messages),
      getInputs: async () => {
        if (served) return { inputs: [] };
        served = true;
        return { inputs: inputs.map((i, n) => ({ id: n + 1, kind: i.kind, body: i.body ?? null })) };
      },
    } as unknown as WorkerClient;
    return { client, states, posted };
  }

  /** An executor that runs until its signal aborts, then fails the way the real one does. */
  const untilAborted = { run: (ctx: IsolatedContext) => new Promise<void>((_, reject) => {
    const fail = (): void => reject(new Error("isolated run cancelled"));
    if (ctx.signal.aborted) fail();
    else ctx.signal.addEventListener("abort", fail, { once: true });
  }) };

  it("a cancel input aborts the session and the run is reported failed", async () => {
    const { client, states } = steeringClient([{ kind: "cancel" }]);
    await runner(client, { makeSource: undefined, pollMs: 1, executor: untilAborted }).execute(isolatedClaim());
    assert.deepEqual(states.map((s) => s.status), ["running", "failed"]);
    assert.match(states[1]!.failure_reason ?? "", /cancelled/);
  });

  it("a follow_up is refused visibly (a research run takes no steering), and the run carries on", async () => {
    const { client, states, posted } = steeringClient([{ kind: "follow_up", body: "also compare prices" }]);
    const r = runner(client, {
      makeSource: undefined,
      pollMs: 1,
      executor: { run: async () => { for (let i = 0; i < 100 && !JSON.stringify(posted).includes("follow-up"); i++) await tick(5); } },
    });
    await r.execute(isolatedClaim());
    assert.deepEqual(states.map((s) => s.status), ["running", "completed"]);
    const text = JSON.stringify(posted);
    assert.match(text, /follow-up was not applied/);
    assert.ok(!text.includes("also compare prices"), "the ignored text is not echoed back as if it were acted on");
  });

  it("a stale-claim ack at the running report abandons the claim: no session, no further report, no workspace", async () => {
    const { client, states } = steeringClient([], (b) => (b.status === "running" ? { applied: false, staleClaim: true } : { applied: true }));
    const ran: IsolatedContext[] = [];
    const activeRuns = new ActiveRunRegistry();
    await runner(client, { ran, activeRuns }).execute(isolatedClaim());
    assert.equal(ran.length, 0);
    assert.deepEqual(states.map((s) => s.status), ["running"]);
    assert.equal(activeRuns.size, 0);
    assert.ok(!fs.existsSync(path.join(dataDir, "isolated", "iso-1")));
  });

  for (const outcome of ["completes", "fails"] as const) {
    it(`a lost claim reports no terminal state when the session ${outcome}`, async () => {
      const { client, states } = steeringClient([]);
      const r = runner(client, {
        makeSource: () => ({ start() {}, stop: async () => {}, claimLost: () => true }),
        executor: { run: async () => { if (outcome === "fails") throw new Error("isolated run cancelled"); } },
      });
      await r.execute(isolatedClaim());
      assert.deepEqual(states.map((s) => s.status), ["running"]);
      assert.ok(!fs.existsSync(path.join(dataDir, "isolated", "iso-1")), "the per-run dir is still removed");
    });
  }

  it("shutdown() aborts an in-flight session and reports it failed", async () => {
    const { client, states } = steeringClient([]);
    const r = runner(client, { executor: untilAborted });
    const done = r.execute(isolatedClaim());
    for (let i = 0; i < 200 && states.length === 0; i++) await tick();
    r.shutdown();
    await done;
    assert.deepEqual(states.map((s) => s.status), ["running", "failed"]);
    assert.match(states[1]!.failure_reason ?? "", /worker shut down/);
  });

  it("a claim that arrives after shutdown() starts no session", async () => {
    const { client, states } = steeringClient([]);
    const ran: IsolatedContext[] = [];
    const r = runner(client, { ran });
    r.shutdown();
    await r.execute(isolatedClaim());
    assert.equal(ran.length, 0);
    assert.equal(states.at(-1)?.status, "failed");
    assert.match(states.at(-1)?.failure_reason ?? "", /worker shut down/);
  });

  it("fails closed under the uid split (the 0700 per-run dirs would be the worker's alone)", async () => {
    const { client, states } = recordingClient();
    const ran: IsolatedContext[] = [];
    await runner(client, { ran, splitActive: true }).execute(isolatedClaim());
    assert.equal(ran.length, 0);
    assert.deepEqual(states.map((s) => s.status), ["failed"]);
    assert.match(states[0]!.failure_reason ?? "", /UZI_UID_SPLIT/);
    assert.ok(!fs.existsSync(path.join(dataDir, "isolated")));
  });
});

// --- worker routing and advertisement -----------------------------------------------

const tick = (ms = 2): Promise<void> => new Promise((r) => setTimeout(r, ms));
const okPreflight = () => ({ ok: true as const, missing: [] });
const noResumeRecoveries = { resumePendingRecoveries: async () => {} };

function fakeConfig(over: Partial<Config> = {}): Config {
  return {
    workerName: "w1",
    workerTemplate: "base",
    pollIntervalMs: 1,
    heartbeatIntervalMs: 5,
    chatPollMs: 1,
    chatSessions: 1,
    maxConcurrentRuns: 1,
    dockerWiring: {},
    ...over,
  } as unknown as Config;
}

async function routeOne(
  claim: ClaimResponse,
  wire: "fake" | "none" = "fake",
  jobRunner?: Pick<JobRunner, "execute">,
  makeClient?: (base: Record<string, unknown>) => WorkerClient,
): Promise<{ routed: string[]; states: StateRequest[] }> {
  const controller = new AbortController();
  const routed: string[] = [];
  const states: StateRequest[] = [];
  let gave = false;
  const base = {
    register: async () => ({}),
    heartbeat: async () => {},
    claimRun: async (): Promise<ClaimResponse | null> => {
      if (gave) return null;
      gave = true;
      return claim;
    },
    claimChat: async (): Promise<ChatClaimResponse | null> => null,
    reportState: async (_id: string, body: StateRequest) => {
      states.push(body);
      routed.push(`report:${body.status}`);
      return { applied: true };
    },
  };
  const client = (makeClient ? makeClient(base) : base) as unknown as WorkerClient;
  const runRunner = {
    ...noResumeRecoveries,
    execute: async () => {
      routed.push("runner");
    },
  } as unknown as RunRunner;
  const judge = { execute: async () => void routed.push("judge") } as unknown as JudgeRunner;
  const review = { execute: async () => void routed.push("review") } as unknown as ReviewRunner;
  const isolatedRunner =
    wire === "fake" ? ({ execute: async () => void routed.push("isolated") } as unknown as IsolatedRunner) : undefined;
  const worker = new Worker(
    fakeConfig(), client, runRunner, {} as unknown as ChatRunner, judge, review, recordingLogger().logger, okPreflight,
    undefined, undefined, undefined, undefined, undefined, undefined, undefined, undefined,
    isolatedRunner,
    ...(jobRunner ? [jobRunner] : []),
  );
  const done = worker.run(controller.signal);
  for (let i = 0; i < 500 && routed.length === 0; i++) await tick();
  controller.abort();
  await done;
  return { routed, states };
}

describe("Worker: isolated claim dispatch (PRD #1906 M4)", () => {
  it("routes an isolated_fetch claim to the IsolatedRunner first, even with a review target or judge kind", async () => {
    for (const over of [{}, { review_target_run_id: "t-1", kind: "task" }, { kind: "judge" }] as Array<Partial<ClaimResponse>>) {
      const { routed } = await routeOne(isolatedClaim(over));
      assert.deepEqual(routed, ["isolated"], JSON.stringify(over));
    }
  });

  it("with no IsolatedRunner wired, an isolated claim fails closed and never reaches the RunRunner", async () => {
    const { routed, states } = await routeOne(isolatedClaim(), "none");
    assert.ok(!routed.includes("runner"));
    assert.equal(states[0]?.status, "failed");
  });

  it("routes a JOB claim carrying isolated_fetch to the JobRunner (lane mode), never the IsolatedRunner or the RunRunner", async () => {
    let jobSeen = 0;
    const { routed } = await routeOne(isolatedClaim({ kind: "job" }), "fake", {
      execute: async (c) => {
        jobSeen++;
        assert.ok(c.isolated_fetch, "the grant rides the claim into the JobRunner");
      },
    });
    assert.equal(jobSeen, 1);
    assert.ok(!routed.includes("isolated") && !routed.includes("runner"), JSON.stringify(routed));
  });

  it("a job claim carrying isolated_fetch on a worker without lane config fails closed in the JobRunner (reported failed, no session)", async () => {
    let ran = false;
    // The JobRunner reports through the same client the Worker holds (routeOne's), so its
    // state reports land in routeOne's `states`.
    let workerClient: WorkerClient | undefined;
    const lateClient = new Proxy({} as WorkerClient, { get: (_t, k) => (workerClient as unknown as Record<string | symbol, unknown>)[k] });
    const jobRunner = new JobRunner(lateClient, nullLogger(), {
      jobsRoot: path.join(dataDir, "jobs"),
      batchMs: 5,
      splitActive: false,
      queryFn: (() => {
        ran = true;
        throw new Error("a session must not start");
      }) as never,
    });
    const claim = isolatedClaim({
      kind: "job",
      job: { type: "research", title: "t", prompt: "p", inputs: [] },
      budget_wall_seconds: 30,
    } as Partial<ClaimResponse>);
    const { routed, states } = await routeOne(claim, "fake", jobRunner, (base) => {
      workerClient = { ...base, postMessages: async () => ({}), getInputs: async () => ({ inputs: [], receipts: false }) } as unknown as WorkerClient;
      return workerClient;
    });
    assert.ok(!routed.includes("isolated") && !routed.includes("runner"));
    assert.equal(ran, false);
    assert.deepEqual(states.map((s) => s.status), ["failed"]);
    assert.match(states[0]!.failure_reason ?? "", /UZI_FETCHER_URL/);
    assert.ok(!fs.existsSync(path.join(dataDir, "jobs")), "no workspace was created");
  });

  it("a research claim (not a job) still goes to the IsolatedRunner even when a JobRunner is wired", async () => {
    const { routed } = await routeOne(isolatedClaim(), "fake", { execute: async () => void 0 });
    assert.deepEqual(routed, ["isolated"]);
  });

  it("a claim without isolated_fetch still goes to the RunRunner", async () => {
    const { routed } = await routeOne(isolatedClaim({ isolated_fetch: undefined }));
    assert.deepEqual(routed, ["runner"]);
  });
});

describe("Worker: isolated_fetch_v1 advertisement", () => {
  async function advertised(config: Config): Promise<string[] | undefined> {
    const controller = new AbortController();
    let captured: string[] | undefined;
    const client = {
      register: async (_n: string, _t: string, _m: number, _c?: string[], protocolCapabilities?: string[]) => {
        captured = protocolCapabilities;
        return {};
      },
      heartbeat: async () => {},
      claimRun: async (): Promise<ClaimResponse | null> => null,
      claimChat: async (): Promise<ChatClaimResponse | null> => null,
    } as unknown as WorkerClient;
    const worker = new Worker(
      config, client, { ...noResumeRecoveries, execute: async () => {} } as unknown as RunRunner, {} as unknown as ChatRunner,
      {} as unknown as JudgeRunner, {} as unknown as ReviewRunner, recordingLogger().logger, okPreflight,
    );
    const done = worker.run(controller.signal);
    for (let i = 0; i < 300 && captured === undefined; i++) await tick();
    controller.abort();
    await done;
    return captured;
  }

  let savedSplit: string | undefined;
  beforeEach(() => {
    savedSplit = process.env.UZI_UID_SPLIT;
    delete process.env.UZI_UID_SPLIT;
  });
  afterEach(() => {
    if (savedSplit === undefined) delete process.env.UZI_UID_SPLIT;
    else process.env.UZI_UID_SPLIT = savedSplit;
  });

  it("is not advertised under the UZI_UID_SPLIT uid split, whose preflight refuses every isolated claim", async () => {
    process.env.UZI_UID_SPLIT = "1";
    const caps = await advertised(fakeConfig({ fetcherUrl: "https://f:8443", fetcherCaFile: "/run/ca.pem" }));
    assert.ok(caps && !caps.includes("isolated_fetch_v1") && !caps.includes("isolated_job_v1") && !caps.includes("claude_provider_isolated_v1"), JSON.stringify(caps));
  });

  it("is advertised only when both UZI_FETCHER_URL and UZI_FETCHER_CA_FILE are configured", async () => {
    assert.equal(ISOLATED_FETCH_CAPABILITY, "isolated_fetch_v1");
    const both = await advertised(fakeConfig({ fetcherUrl: "https://f:8443", fetcherCaFile: "/run/ca.pem" }));
    assert.ok(both?.includes("isolated_fetch_v1"));
    assert.equal(ISOLATED_JOB_CAPABILITY, "isolated_job_v1");
    assert.ok(both?.includes("isolated_job_v1"), "isolated_job_v1 rides with isolated_fetch_v1");
    assert.ok(both?.includes("claude_provider_isolated_v1"), "claude_provider_isolated_v1 (PRD #4322 M3) rides with isolated_fetch_v1");
    for (const partial of [{}, { fetcherUrl: "https://f:8443" }, { fetcherCaFile: "/run/ca.pem" }]) {
      const caps = await advertised(fakeConfig(partial));
      assert.ok(caps && !caps.includes("isolated_fetch_v1") && !caps.includes("isolated_job_v1") && !caps.includes("claude_provider_isolated_v1"), JSON.stringify(partial));
    }
  });
});


import { Outbox } from "../src/outbox.js";

import * as r1fs from "node:fs/promises";
import * as r1os from "node:os";
import * as r1path from "node:path";
import { makeScratchRoot } from "./fixture-repo.js";

const r1Modes = ["empty", "other-policy", "other-unknown", "same-policy", "same-unknown"] as const;
async function r1DisabledStore(mode: typeof r1Modes[number]) {
  const root = makeScratchRoot("r1-producer-", await r1fs.realpath(r1os.tmpdir()));
  const storeRoot = r1path.join(root, "outbox");
  const options = { root: storeRoot, log: nullLogger(), runMaxBytes: mode.endsWith("unknown") ? 1 : 1e6,
    maxBytes: mode.endsWith("unknown") ? 1 : 1e6, retentionMs: 86400000 };
  await new Outbox(options).init();
  await r1fs.writeFile(r1path.join(storeRoot, ".key"), "invalid");
  const outbox = new Outbox(options);
  await outbox.init();
  assert.equal(outbox.isDisabled(), true);
  assert.deepEqual(outbox.listPendingTerminals(), [], "construct the runner with an empty disabled store");
  return { root, outbox };
}
async function r1LateEvidence(outbox: Outbox, mode: typeof r1Modes[number], current: string) {
  if (mode === "empty") return;
  const result = await outbox.journalPolicyHold(mode.startsWith("same") ? current : "cccccccc-cccc-4ccc-8ccc-cccccccccccc", {
    outcome_id: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", source_generation: 1, claim_generation: 1,
    detail: "refused", cause: "refused", continuation_mode: "same_conversation", published: false,
    tag: "cyberPolicy", phase: "implementation", correlation_id: "pr-" + "a".repeat(32) + "-1",
  });
  assert.equal(result.journaled, false);
  assert.equal(outbox.listPendingTerminals()[0]?.outcome_kind, mode.endsWith("unknown") ? "unknown" : "policy_hold");
}

for (const mode of r1Modes) it("R1 disabled isolated-runner cached empty then " + mode, async () => {
  const { root, outbox } = await r1DisabledStore(mode);
  const current = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
  const expected = mode.startsWith("same") ? 0 : 1;
  try {

  const { client, states } = recordingClient();
  client.hasFeature = () => false;
  const claim = isolatedClaim({ run_id: current, claim_generation: 8 });
  // Keep this case compatible with the old cached-constructor implementation.
  const ran: IsolatedContext[] = [];
  const actual = runner(client, { ran, outbox, outboxTerminalMaxBytes: 1 << 20, gapFillMax: 100 });
  await r1LateEvidence(outbox, mode, current);
  await actual.execute(claim);
  assert.equal(ran.length, 1, "the actual isolated executor completed");
  assert.equal(states.filter(s => s.status === "completed" || s.status === "failed").length, expected);

  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

describe("IsolatedRunner: a provider claim's gateway key is registered and evicted (PRD #4320)", () => {
  it("scrubs the key for the refused claim's lifetime, then evicts it", async () => {
    // Assembled at runtime: no provider-token-shaped literal in source.
    const key = ["gw", "key", "do-not-scan", "7373", "abcdefgh"].join("-");
    const { client, states } = recordingClient();
    const { logger, added, removed } = secretRecordingLogger();
    const iso = new IsolatedRunner(client, logger, {
      dataDir, fetcherUrl: "https://uzi-fetcher.test:8443", fetcherCaFile: caFile, batchMs: 5, makeSource: noCancel(), splitActive: false,
      executor: { run: async () => { throw new Error("a provider claim must never reach the executor"); } },
    } as IsolatedRunnerOptions);
    const provider = {
      provider_id: "p-1", revision: 1, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/a",
      auth_style: "bearer", credential: key, model_map: { haiku: { model: "corp-haiku" } },
    };
    await iso.execute(isolatedClaim({ secrets: { forge_pat: "", anthropic_oauth_token: "", provider } as never }));
    assert.ok(added.includes(key), "the provider key was registered");
    assert.ok(removed.includes(key), "and evicted");
    assert.equal(states.at(-1)?.status, "failed");
    // PRD #4322 M3: only the JobRunner's lane mode serves a provider; the research lane still refuses it, with the typed reason.
    assert.equal(states.at(-1)?.failure_reason, "provider_lane_unsupported");
  });
});

// PRD #4322 M3: the lane preflight has an explicit provider mode that only the JobRunner passes. In it a Claude
// provider binding replaces the OAuth token requirement; every other check is unchanged. Without it (the
// IsolatedRunner's research lane) every provider claim is still refused.
describe("preflightReason: provider mode (PRD #4322 M3)", () => {
  // Assembled at runtime: no provider-token-shaped literal in source.
  const key = ["gw", "key", "do-not-scan", "7374", "abcdefgh"].join("-");
  const claudeBinding = {
    provider_id: "p-1", revision: 1, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/a",
    auth_style: "bearer", credential: key, model_map: { haiku: { model: "corp-haiku" } },
  };
  const codexBinding = { ...claudeBinding, engine: "codex", protocol: "openai_responses", model_map: { default: { model: "m" } } };
  const lane = { fetcherUrl: "https://uzi-fetcher.test:8443", fetcherCaFile: "/ca.pem", splitActive: false };
  const providerClaim = (provider: unknown, over: Partial<ClaimResponse> = {}): ClaimResponse =>
    isolatedClaim({ secrets: { forge_pat: "", anthropic_oauth_token: "", provider } as never, ...over });

  it("the default mode refuses a Claude provider claim, as the research lane always has", () => {
    assert.equal(preflightReason(providerClaim(claudeBinding), lane), "provider_lane_unsupported");
    assert.equal(preflightReason(providerClaim(claudeBinding), { ...lane, providerMode: false }), "provider_lane_unsupported");
  });

  it("provider mode accepts a Claude binding with no OAuth token", () => {
    assert.equal(preflightReason(providerClaim(claudeBinding), { ...lane, providerMode: true }), undefined);
  });

  it("provider mode refuses a non-Claude binding with the typed reason", () => {
    assert.equal(preflightReason(providerClaim(codexBinding), { ...lane, providerMode: true }), "provider_lane_unsupported");
  });

  it("provider mode keeps the grant, Codex, forge-credential, uid-split and fetcher-config checks", () => {
    const mode = { ...lane, providerMode: true };
    assert.match(preflightReason(providerClaim(claudeBinding, { isolated_fetch: { credential: "", profile: "p", hosts: [] } }), mode) ?? "", /malformed isolated_fetch/);
    assert.match(preflightReason(isolatedClaim({ secrets: { forge_pat: "", anthropic_oauth_token: "", provider: claudeBinding, codex: { auth_mode: "api_key" } } as never }), mode) ?? "", /Codex harness/);
    assert.match(preflightReason(isolatedClaim({ secrets: { forge_pat: "fixture-forge-pat-000000", anthropic_oauth_token: "", provider: claudeBinding } as never }), mode) ?? "", /forge credential/);
    assert.match(preflightReason(providerClaim(claudeBinding), { ...mode, splitActive: true }) ?? "", /UZI_UID_SPLIT/);
    assert.match(preflightReason(providerClaim(claudeBinding), { ...mode, fetcherUrl: undefined }) ?? "", /UZI_FETCHER_URL/);
    assert.match(preflightReason(providerClaim(claudeBinding), { ...mode, fetcherCaFile: undefined }) ?? "", /UZI_FETCHER_CA_FILE/);
  });

  it("provider mode still requires the OAuth token when the claim carries no provider binding", () => {
    const mode = { ...lane, providerMode: true };
    assert.match(preflightReason(isolatedClaim({ secrets: { forge_pat: "" } as never }), mode) ?? "", /no Anthropic OAuth token/);
    assert.equal(preflightReason(isolatedClaim(), mode), undefined);
  });
});

// ── issue #5162: a refused unjournaled terminal report is not a completed research run ──────────────────────
// With the store failed closed the run's `completed` goes out unjournaled. A received refusal is logged once, leaves
// no `isolated run completed` line and triggers no `failed` fallback; the feed only announces that the result is
// being reported (it never says the run completed); a stale claim or source and a dropped connection keep their old
// paths; a later report of the same run and generation sends nothing while a refused one is held; a pending policy
// outcome defers with no wire.
const REFUSAL_WARN = "outbox: unjournaled terminal report unresolved; holding the outcome and sending no competing one";
const OUTSTANDING_INFO = "outbox: unjournaled terminal outstanding; deferring competing outcome";
const WINNER_UNAVAILABLE_INFO = "outbox: selected terminal winner unavailable; deferring outcome";
const REFUSAL_SENTINEL = "leak-marker-" + "7f3a9c" + "-body-text";
const FEED_REPORTING = "research finished; reporting the result";
type RefusalLine = Record<string, unknown>;
type TerminalAnswer = (runId: string) => StateAck | Error;

function refusalLines(lines: unknown[], msg: string): RefusalLine[] {
  return (lines as RefusalLine[]).filter((l) => l.msg === msg);
}

function refusalIsolated(answer: TerminalAnswer, outbox: Outbox) {
  const states: StateRequest[] = [];
  const feed: string[] = [];
  const client = {
    reportState: async (runId: string, body: StateRequest): Promise<StateAck> => {
      states.push(body);
      if (body.status !== "completed" && body.status !== "failed") return { applied: true, status: "running" };
      const reply = answer(runId);
      if (reply instanceof Error) throw reply;
      return reply;
    },
    postMessages: async (_runId: string, messages: Array<{ payload?: { text?: unknown } }>) => {
      for (const m of messages) if (typeof m.payload?.text === "string") feed.push(m.payload.text);
      return {};
    },
    hasFeature: () => false,
  } as unknown as WorkerClient;
  const { logger, lines } = recordingLogger();
  const ran: IsolatedContext[] = [];
  // `runner` pins a null logger, so build with the recording one over the same options.
  const recorded = new IsolatedRunner(client, logger, {
    dataDir, fetcherUrl: "https://uzi-fetcher.test:8443", fetcherCaFile: caFile, batchMs: 5, makeSource: noCancel(),
    splitActive: false, executor: { run: async (ctx) => { ran.push(ctx); } },
    outbox, outboxTerminalMaxBytes: 1 << 20, gapFillMax: 100,
  });
  const terminals = () => states.filter((s) => s.status === "completed" || s.status === "failed");
  return { runner: recorded, states, feed, lines, terminals, ran };
}

const refusedAcks: Array<[string, TerminalAnswer, string]> = [
  ["409 messages_pending", (id) => ({ applied: false, status: "running", runId: id, reason: "messages_pending" }), "messages_pending"],
  ["409 gap_unrecoverable", (id) => ({ applied: false, status: "running", runId: id, reason: "gap_unrecoverable" }), "gap_unrecoverable"],
  ["a thrown 422 whose body carries server text", (id) => new RequestError("POST", `/api/worker/runs/${id}/state`, 422, "refused " + REFUSAL_SENTINEL), "not_applied"],
];

for (const [name, answer, refusal] of refusedAcks) {
  it("issue #5162 isolated: a refused unjournaled completion (" + name + ") is logged once and is not a completed run", async () => {
    const { root, outbox } = await r1DisabledStore("empty");
    try {
      const { runner: r, lines, terminals, feed } = refusalIsolated(answer, outbox);
      await r.execute(isolatedClaim({ claim_generation: 8 }));
      assert.deepEqual(terminals().map((s) => s.status), ["completed"], "one terminal send and no `failed` fallback");
      const warned = refusalLines(lines, REFUSAL_WARN);
      assert.equal(warned.length, 1);
      assert.deepEqual(
        [warned[0]!.level, warned[0]!.run_id, warned[0]!.claim_generation, warned[0]!.status, warned[0]!.refusal],
        ["warn", "iso-1", 8, "completed", refusal],
      );
      assert.equal(refusalLines(lines, "isolated run completed").length, 0, "no success line for an undelivered completion");
      assert.equal(refusalLines(lines, "isolated run failed").length, 0, "the refusal is not the failure catch");
      assert.deepEqual(feed.filter((t) => /research/.test(t)), [FEED_REPORTING], "the feed only announces the report");
      assert.equal(feed.some((t) => t === "research run completed"), false, "the retired literal is gone");
      assert.equal(JSON.stringify([lines, feed]).includes(REFUSAL_SENTINEL), false, "no log record or feed line carries response text");
      assert.equal(outbox.hasUnjournaledSelection("iso-1", 8), true, "the refused outcome keeps the selection");
    } finally { await r1fs.rm(root, { recursive: true, force: true }); }
  });
}

for (const [name, make, confirmed] of [
  ["a stale claim", (id: string): StateAck => ({ applied: false, status: "running", runId: id, staleClaim: true }), false],
  ["a stale revision source", (id: string): StateAck => ({ applied: false, status: "running", runId: id, staleRevisionSource: true }), false],
  ["an already-terminal run", (id: string): StateAck => ({ applied: false, status: "completed", runId: id }), false],
  ["an applied report", (id: string): StateAck => ({ applied: true, status: "completed", runId: id }), true],
  ["a 200 naming the run in another terminal status", (id: string): StateAck => ({ applied: true, status: "failed", runId: id }), false],
] as Array<[string, (id: string) => StateAck, boolean]>) {
  it("issue #5162 isolated control: " + name + " is resolved, releases the selection and is logged as completed only when applied", async () => {
    const { root, outbox } = await r1DisabledStore("empty");
    try {
      const { runner: r, lines, terminals } = refusalIsolated(make, outbox);
      await r.execute(isolatedClaim({ claim_generation: 8 }));
      assert.deepEqual(terminals().map((s) => s.status), ["completed"]);
      assert.equal(refusalLines(lines, REFUSAL_WARN).length, 0);
      assert.equal(refusalLines(lines, "isolated run completed").length, confirmed ? 1 : 0, "the success line is for an applied completion only");
      const unconfirmed = refusalLines(lines, "isolated run completion report resolved without confirmation");
      assert.equal(unconfirmed.length, confirmed ? 0 : 1, "an unconfirmed completion logs the one unconfirmed line");
      if (!confirmed) assert.equal(unconfirmed[0]!.disposition, name.includes("stale claim") ? "stale_claim" : name.includes("stale revision") ? "stale_source" : "already_terminal");
      assert.equal(outbox.hasUnjournaledSelection("iso-1", 8), false);
    } finally { await r1fs.rm(root, { recursive: true, force: true }); }
  });
}

it("issue #5162 isolated: the feed announces the report, never a completion the api has not confirmed", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const { runner: r, feed } = refusalIsolated((id) => ({ applied: true, status: "completed", runId: id }), outbox);
    await r.execute(isolatedClaim({ claim_generation: 8 }));
    assert.ok(feed.includes(FEED_REPORTING), "the feed line says the result is being reported");
    assert.equal(feed.includes("research run completed"), false, "the retired completion literal is not emitted");
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

it("issue #5162 isolated control: a dropped connection still reaches the failed fallback", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const { runner: r, lines, terminals } = refusalIsolated(() => new Error("api unreachable"), outbox);
    await r.execute(isolatedClaim({ claim_generation: 8 }));
    assert.deepEqual(terminals().map((s) => s.status), ["completed", "failed"], "the fallback `failed` is attempted");
    assert.equal(refusalLines(lines, REFUSAL_WARN).length, 0);
    assert.equal(refusalLines(lines, "isolated run failed").length, 1);
    assert.equal(refusalLines(lines, "isolated run completed").length, 0);
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

it("issue #5162 isolated: a later report of the same run and generation is outstanding while a refused one is held", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const { runner: r, lines, terminals } = refusalIsolated(
      (id) => ({ applied: false, status: "running", runId: id, reason: "messages_pending" }), outbox);
    await r.execute(isolatedClaim({ claim_generation: 8 }));
    await r.execute(isolatedClaim({ claim_generation: 8 }));
    assert.equal(terminals().length, 1, "the second report neither installs nor sends");
    assert.equal(refusalLines(lines, OUTSTANDING_INFO).length, 1);
    assert.equal(refusalLines(lines, REFUSAL_WARN).length, 1, "the deferral warns nothing further");
    assert.equal(refusalLines(lines, "isolated run completed").length, 0);
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});

it("issue #5162 isolated: a pending policy outcome defers the completion with no wire, no success line and no failed", async () => {
  const { root, outbox } = await r1DisabledStore("empty");
  try {
    const current = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
    await r1LateEvidence(outbox, "same-policy", current);
    const { runner: r, lines, terminals } = refusalIsolated((id) => ({ applied: true, status: "completed", runId: id }), outbox);
    await r.execute(isolatedClaim({ run_id: current, claim_generation: 8 }));
    assert.equal(terminals().length, 0, "nothing is sent");
    assert.equal(refusalLines(lines, WINNER_UNAVAILABLE_INFO).length, 1);
    assert.equal(refusalLines(lines, REFUSAL_WARN).length, 0);
    assert.equal(refusalLines(lines, "isolated run completed").length, 0);
    assert.equal(refusalLines(lines, "isolated run failed").length, 0);
  } finally { await r1fs.rm(root, { recursive: true, force: true }); }
});
