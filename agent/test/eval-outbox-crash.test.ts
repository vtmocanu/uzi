import assert from "node:assert/strict";
import { fork } from "node:child_process";
import { once } from "node:events";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import { MessageBatcher } from "../src/batcher.js";
import { WorkerClient } from "../src/client.js";
import { validateEvalOutputGuard, withEvalOutputGuard } from "../src/eval-output-guard.js";
import { Outbox } from "../src/outbox.js";
import type { ClaimResponse, OutgoingMessage } from "../src/protocol.js";
import { nullLogger } from "./helpers.js";

const runId = "78fce379-83fb-4c05-ad73-80c7140ed097";
const generation = 1;
const cases = {
  organization: "crash-fixture-organization",
  "personal checker-safe": "crash-fixture-personal",
  "personal number-only": "1234567890123456",
  "personal JSON-structural": "crash:fixture-personal",
} as const;
type Scenario = keyof typeof cases;

function openOutbox(root: string) {
  return new Outbox({
    root,
    log: nullLogger(),
    runMaxBytes: 64 * 1024 * 1024,
    maxBytes: 512 * 1024 * 1024,
    retentionMs: 86_400_000,
  });
}

async function childFlight(root: string, scenario: Scenario): Promise<void> {
  const credential = cases[scenario];
  const claim = {
    kind: "eval_trial", run_id: runId, claim_generation: generation,
    ...(scenario === "organization" ? { organization_output_guard_required: true } : {}),
    eval_trial: { base_sha: "a".repeat(40), wall_deadline_at: new Date(Date.now() + 60_000).toISOString() },
    secrets: { forge_pat: "", provider: { provider_id: "fixture", engine: "codex", revision: 1,
      protocol: "openai_responses", base_url: "https://gateway.invalid", auth_style: "bearer",
      credential, model_map: { default: { model: "fixture-model" } } } },
  } as ClaimResponse;
  const provider = validateEvalOutputGuard(claim);
  const outbox = openOutbox(root);
  await outbox.init();
  let segmentCommitted = false;
  const appendSegment = outbox.appendSegment.bind(outbox);
  outbox.appendSegment = async (...args) => {
    await appendSegment(...args);
    segmentCommitted = true;
  };
  const exercise = async () => {
    const accepted: number[] = [];
    const refused: number[] = [];
    let outage = false;
    const client = new WorkerClient("http://fixture.invalid", "join-fixture", "test", nullLogger(), {
      fetch: async (url, init) => {
        if (String(url).endsWith("/register")) return Response.json({ worker_id: "worker" });
        assert.ok(String(url).endsWith(`/runs/${runId}/messages`));
        const body = JSON.parse(String(init?.body)) as { claim_generation?: number; messages: OutgoingMessage[] };
        assert.equal(body.claim_generation, generation);
        const sink = outage ? refused : accepted;
        for (const message of body.messages) sink.push(message.seq);
        return new Response(null, { status: outage ? 503 : 204 });
      },
    });
    await client.register("worker", "base", 1, undefined, ["credential_switch_v1"]);
    const batcher = new MessageBatcher(client, runId, 0, 5, nullLogger(), undefined, undefined, {
      generation, transientTripMs: 0, spillBufferBytes: 1,
      ...(provider ? {} : { outbox }),
    });
    batcher.emit({ kind: "status", agent: "worker", payload: { text: "committed prefix" } });
    assert.equal(await batcher.flushOwnedMessages(AbortSignal.timeout(3000)), true);
    outage = true;
    batcher.emit({ kind: "status", agent: "worker", payload: { text: "unacknowledged tail" } });
    const deadline = AbortSignal.timeout(6000);
    while (provider ? !batcher.isTripped() : !segmentCommitted) {
      await delay(10, undefined, { signal: deadline });
    }
    process.send?.({ accepted, refused, spilled: batcher.isSpilled() });
    // The test parent kills this process. No close or outbox drain gets a turn.
    await delay(60_000);
  };
  if (provider) await withEvalOutputGuard(claim, provider.credential, exercise);
  else await exercise();
}

if (process.argv[2] === "eval-outbox-child") {
  await childFlight(process.argv[3]!, process.argv[4] as Scenario);
} else {
  for (const scenario of Object.keys(cases) as Scenario[]) {
    test(`Codex eval outbox after process death for ${scenario}`, async t => {
      const root = await fs.mkdtemp(path.join(os.tmpdir(), "eval-spool-crash-"));
      t.after(() => fs.rm(root, { force: true, recursive: true }));
      const outboxRoot = path.join(root, "outbox");
      // SIGKILL bypasses the child's hermetic-proc exit cleanup.
      // Keep its scratch under the parent-owned fixture directory.
      const child = fork(fileURLToPath(import.meta.url), ["eval-outbox-child", outboxRoot, scenario], {
        env: { ...process.env, TMPDIR: root, TMP: root, TEMP: root },
        execArgv: ["--import", "tsx"], stdio: ["ignore", "ignore", "inherit", "ipc"],
      });
      const exited = once(child, "exit");
      const ready = once(child, "message", { signal: AbortSignal.timeout(12_000) });
      try {
        const [message] = await Promise.race([
          ready, exited.then(([code, signal]) => assert.fail(`fixture exited before outage: ${code}/${signal}`)),
        ]);
        assert.deepEqual(message, { accepted: [1], refused: [2], spilled: scenario !== "organization" });
      } finally {
        child.kill("SIGKILL");
        const [code, signal] = await exited;
        assert.equal(code, null);
        assert.equal(signal, "SIGKILL");
      }
      const restarted = openOutbox(outboxRoot);
      await restarted.init();
      const attempted: number[] = [];
      const result = await restarted.drainRun(runId, async (messages, replayGeneration) => {
        assert.equal(replayGeneration, generation);
        for (const message of messages) {
          assert.deepEqual(message.payload, { text: "unacknowledged tail" });
          attempted.push(message.seq);
        }
        // This fixture observes replay attempts. The live API test pins its
        // actual closed-generation refusal and preservation of the prefix.
        throw new Error("claim already closed");
      });
      const guarded = scenario === "organization";
      assert.deepEqual(attempted, guarded ? [] : [2]);
      assert.equal(result.retired, guarded);
      assert.equal(restarted.hasUndrainedMessages(runId), !guarded);
    });
  }
}
