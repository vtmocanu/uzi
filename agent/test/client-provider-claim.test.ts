import assert from "node:assert/strict";
import { afterEach, beforeEach, describe, it, mock } from "node:test";
import { WorkerClient } from "../src/client.js";
import { CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY, CLAUDE_PROVIDER_ISOLATED_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY, CODEX_PROVIDER_CHECKER_CAPABILITY, CODEX_PROVIDER_JUDGE_CAPABILITY, PROVIDER_MODEL_EFFORT_CAPABILITY } from "../src/provider-binding.js";
import { makeClaim, recordingLogger } from "./helpers.js";

// PRD #4320 module 5: the claim decoder is fail-closed on a provider binding, on the run lane
// (issue/judge/job) and the chat lane. A binding next to an OAuth token, or any malformed field,
// makes the claim throw (the claim loop's malformed-claim path); a vendor claim is untouched.
// The gateway key is assembled at runtime (no provider-token-shaped literal in source).
const KEY = ["gw", "key", "do-not-scan", "8888", "abcdefgh"].join("-");

let body: Record<string, unknown>;
let client: WorkerClient;

beforeEach(() => {
  mock.method(globalThis, "fetch", async (input: string | URL | Request) => {
    const pathname = new URL(String(input)).pathname;
    if (pathname.endsWith("/register")) return Response.json({ worker_id: "provider-worker" });
    if (pathname.endsWith("/runs/claim")) return Response.json(body);
    throw new Error("unexpected request: " + pathname);
  });
  client = new WorkerClient("http://provider.test", "test-worker-token", "test", recordingLogger().logger, { sleep: async () => {} });
});
afterEach(() => mock.restoreAll());

const provider = (over: Record<string, unknown> = {}): Record<string, unknown> => ({
  provider_id: "p-1", revision: 4, engine: "claude", protocol: "anthropic_messages", base_url: "https://gw.example.test/anthropic",
  auth_style: "bearer", credential: KEY, model_map: { sonnet: { model: "corp-sonnet" }, haiku: { model: "corp-haiku" } }, ...over,
});

type Secrets = { provider?: { credential: string; base_url: string } };
const LANES: ReadonlyArray<readonly [string, string, () => Promise<{ secrets?: unknown } | null>]> = [
  ["issue claim", "issue", () => client.claimRun()],
  ["job claim", "job", () => client.claimRun()],
  ["chat claim", "chat", () => client.claimChat()],
];

function setBody(kind: string, secrets: Record<string, unknown>): void {
  body = { ...makeClaim(), claim_generation: 3, kind, secrets } as unknown as Record<string, unknown>;
}

it("refuses holdouts before credential decoding on every ordinary claim route", async () => {
  const runId = "10000000-0000-4000-8000-000000000001";
  for (const secrets of [{}, { provider: { credential: KEY } }]) {
    setBody("eval_holdout", secrets);
    body.run_id = runId;
    for (const claim of [() => client.claimRun(), () => client.claimChat(), () => client.claimCrossCheck()]) {
      await assert.rejects(claim(), { message: "eval_holdout requires a dedicated claim lane" });
    }
    assert.equal(client.canStartPublicationCompletion(runId, 3), false);
  }
});

for (const [label, kind, claim] of LANES) {
  // A job claim also needs claude_provider_job_v1 (PRD #4322 M1b); the other lanes need only claude_provider_v1.
  const claudeCaps = kind === "job" ? [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY] : [CLAUDE_PROVIDER_CAPABILITY];
  describe(label, () => {
    it("decodes a well-formed provider binding with an empty oauth token", async () => {
      await client.register("provider-worker", undefined, undefined, undefined, claudeCaps);
      setBody(kind, { forge_pat: "p", anthropic_oauth_token: "", provider: provider() });
      const decoded = await claim();
      assert.equal((decoded!.secrets as Secrets).provider?.credential, KEY);
    });

    it("refuses a provider claim when the worker did not advertise claude_provider_v1", async () => {
      await client.register("provider-worker", undefined, undefined, undefined, ["cross_check_v1"]);
      setBody(kind, { forge_pat: "p", anthropic_oauth_token: "", provider: provider() });
      await assert.rejects(claim(), (e: Error) => /malformed provider binding on claim: capability not advertised/.test(e.message) && !e.message.includes(KEY));
      // A vendor claim is unaffected by the missing capability.
      setBody(kind, { forge_pat: "p", anthropic_oauth_token: "vendor-token-do-not-scan" });
      assert.ok(await claim());
    });

    it("leaves a vendor claim (no provider key) untouched", async () => {
      await client.register("provider-worker", undefined, undefined, undefined, claudeCaps);
      setBody(kind, { forge_pat: "p", anthropic_oauth_token: "vendor-token-do-not-scan" });
      const decoded = await claim();
      assert.ok(!("provider" in (decoded!.secrets as object)));
    });

    it("refuses BOTH bindings: a provider next to a non-empty OAuth token", async () => {
      await client.register("provider-worker", undefined, undefined, undefined, claudeCaps);
      setBody(kind, { forge_pat: "p", anthropic_oauth_token: "vendor-token-do-not-scan", provider: provider() });
      await assert.rejects(claim(), (e: Error) => /malformed provider binding/.test(e.message) && !e.message.includes(KEY));
    });

    for (const [name, over] of [
      ["a plain-http base URL", { base_url: "http://gw.example.test/a" }],
      ["userinfo in the base URL", { base_url: "https://u:p@gw.example.test/a" }],
      ["an unknown engine", { engine: "other" }],
      ["a model map without haiku", { model_map: { sonnet: { model: "s" } } }],
      ["a short credential", { credential: "short" }],
      ["an out-of-range context window", { model_map: { haiku: { model: "h", context_window: 100 } } }],
    ] as const) {
      it(`refuses ${name}`, async () => {
        await client.register("provider-worker", undefined, undefined, undefined, claudeCaps);
        setBody(kind, { forge_pat: "p", anthropic_oauth_token: "", provider: provider(over) });
        await assert.rejects(claim(), /malformed provider binding/);
      });
    }
  });
}

// PRD #4322 M1a: a provider-bound JUDGE claim also needs claude_provider_judge_v1 on this registration;
// the same binding on an issue claim needs only claude_provider_v1.
describe("a provider judge claim requires claude_provider_judge_v1", () => {
  it("refuses a provider judge claim on a registration with claude_provider_v1 alone, accepts it with both", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    setBody("judge", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    await assert.rejects(client.claimRun(), (e: Error) => /malformed provider binding on claim: judge capability not advertised/.test(e.message) && !e.message.includes(KEY));
    setBody("issue", { forge_pat: "p", anthropic_oauth_token: "", provider: provider() });
    assert.ok(await client.claimRun(), "the same binding on an issue claim needs only claude_provider_v1");
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY]);
    setBody("judge", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    const decoded = await client.claimRun();
    assert.equal((decoded!.secrets as Secrets).provider?.credential, KEY);
  });

  it("does not refuse a vendor judge claim without the judge capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    setBody("judge", { forge_pat: "", anthropic_oauth_token: "vendor-token-do-not-scan" });
    assert.ok(await client.claimRun());
  });
});

// PRD #4322 M1b: a provider-bound JOB claim needs claude_provider_job_v1 on this registration (the
// worker-side backstop of the api's placement clause); the same binding on an issue claim needs only
// claude_provider_v1, and a vendor job claim needs neither.
describe("a provider job claim requires claude_provider_job_v1", () => {
  it("refuses a provider job claim on a registration with claude_provider_v1 and the judge capability but no job capability, accepts it with it", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY]);
    setBody("job", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    await assert.rejects(client.claimRun(), (e: Error) => /malformed provider binding on claim: job capability not advertised/.test(e.message) && !e.message.includes(KEY));
    setBody("issue", { forge_pat: "p", anthropic_oauth_token: "", provider: provider() });
    assert.ok(await client.claimRun(), "the same binding on an issue claim needs only claude_provider_v1");
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY]);
    setBody("job", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    const decoded = await client.claimRun();
    assert.equal((decoded!.secrets as Secrets).provider?.credential, KEY);
  });

  it("does not refuse a vendor job claim without the job capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    setBody("job", { forge_pat: "", anthropic_oauth_token: "vendor-token-do-not-scan" });
    assert.ok(await client.claimRun());
  });
});

// PRD #4322 M3: a provider-bound JOB claim that is also profile-bound (it carries `isolated_fetch`) additionally
// needs claude_provider_isolated_v1 on this registration (the worker-side backstop of the api's placement clause).
// An ordinary provider job and a vendor lane job are decided exactly as before.
describe("a provider isolated job claim requires claude_provider_isolated_v1", () => {
  const LANE_CAPS = [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY];
  const withGrant = (): void => { body.isolated_fetch = { credential: "lane-fetch-credential-do-not-scan-1", profile: "p", hosts: ["docs.example.com"] }; };
  const isolatedJobBody = (): void => { setBody("job", { forge_pat: "", anthropic_oauth_token: "", provider: provider() }); withGrant(); };

  it("refuses an isolated provider job on the job capability alone, decodes it with the isolated capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, LANE_CAPS);
    isolatedJobBody();
    await assert.rejects(client.claimRun(), (e: Error) => /malformed provider binding on claim: isolated job capability not advertised/.test(e.message) && !e.message.includes(KEY));
    await client.register("provider-worker", undefined, undefined, undefined, [...LANE_CAPS, CLAUDE_PROVIDER_ISOLATED_CAPABILITY]);
    isolatedJobBody();
    const decoded = await client.claimRun();
    assert.equal((decoded!.secrets as Secrets).provider?.credential, KEY);
    assert.equal(decoded!.isolated_fetch?.profile, "p", "the grant is delivered beside the binding");
  });

  it("does not let the isolated capability stand in for the job capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_ISOLATED_CAPABILITY]);
    isolatedJobBody();
    await assert.rejects(client.claimRun(), /job capability not advertised/);
  });

  it("leaves an ordinary provider job (no isolated_fetch) gated by the job capability alone", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, LANE_CAPS);
    setBody("job", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    const decoded = await client.claimRun();
    assert.equal((decoded!.secrets as Secrets).provider?.credential, KEY);
  });

  it("leaves a vendor lane job (no provider) untouched without the isolated capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, LANE_CAPS);
    setBody("job", { forge_pat: "", anthropic_oauth_token: "vendor-token-do-not-scan" });
    withGrant();
    assert.ok(await client.claimRun());
  });

  it("a null isolated_fetch is not a lane job", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, LANE_CAPS);
    setBody("job", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    body.isolated_fetch = null;
    assert.ok(await client.claimRun());
  });

  it("clears the capability on a re-register that no longer advertises it", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [...LANE_CAPS, CLAUDE_PROVIDER_ISOLATED_CAPABILITY]);
    isolatedJobBody();
    assert.ok(await client.claimRun());
    await client.register("provider-worker", undefined, undefined, undefined, LANE_CAPS);
    isolatedJobBody();
    await assert.rejects(client.claimRun(), /isolated job capability not advertised/);
  });

  it("refuses the claim after a re-register that throws following a successful one", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [...LANE_CAPS, CLAUDE_PROVIDER_ISOLATED_CAPABILITY]);
    mock.restoreAll();
    mock.method(globalThis, "fetch", async (input: string | URL | Request) => {
      const pathname = new URL(String(input)).pathname;
      if (pathname.endsWith("/register")) return new Response("bad request", { status: 400 });
      if (pathname.endsWith("/runs/claim")) return Response.json(body);
      throw new Error("unexpected request: " + pathname);
    });
    await assert.rejects(client.register("provider-worker", undefined, undefined, undefined, [...LANE_CAPS, CLAUDE_PROVIDER_ISOLATED_CAPABILITY]));
    isolatedJobBody();
    await assert.rejects(client.claimRun(), (e: Error) => /malformed provider binding on claim/.test(e.message) && !e.message.includes(KEY));
  });
});

describe("loopback is accepted only with the worker's own UZI_PROVIDER_ALLOW_LOOPBACK=true", () => {
  const prior = process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
  afterEach(() => {
    if (prior === undefined) delete process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
    else process.env.UZI_PROVIDER_ALLOW_LOOPBACK = prior;
  });

  it("refuses http loopback by default and accepts it with the dev flag", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    delete process.env.UZI_PROVIDER_ALLOW_LOOPBACK;
    setBody("issue", { forge_pat: "p", anthropic_oauth_token: "", provider: provider({ base_url: "http://127.0.0.1:4010/anthropic" }) });
    await assert.rejects(client.claimRun(), /malformed provider binding/);
    process.env.UZI_PROVIDER_ALLOW_LOOPBACK = "true";
    const decoded = await client.claimRun();
    assert.equal((decoded!.secrets as Secrets).provider?.base_url, "http://127.0.0.1:4010/anthropic");
  });
});

// PRD #4323: a Codex provider claim is accepted only when this registration advertised
// codex_provider_v1 with the Codex harness and runtime v2 (the trio the api admits it on).
const codexProvider = (): Record<string, unknown> => provider({ engine: "codex", protocol: "openai_responses",
  model_map: { default: { model: "gateway-default" } } });
const CODEX_CAPS = ["codex_provider_v1", "codex_harness_v1", "codex_runtime_v2", "codex_custom_model_v1"];

// Issue #4574: a Codex provider-bound JUDGE claim also needs codex_provider_judge_v1; the same
// binding on an issue claim needs only the Codex provider trio.
describe("a Codex provider judge claim requires codex_provider_judge_v1", () => {
  it("refuses a Codex provider judge on the trio alone, accepts it with the judge capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, CODEX_CAPS);
    setBody("judge", { forge_pat: "", anthropic_oauth_token: "", provider: codexProvider() });
    await assert.rejects(client.claimRun(), (e: Error) => /malformed provider binding on claim: judge capability not advertised/.test(e.message) && !e.message.includes(KEY));
    setBody("issue", { provider: codexProvider() });
    assert.ok(await client.claimRun(), "the same binding on an issue claim needs only the Codex provider trio");
    await client.register("provider-worker", undefined, undefined, undefined, [...CODEX_CAPS, CODEX_PROVIDER_JUDGE_CAPABILITY]);
    setBody("judge", { forge_pat: "", anthropic_oauth_token: "", provider: codexProvider() });
    const decoded = await client.claimRun();
    assert.equal((decoded!.secrets as { provider?: { engine: string } }).provider?.engine, "codex");
  });

  it("does not let the Claude judge capability stand in for the Codex one", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [...CODEX_CAPS, CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY]);
    setBody("judge", { forge_pat: "", anthropic_oauth_token: "", provider: codexProvider() });
    await assert.rejects(client.claimRun(), /judge capability not advertised/);
  });
});

// Issue #4574 M2: a Codex provider-bound CROSS-CHECK claim also needs codex_provider_checker_v1.
describe("a Codex provider cross-check claim requires codex_provider_checker_v1", () => {
  // The dedicated cross-check lane answers with the X-Uzi-Claim-Kind marker the client cross-checks.
  beforeEach(() => {
    mock.restoreAll();
    mock.method(globalThis, "fetch", async (input: string | URL | Request) => {
      const pathname = new URL(String(input)).pathname;
      if (pathname.endsWith("/register")) return Response.json({ worker_id: "provider-worker" });
      if (pathname.endsWith("/runs/claim")) return Response.json(body, { headers: { "X-Uzi-Claim-Kind": "cross_check" } });
      throw new Error("unexpected request: " + pathname);
    });
  });

  it("refuses a Codex provider checker on the trio alone, accepts it with the checker capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, CODEX_CAPS);
    setBody("cross_check", { forge_pat: "", provider: codexProvider() });
    await assert.rejects(client.claimCrossCheck(), (e: Error) => /malformed provider binding on claim: checker capability not advertised/.test(e.message) && !e.message.includes(KEY));
    await client.register("provider-worker", undefined, undefined, undefined, [...CODEX_CAPS, CODEX_PROVIDER_CHECKER_CAPABILITY]);
    setBody("cross_check", { forge_pat: "", provider: codexProvider() });
    const decoded = await client.claimCrossCheck();
    assert.equal((decoded!.secrets as { provider?: { engine: string } }).provider?.engine, "codex");
  });

  it("does not let the judge capability stand in for the checker one", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [...CODEX_CAPS, CODEX_PROVIDER_JUDGE_CAPABILITY]);
    setBody("cross_check", { forge_pat: "", provider: codexProvider() });
    await assert.rejects(client.claimCrossCheck(), /checker capability not advertised/);
  });
});

// PRD #4322 M2: a Claude provider-bound CROSS-CHECK claim also needs claude_provider_checker_v1 on this
// registration (the worker-side backstop of the api's placement clause).
describe("a Claude provider cross-check claim requires claude_provider_checker_v1", () => {
  // The dedicated cross-check lane answers with the X-Uzi-Claim-Kind marker the client cross-checks.
  beforeEach(() => {
    mock.restoreAll();
    mock.method(globalThis, "fetch", async (input: string | URL | Request) => {
      const pathname = new URL(String(input)).pathname;
      if (pathname.endsWith("/register")) return Response.json({ worker_id: "provider-worker" });
      if (pathname.endsWith("/runs/claim")) return Response.json(body, { headers: { "X-Uzi-Claim-Kind": "cross_check" } });
      throw new Error("unexpected request: " + pathname);
    });
  });
  const claudeCheckerBody = (): void => setBody("cross_check", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });

  it("refuses a Claude provider checker on claude_provider_v1 alone, accepts it with the checker capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    claudeCheckerBody();
    await assert.rejects(client.claimCrossCheck(), (e: Error) => /malformed provider binding on claim: checker capability not advertised/.test(e.message) && !e.message.includes(KEY));
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY]);
    claudeCheckerBody();
    const decoded = await client.claimCrossCheck();
    assert.equal((decoded!.secrets as { provider?: { engine: string; credential: string } }).provider?.engine, "claude");
    assert.equal((decoded!.secrets as Secrets).provider?.credential, KEY);
  });

  it("does not let the judge or job capability stand in for the checker one", async () => {
    await client.register("provider-worker", undefined, undefined, undefined,
      [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY]);
    claudeCheckerBody();
    await assert.rejects(client.claimCrossCheck(), /checker capability not advertised/);
  });

  it("does not let the Codex checker capability stand in for the Claude one", async () => {
    await client.register("provider-worker", undefined, undefined, undefined,
      [CLAUDE_PROVIDER_CAPABILITY, ...CODEX_CAPS, CODEX_PROVIDER_CHECKER_CAPABILITY]);
    claudeCheckerBody();
    await assert.rejects(client.claimCrossCheck(), /checker capability not advertised/);
  });

  it("does not let the Claude checker capability stand in for the provider capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CHECKER_CAPABILITY]);
    claudeCheckerBody();
    await assert.rejects(client.claimCrossCheck(), (e: Error) => /malformed provider binding on claim: capability not advertised/.test(e.message));
  });

  it("does not refuse a vendor cross-check claim without the checker capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    setBody("cross_check", { forge_pat: "", anthropic_oauth_token: "vendor-token-do-not-scan" });
    assert.ok(await client.claimCrossCheck());
  });

  it("clears the capability on a re-register that no longer advertises it", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY]);
    claudeCheckerBody();
    assert.ok(await client.claimCrossCheck());
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    claudeCheckerBody();
    await assert.rejects(client.claimCrossCheck(), /checker capability not advertised/);
  });

  it("refuses the claim after a re-register that throws following a successful one", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY]);
    mock.restoreAll();
    mock.method(globalThis, "fetch", async (input: string | URL | Request) => {
      const pathname = new URL(String(input)).pathname;
      if (pathname.endsWith("/register")) return new Response("bad request", { status: 400 });
      if (pathname.endsWith("/runs/claim")) return Response.json(body, { headers: { "X-Uzi-Claim-Kind": "cross_check" } });
      throw new Error("unexpected request: " + pathname);
    });
    await assert.rejects(client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY]));
    claudeCheckerBody();
    await assert.rejects(client.claimCrossCheck(), (e: Error) => /malformed provider binding on claim/.test(e.message) && !e.message.includes(KEY));
  });
});

// PRD #4322 M2: the Claude checker capability gates a cross-check claim only; a Claude job, judge, issue or
// chat claim is decided exactly as before, with or without it.
describe("the Claude checker capability leaves every other Claude provider kind unaffected", () => {
  const claudeJobJudge = [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY];
  for (const [label, caps] of [
    ["without the checker capability", claudeJobJudge],
    ["with the checker capability", [...claudeJobJudge, CLAUDE_PROVIDER_CHECKER_CAPABILITY]],
  ] as const) {
    it(`accepts a Claude provider job, judge, issue and chat claim ${label}`, async () => {
      await client.register("provider-worker", undefined, undefined, undefined, [...caps]);
      for (const kind of ["job", "judge", "issue"]) {
        setBody(kind, { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
        const claimed = await client.claimRun();
        assert.equal(claimed?.secrets.provider?.engine, "claude", kind);
        assert.equal(claimed?.secrets.provider?.credential, KEY, kind);
      }
      setBody("chat", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
      const chat = await client.claimChat();
      assert.equal(chat?.secrets.provider?.engine, "claude", "chat");
      assert.equal(chat?.secrets.provider?.credential, KEY, "chat");
    });
  }

  // Claude eval grading is claimed on the ordinary lane and stays gated by the judge capability; the
  // checker capability neither admits it nor is required for it (a Codex eval grade claim, by contrast,
  // needs the Codex checker capability).
  const EVAL_GRADE_CAPS = ["eval_grade_v1", "eval_grade_provider_v1"];
  it("leaves a Claude provider eval grade claim gated by the judge capability, not the checker one", async () => {
    const evalBody = (): void => setBody("eval_grade", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    await client.register("provider-worker", undefined, undefined, undefined,
      [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JUDGE_CAPABILITY, ...EVAL_GRADE_CAPS]);
    evalBody();
    const grade = await client.claimRun();
    assert.equal(grade?.secrets.provider?.engine, "claude");
    assert.equal(grade?.secrets.provider?.credential, KEY);
    await client.register("provider-worker", undefined, undefined, undefined,
      [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY, ...EVAL_GRADE_CAPS]);
    evalBody();
    await assert.rejects(client.claimRun(), (e: Error) => /malformed provider binding on claim: judge capability not advertised/.test(e.message) && !e.message.includes(KEY));
  });

  it("still refuses a provider job and judge claim on the checker capability alone, with their own capability messages", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_CHECKER_CAPABILITY]);
    setBody("job", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    await assert.rejects(client.claimRun(), /job capability not advertised/);
    setBody("judge", { forge_pat: "", anthropic_oauth_token: "", provider: provider() });
    await assert.rejects(client.claimRun(), /judge capability not advertised/);
    setBody("issue", { forge_pat: "p", anthropic_oauth_token: "", provider: provider() });
    assert.ok(await client.claimRun(), "an issue claim needs only claude_provider_v1");
  });
});

describe("a failed re-register fails closed", () => {
  it("refuses a Codex provider claim after a re-register that throws following a successful one", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, CODEX_CAPS);
    mock.restoreAll();
    mock.method(globalThis, "fetch", async (input: string | URL | Request) => {
      const pathname = new URL(String(input)).pathname;
      if (pathname.endsWith("/register")) return new Response("bad request", { status: 400 });
      if (pathname.endsWith("/runs/claim")) return Response.json(body);
      throw new Error("unexpected request: " + pathname);
    });
    await assert.rejects(client.register("provider-worker", undefined, undefined, undefined, CODEX_CAPS));
    setBody("issue", { provider: codexProvider() });
    await assert.rejects(client.claimRun(), (e: unknown) => e instanceof Error &&
      "reason" in e && e.reason === "provider_lane_unsupported");
  });
});

for (const [label, kind, claim] of LANES) {
  it(`${label} accepts a Codex provider when codex_provider_v1 and the Codex runtime capabilities are advertised`, async () => {
    await client.register("provider-worker", undefined, undefined, undefined, CODEX_CAPS);
    setBody(kind, { provider: codexProvider() });
    const decoded = await claim();
    assert.equal((decoded!.secrets as { provider?: { engine: string } }).provider?.engine, "codex");
  });

  for (const [control, caps] of [
    ["a legacy worker with no provider capabilities", []],
    ["an A1-only worker (claude_provider_v1 only)", [CLAUDE_PROVIDER_CAPABILITY]],
    ["a Codex-disabled worker (codex_provider_v1 without the harness)", [CLAUDE_PROVIDER_CAPABILITY, "codex_provider_v1"]],
    ["a worker missing codex_runtime_v2", ["codex_provider_v1", "codex_harness_v1"]],
    ["a worker missing the Codex harness (provider and runtime v2 only)", ["codex_provider_v1", "codex_runtime_v2"]],
    ["a worker with the Codex runtime but not codex_provider_v1", ["codex_harness_v1", "codex_runtime_v2", "codex_custom_model_v1"]],
  ] as const) {
    it(`${label} refuses a Codex provider on ${control}`, async () => {
      await client.register("provider-worker", undefined, undefined, undefined, [...caps]);
      setBody(kind, { provider: codexProvider() });
      await assert.rejects(claim(), (e: unknown) => e instanceof Error &&
        "reason" in e && e.reason === "provider_lane_unsupported" && !e.message.includes(KEY));
    });
  }
}

// Issue #5115: a provider claim whose binding model map carries an `effort` on ANY entry needs
// provider_model_effort_v1 on this registration, on every lane and both engines: the api offers such a run only
// to a worker advertising it, and an older image would drop the key and run the engine at its own default. A
// binding without an effort key needs nothing beyond its engine's provider capabilities, and the value does not
// matter (off counts), mirroring the api's presence test.
describe("a provider claim with a per-model effort requires provider_model_effort_v1", () => {
  const effortMap = { sonnet: { model: "corp-sonnet" }, haiku: { model: "corp-haiku", effort: "high" } };
  const offMap = { haiku: { model: "corp-haiku", effort: "off" } };
  for (const [label, kind, claim] of LANES) {
    const claudeCaps = kind === "job" ? [CLAUDE_PROVIDER_CAPABILITY, CLAUDE_PROVIDER_JOB_CAPABILITY] : [CLAUDE_PROVIDER_CAPABILITY];
    for (const [name, map] of [["a level", effortMap], ["off", offMap]] as const) {
      it(`${label} refuses a Claude binding with ${name} without the capability, accepts it with it`, async () => {
        await client.register("provider-worker", undefined, undefined, undefined, claudeCaps);
        setBody(kind, { forge_pat: "p", anthropic_oauth_token: "", provider: provider({ model_map: map }) });
        await assert.rejects(claim(), (e: Error) => /malformed provider binding on claim: effort capability not advertised/.test(e.message) && !e.message.includes(KEY));
        await client.register("provider-worker", undefined, undefined, undefined, [...claudeCaps, PROVIDER_MODEL_EFFORT_CAPABILITY]);
        setBody(kind, { forge_pat: "p", anthropic_oauth_token: "", provider: provider({ model_map: map }) });
        const decoded = await claim();
        assert.equal((decoded!.secrets as Secrets).provider?.credential, KEY);
      });
    }
    it(`${label} accepts a binding with no effort key on a registration without the capability`, async () => {
      await client.register("provider-worker", undefined, undefined, undefined, claudeCaps);
      setBody(kind, { forge_pat: "p", anthropic_oauth_token: "", provider: provider() });
      assert.ok(await claim());
    });
    it(`${label} refuses a Codex binding with an effort without the capability, accepts it with it`, async () => {
      const codexEffort = codexProvider();
      (codexEffort.model_map as Record<string, unknown>).default = { model: "corp-default", effort: "high" };
      await client.register("provider-worker", undefined, undefined, undefined, CODEX_CAPS);
      setBody(kind, { provider: codexEffort });
      await assert.rejects(claim(), (e: Error) => /malformed provider binding on claim: effort capability not advertised/.test(e.message) && !e.message.includes(KEY));
      await client.register("provider-worker", undefined, undefined, undefined, [...CODEX_CAPS, PROVIDER_MODEL_EFFORT_CAPABILITY]);
      setBody(kind, { provider: codexEffort });
      assert.equal(((await claim())!.secrets as { provider?: { engine: string } }).provider?.engine, "codex");
    });
  }

  it("does not let the capability stand in for the engine's provider capability", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [PROVIDER_MODEL_EFFORT_CAPABILITY]);
    setBody("issue", { forge_pat: "p", anthropic_oauth_token: "", provider: provider({ model_map: effortMap }) });
    await assert.rejects(client.claimRun(), /capability not advertised/);
  });

  it("forgets the capability when a re-register no longer advertises it", async () => {
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY, PROVIDER_MODEL_EFFORT_CAPABILITY]);
    setBody("issue", { forge_pat: "p", anthropic_oauth_token: "", provider: provider({ model_map: effortMap }) });
    assert.ok(await client.claimRun());
    await client.register("provider-worker", undefined, undefined, undefined, [CLAUDE_PROVIDER_CAPABILITY]);
    await assert.rejects(client.claimRun(), /effort capability not advertised/);
  });
});
