import assert from "node:assert/strict";
import { WorkerClient } from "../../src/client.js";
import { validateEvalOutputGuard, withEvalOutputGuard } from "../../src/eval-output-guard.js";
import type { EvalGradeClaim } from "../../src/eval-grade-contract.js";
import { nullLogger } from "../helpers.js";

const chunks: Buffer[] = [];
let length = 0;
for await (const chunk of process.stdin) {
  const part = Buffer.from(chunk);
  length += part.length;
  assert.ok(length < 1024 * 1024, "fixture input exceeded its bound");
  chunks.push(part);
}

const { url, token, claim, outcome } = JSON.parse(Buffer.concat(chunks).toString("utf8")) as {
  url: string; token: string; claim: EvalGradeClaim; outcome: "refused" | "bare" | "wrapped";
};
assert.equal(new URL(url).hostname, "127.0.0.1");
const provider = validateEvalOutputGuard(claim);
assert.ok(provider);
const expectedKey = "u0026grade-output-" + "fixture";
assert.equal(provider.credential === expectedKey, true, "claim carried a different fixture key");

const sent: string[] = [];
const client = new WorkerClient(url, token, "test", nullLogger(), {
  fetch: async (target, init) => {
    sent.push(new URL(String(target)).pathname.split("/").at(-1)!);
    return fetch(target, init);
  },
});
const generation = claim.claim_generation!;
const signal = AbortSignal.timeout(10_000);
const payload = (evidence: string) => ({
  rubric_version: 1,
  verdict: "pass",
  criteria: Object.fromEntries([
    "solves_issue", "acceptance_criteria", "correctness", "tests", "scope_discipline", "maintainability",
  ].map(name => [name, { score: 5, evidence }])),
});
const result = (evidence: string, wrap: boolean) => {
  const grade = payload(evidence);
  return JSON.stringify(wrap ? { result: grade, resolved_model: "fixture-model" } : grade);
};
const usage = (model: string) => client.postMessages(claim.run_id, [{
  kind: "status", agent: "eval-grader", seq: 1,
  payload: { event: "result", modelUsage: { [model]: { inputTokens: 7, outputTokens: 2 } } },
}], generation, signal);
const postResult = (evidence: string, wrap: boolean) =>
  client.postEvalGradeResult(claim.run_id, generation, result(evidence, wrap), signal);

if (outcome === "refused") {
  const unsafe = "&grade-output-fixture";
  assert.ok(!result(unsafe, true).includes(expectedKey), "fixture key must be reconstructed after encoding");
  const blocked = { message: "eval_output_guard_refused" };
  await withEvalOutputGuard(claim, provider.credential, () => assert.rejects(postResult(unsafe, true), blocked));
  await withEvalOutputGuard(claim, provider.credential, () => assert.rejects(usage(unsafe), blocked));
  assert.deepEqual(sent, []);
} else {
  await withEvalOutputGuard(claim, provider.credential, async () => {
    await usage("gpt-6-sol");
    await postResult("&safe-evidence", outcome === "wrapped");
  });
  assert.deepEqual(sent, ["messages", "eval-grade-result"]);
}
