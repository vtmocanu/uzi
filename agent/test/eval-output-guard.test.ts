import assert from "node:assert/strict";
import { createServer } from "node:http";
import { test } from "node:test";
import { WorkerClient } from "../src/client.js";
import { runEvalGrade } from "../src/eval-grade.js";
import type { EvalGradeClaim } from "../src/eval-grade-contract.js";
import { validateEvalOutputGuard, withEvalOutputGuard } from "../src/eval-output-guard.js";
import { createLogger } from "../src/log.js";
import { LeadConfigReporter } from "../src/lead-config-report.js";
import type { LeadConfigReportBody, OutgoingMessage } from "../src/protocol.js";
import { nullLogger } from "./helpers.js";

const id = "b7659d3e-4f0b-4bd7-b0f3-d881ccf82d3b";
const generation = 7;
const signal = new AbortController().signal;
const key = ["u0026eva", "l-fixtur", "e-suffix"].join("");
const fixtureSecret = "&eval-fixture-suffix";
const provider = (credential = key) => ({
  provider_id: "fixture-provider", revision: 1, engine: "codex" as const, protocol: "openai_responses" as const,
  base_url: "https://gateway.invalid", auth_style: "bearer" as const, credential, model_map: { default: { model: "fixture-model" } },
});
const claim = (credential = key): EvalGradeClaim => ({
  kind: "eval_grade", run_id: id, claim_generation: generation, organization_output_guard_required: true,
  repo: { clone_url: "https://forge.invalid/repo" }, secrets: { forge_pat: "", provider: provider(credential) },
  eval_grade: { mode: "pairwise", harness: "codex", wall_deadline_at: new Date(Date.now() + 10_000).toISOString() },
} as EvalGradeClaim);
const capabilities = ["codex_harness_v1", "codex_runtime_v2", "codex_provider_v1",
  "codex_provider_checker_v1", "eval_grade_v1", "eval_grade_provider_v1", "credential_switch_v1"];

test("claim marker is decoded after provider authority and requires the advertised eval guard", async () => {
  let response = claim();
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async url => new Response(JSON.stringify(String(url).endsWith("/register") ? { worker_id: "worker" } : response)),
  });
  const register = (guarded: boolean) => client.register("worker", "base", 1, undefined,
    guarded ? [...capabilities, "codex_provider_operator_eval_v1"] : capabilities);
  await register(false);
  await assert.rejects(client.claimRun(), /eval_output_guard_claim/);
  await register(true);
  assert.equal((await client.claimRun())?.organization_output_guard_required, true);
  response = claim("d38-refuses:shape");
  await assert.rejects(client.claimRun(), /eval_output_guard_key_shape/);
  response.organization_output_guard_required = false;
  await assert.rejects(client.claimRun(), /eval_output_guard_claim/);
  delete response.organization_output_guard_required;
  assert.equal((await client.claimRun())?.secrets.provider?.credential, "d38-refuses:shape");
  response.organization_output_guard_required = "true" as never;
  await assert.rejects(client.claimRun(), /eval_output_guard_claim/);
  response = { ...claim(), secrets: { forge_pat: "" } };
  await assert.rejects(client.claimRun(), /eval_output_guard_claim/);
  response = { ...claim(), kind: "task" };
  await assert.rejects(client.claimRun(), /eval_output_guard_claim/);
  assert.throws(() => validateEvalOutputGuard({ ...claim(), eval_grade: { ...claim().eval_grade!, harness: "claude" } }), /eval_output_guard_claim/);
});

test("marked JSON sinks screen the serialized message, plan state, usage and lead configuration", async () => {
  const calls: string[] = [];
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async (_url, init) => { calls.push(String(init?.body)); return new Response(null, { status: 204 }); },
  });
  const message: OutgoingMessage = { kind: "status", agent: "lead", seq: 1, payload: { [fixtureSecret]: 1 } };
  const report: LeadConfigReportBody = {
    claim_generation: generation, phase: "plan", phase_entry: 1, seq: 1, truncated: false,
    requested_model: fixtureSecret, requested_model_source: "run_override", requested_effort: null,
    requested_effort_mode: "runtime_default", requested_effort_source: "builtin",
    observed_model: null, observed_model_evidence: null, observed_effort: null, observed_effort_evidence: null,
  };
  const marked = claim();
  await withEvalOutputGuard(marked, key, () =>
    assert.rejects(client.postMessages(id, [message], generation), /eval_output_guard_refused/));
  await withEvalOutputGuard(marked, key, () =>
    assert.rejects(client.postUsage(id, { messages: [], legs: [{ leg_id: fixtureSecret }] }, generation), /eval_output_guard_refused/));
  await withEvalOutputGuard(marked, key, () =>
    assert.rejects(client.reportState(id, { status: "running", claim_generation: generation, plan_md: fixtureSecret }), /eval_output_guard_refused/));
  await withEvalOutputGuard(marked, key, async () => {
    const reply = await client.recordLeadConfig(id, report);
    assert.equal(reply.kind, "transport");
    if (reply.kind === "transport") assert.match(String(reply.error), /eval_output_guard_refused/);
  });
  assert.equal(calls.length, 0);

  // The unmarked counterpart uses the ordinary bytes and behavior.
  await client.postMessages(id, [message], generation);
  await client.postUsage(id, { messages: [], legs: [{ leg_id: fixtureSecret }] }, generation);
  await client.reportState(id, { status: "running", claim_generation: generation, plan_md: fixtureSecret });
  assert.equal((await client.recordLeadConfig(id, report)).kind, "ok");
  assert.equal(calls.length, 4);
  for (const body of calls) assert.ok(body.includes(fixtureSecret));
});

test("generation compatibility rechecks each actual encoded variant under the original guard", async () => {
  const calls: Array<{ path: string; body: Record<string, unknown> }> = [];
  const payload = {
    toJSON() {
      const firstMessageAttempt = !calls.some(call => call.path.endsWith("/messages"));
      return { evidence: firstMessageAttempt ? "safe" : fixtureSecret };
    },
  };
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => {
      const path = String(url);
      if (path.endsWith("/register")) return Response.json({ worker_id: "worker" });
      const body = JSON.parse(String(init?.body));
      calls.push({ path, body });
      return body.claim_generation ? Response.json({ error: "invalid request body" }, { status: 400 })
        : new Response(null, { status: 204 });
    },
  });
  await client.register("worker", "base", 1, undefined, capabilities);
  await withEvalOutputGuard(claim(), key, () =>
    assert.rejects(client.postMessages(id, [{ kind: "status", agent: "grader", seq: 1, payload }], generation), /eval_output_guard_refused/));
  assert.equal(calls.length, 1);
  assert.equal(calls[0]?.body.claim_generation, generation);
  await withEvalOutputGuard(claim(), key, () => client.reportState(id, {
    status: "running", claim_generation: generation, plan_md: "safe plan",
  }));
  assert.deepEqual(calls.slice(1).map(call => call.body), [
    { status: "running", claim_generation: generation, plan_md: "safe plan" },
    { status: "running", plan_md: "safe plan" },
  ]);
});

test("marked telemetry stamps generation before feature negotiation", async () => {
  const sent: Array<{ endpoint: string; generation?: number }> = [];
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => {
      const body = JSON.parse(String(init?.body)) as { claim_generation?: number };
      sent.push({ endpoint: String(url).split("/").at(-1)!, generation: body.claim_generation });
      return new Response(null, { status: 204 });
    },
  });
  const post = async () => {
    await client.postMessages(id, [{ kind: "status", agent: "worker", seq: 1, payload: {} }], generation);
    await client.postUsage(id, { messages: [], legs: [{ leg_id: "fixture" }] }, generation);
  };
  await post();
  await withEvalOutputGuard(claim(), key, post);
  assert.deepEqual(sent, [
    { endpoint: "messages", generation: undefined }, { endpoint: "usage", generation: undefined },
    { endpoint: "messages", generation }, { endpoint: "usage", generation },
  ]);
});

test("marked grade fails closed if its guarded logger cannot be installed", async () => {
  const marked = claim();
  marked.eval_grade!.mode = "single";
  const unexpected = () => assert.fail("grade proceeded after the logger setup failed");
  await assert.rejects(runEvalGrade(marked, {
    client: { fetchEvalGradeInput: unexpected, postEvalGradeResult: unexpected },
    git: {} as never, log: { ...nullLogger(), guarded() { throw new Error(key); } },
    homeRoot: "", deadline: Date.now() + 10_000, signal,
    claude: { runGrade: unexpected }, codex: { runGrade: unexpected }, postUsage: unexpected,
  }), { message: "eval_output_guard_setup" });
});

test("marked telemetry requires HTTP 204 and rejects redirects on both generation attempts", async t => {
  const attempts: Array<{ generation?: number; path: string; method?: string }> = [];
  let redirected = 0;
  let fallback = false;
  let status = 204;
  const server = createServer(async (req, res) => {
    const body: Buffer[] = [];
    let bytes = 0;
    for await (const chunk of req) {
      const buffer = Buffer.from(chunk);
      bytes += buffer.length;
      if (bytes > 16 * 1024) {
        res.writeHead(413, { Connection: "close" }).end();
        return;
      }
      body.push(buffer);
    }
    if (req.url === "/api/worker/register") {
      res.writeHead(200, { "Content-Type": "application/json" }).end('{"worker_id":"worker"}');
      return;
    }
    if (req.url === "/wrong-endpoint") {
      redirected++;
      res.writeHead(204).end();
      return;
    }
    const { claim_generation } = JSON.parse(Buffer.concat(body).toString());
    attempts.push({ generation: claim_generation, path: req.url ?? "", method: req.method });
    if (fallback && claim_generation !== undefined) {
      res.writeHead(400, { "Content-Type": "application/json" }).end('{"error":"invalid request body"}');
      return;
    }
    if (status === 307) {
      res.writeHead(status, { Location: "/wrong-endpoint" }).end();
      return;
    }
    res.writeHead(status, { "Content-Type": "application/json" }).end(status === 200 ? "{}" : undefined);
  });
  await new Promise<void>(resolve => server.listen(0, "127.0.0.1", resolve));
  t.after(() => new Promise<void>((resolve, reject) => server.close(error => error ? reject(error) : resolve())));
  const address = server.address();
  assert.ok(address && typeof address !== "string");
  const client = new WorkerClient(`http://127.0.0.1:${address.port}`, "join-fixture", "test", nullLogger());
  await client.register("worker", "base", 1, undefined, capabilities);
  const posts = {
    messages: () => client.postMessages(id, [{ kind: "status", agent: "lead", seq: 1, payload: {} }], generation),
    usage: () => client.postUsage(id, { messages: [], legs: [{ leg_id: "leg-fixture" }] }, generation),
  };
  for (const [route, post] of Object.entries(posts)) {
    for (const useFallback of [false, true]) {
      for (const replyStatus of [204, 200, 307]) {
        await t.test(`${route} HTTP ${replyStatus} (generation fallback: ${useFallback})`, async () => {
          fallback = useFallback;
          status = replyStatus;
          attempts.length = 0;
          redirected = 0;
          await withEvalOutputGuard(claim(), key, async () => {
            if (status === 204) await post();
            else if (status === 200) await assert.rejects(post(), { message: "eval_output_guard_refused" });
            else await assert.rejects(post(), TypeError);
          });
          assert.deepEqual(attempts, (fallback ? [generation, undefined] : [generation]).map(stamp => ({
            generation: stamp, path: `/api/worker/runs/${id}/${route}`, method: "POST",
          })));
          assert.equal(redirected, 0);
        });
      }
    }
    fallback = false;
    status = 200;
    await post();
    status = 307;
    redirected = 0;
    await post();
    assert.equal(redirected, 1, "unmarked telemetry still follows redirects");
  }
});

test("raw grade request checks decoded and Go-canonicalized strings and sends the original safe bytes", async () => {
  const calls: Request[] = [];
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => { calls.push(new Request(url, init)); return new Response(null, { status: 204 }); },
  });
  for (const [credential, result] of [
    [key, '{"evidence":"\\u00750026eval-fixture-suffix"}'],
    ["u003ceval-fixture-suffix", '{"evidence":"\\u003Ceval-fixture-suffix"}'],
    [key, '{"duplicate":1,"d\\u0075plicate":2}'],
  ] as const) {
    await withEvalOutputGuard(claim(credential), credential, () =>
      assert.rejects(client.postEvalGradeResult(id, generation, result, signal), /eval_output_guard_refused/));
  }
  assert.equal(calls.length, 0);
  const bytes = ' { "rubric_version":1, "preference":"X" } ';
  await withEvalOutputGuard(claim(), key, () => client.postEvalGradeResult(id, generation, bytes, signal));
  assert.equal(calls[0]?.headers.get("X-Eval-Claim-Generation"), String(generation));
  assert.equal(await calls[0]?.text(), bytes);
});

test("direct grade rejects a disallowed key before input or even an early result", async () => {
  const sent: Request[] = [];
  const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
    fetch: async (url, init) => { sent.push(new Request(url, init)); return new Response(null, { status: 204 }); },
  });
  const run = (marked: EvalGradeClaim) => runEvalGrade(marked, {
    client, git: {} as never, log: nullLogger(), homeRoot: "", deadline: Date.now() + 10_000, signal,
    claude: { runGrade: async () => assert.fail("unexpected model") },
    codex: { runGrade: async () => assert.fail("unexpected model") },
    postUsage: async () => assert.fail("unexpected usage"),
  });
  await assert.rejects(run(claim("d38-refuses:shape")), /eval_output_guard_key_shape/);
  await assert.rejects(run(claim("reviewer_unavailable")), /eval_output_guard_refused/);
  assert.equal(sent.length, 0);
  await run(claim());
  assert.deepEqual(await sent[0]?.json(), { rubric_version: 1, preference: "unknown", reason: "reviewer_unavailable" });
});

test("marked eval scope screens helper log records and fixes outer execution diagnostics", async t => {
  const logger = createLogger();
  const lines: string[] = [];
  const write = t.mock.method(process.stderr, "write", (line: string | Uint8Array) => { lines.push(String(line)); return true; });
  try {
    withEvalOutputGuard(claim(), key, () => logger.child({ hint: fixtureSecret }).warn("helper diagnostic"));
  } finally { write.mock.restore(); }
  assert.equal(lines.length, 1);
  assert.match(lines[0]!, /log record withheld: provider key form/);
  assert.equal(lines[0]!.includes(fixtureSecret), false);
  const marked = claim();
  marked.eval_grade!.mode = "single";
  await assert.rejects(runEvalGrade(marked, {
    client: {
      fetchEvalGradeInput: async () => { throw new Error(fixtureSecret); },
      postEvalGradeResult: async () => assert.fail("unexpected result"),
    },
    git: {} as never, log: nullLogger(), homeRoot: "", deadline: Date.now() + 10_000, signal,
    claude: { runGrade: async () => assert.fail("unexpected model") },
    codex: { runGrade: async () => assert.fail("unexpected model") },
    postUsage: async () => assert.fail("unexpected usage"),
  }), { message: "eval_grade_stopped" });
});

for (const [budget, observations, expected] of [["phase entry", 0, 9], ["observation and sequence", 4, 32]] as const) {
  test(`strict lead config drains admitted reports after the ${budget} budget`, async () => {
    const request = { model: "gpt-6-sol", modelSource: "builtin", effortMode: "runtime_default", effortSource: "builtin" } as const;
    const rows: LeadConfigReportBody[] = [];
    const reporter = new LeadConfigReporter({
      client: { async recordLeadConfig(_id, row) { rows.push(row); return { kind: "ok" }; } },
      runId: id, claimGeneration: generation, active: true, logger: nullLogger(), strictDrain: true,
    });
    for (let phaseEntry = 0; phaseEntry < 9; phaseEntry++) {
      await reporter.enterPhase("plan", request);
      const entry = await reporter.enterPhase("implement", request);
      for (let observation = 0; observation < observations; observation++) {
        reporter.observe(entry, {
          model: `test-model-${observation}`, modelEvidence: "codex_thread_response", effort: null, effortEvidence: null,
        });
      }
      await new Promise<void>(resolve => setImmediate(resolve));
    }
    await reporter.awaitPending(signal);
    assert.equal(rows.length, expected);
    assert.equal(rows.at(-1)?.truncated, true);
    assert.equal(rows.at(-1)?.seq, 32);
    assert.equal(rows.at(-1)?.phase_entry, 8);
    assert.equal(rows.at(-1)?.observed_model, observations ? "test-model-2" : null);
    assert.equal(rows.at(-1)?.observed_model_evidence, observations ? "codex_thread_response" : null);
    assert.ok(rows.every(row => row.observed_model !== "test-model-3"));
  });
}

test("strict lead config refuses an HTTP rejection, an expired drain or an overflowing queue", async () => {
  const request = { modelSource: "builtin", effortMode: "runtime_default", effortSource: "builtin" } as const;
  function makeReporter(recordLeadConfig: WorkerClient["recordLeadConfig"], strictDrain = true) {
    return new LeadConfigReporter({ client: { recordLeadConfig }, runId: id, claimGeneration: generation,
      active: true, logger: nullLogger(), strictDrain, timers: { setTimeout(fn) { queueMicrotask(fn); }, clearTimeout() {} } });
  }
  const rejected = makeReporter(async () => ({ kind: "http", status: 409 }));
  await rejected.enterPhase("implement", request);
  await assert.rejects(rejected.awaitPending(signal), /eval_output_guard_lead_config/);
  const legacy = makeReporter(async () => ({ kind: "http", status: 409 }), false);
  await legacy.enterPhase("plan", request);
  await legacy.awaitPending(signal);

  for (const overflow of [false, true]) {
    const drain = new AbortController();
    let transport: AbortSignal | undefined;
    let sent = 0;
    const reporter = makeReporter(async (_id, _row, _timeout, abort) => {
      sent++;
      transport = abort;
      await new Promise<void>(resolve => abort!.addEventListener("abort", () => resolve(), { once: true }));
      return { kind: "transport", error: new Error("cancelled") };
    });
    await reporter.enterPhase("implement", request);
    if (overflow) {
      for (let index = 0; index < 5; index++) {
        await reporter.enterPhase("plan", request);
        await reporter.enterPhase("implement", request);
      }
    }
    const waiting = reporter.awaitPending(drain.signal);
    if (!overflow) drain.abort();
    await assert.rejects(waiting, /eval_output_guard_lead_config/);
    assert.equal(sent, 1);
    assert.equal(transport?.aborted, true);
  }
});
