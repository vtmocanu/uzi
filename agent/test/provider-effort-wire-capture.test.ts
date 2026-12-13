import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  diagnosticNamesEffort, effortEvidence, findControlRequest, findControlRequests, harnessDiagnostic, noControlFailure, projectRequest,
  sendsNoEffort, type CapturedRequest, type ControlSpec, type WireProtocol,
} from "./provider-effort-wire-capture.js";

// Issue #5112: unit tests of the shared wire-capture helpers, on synthetic requests. The real
// harness captures are agent/test/provider-effort-wire.integration.test.ts and
// e2e/codex-m4/provider-effort-wire.test.ts.

function request(body: Record<string, unknown>, headers: Record<string, string> = {}): CapturedRequest {
  return { url: "/v1/x", headers, body: JSON.stringify(body) };
}

const claudeBody = (thinking: unknown): Record<string, unknown> => ({
  model: "m", max_tokens: 32000, output_config: { effort: "high" }, ...(thinking === undefined ? {} : { thinking }),
});
const codexBody = (extra: Record<string, unknown> = {}, reasoning: Record<string, unknown> = {}): Record<string, unknown> => ({
  model: "m", reasoning: { effort: "high", context: "all_turns", ...reasoning }, ...extra,
});

describe("projectRequest budget projection (Decision 11)", () => {
  it("accepts the known thinking members and ignores display", () => {
    const projection = projectRequest("anthropic_messages", request(claudeBody({ type: "adaptive", display: "updates" })));
    assert.deepEqual(projection.companion_body, { thinking: { type: "adaptive" } });
    assert.deepEqual(projection.budget, { field: "max_tokens", value: 32000 });
  });

  it("refuses a thinking.budget_tokens member", () => {
    assert.throws(
      () => projectRequest("anthropic_messages", request(claudeBody({ type: "enabled", budget_tokens: 2048 }))),
      /unprojected_budget_member: thinking\.budget_tokens .*budget rule \(Decision 11\) need revisiting/);
  });

  it("refuses any other unknown thinking member, and a thinking object without a string type", () => {
    assert.throws(() => projectRequest("anthropic_messages", request(claudeBody({ type: "adaptive", mode: "x" }))), /thinking\.mode/);
    assert.throws(() => projectRequest("anthropic_messages", request(claudeBody({ display: "updates" }))), /thinking without a string type/);
    assert.throws(() => projectRequest("anthropic_messages", request(claudeBody("adaptive"))), /thinking without a string type/);
  });

  it("allows a request with no thinking member", () => {
    assert.deepEqual(projectRequest("anthropic_messages", request(claudeBody(undefined))).companion_body, {});
  });

  it("records a Codex reasoning budget member in the companion body, so the fixture comparison differs", () => {
    const base = projectRequest("openai_responses", request(codexBody()));
    const withBudget = projectRequest("openai_responses", request(codexBody({}, { budget_tokens: 4096 })));
    assert.deepEqual(base.companion_body, { reasoning: { context: "all_turns" } });
    assert.deepEqual(withBudget.companion_body, { reasoning: { context: "all_turns", budget_tokens: 4096 } });
    assert.notDeepEqual(withBudget, base);
  });

  it("records a Codex max_output_tokens budget, null when none is sent", () => {
    assert.equal(projectRequest("openai_responses", request(codexBody())).budget, null);
    assert.deepEqual(projectRequest("openai_responses", request(codexBody({ max_output_tokens: 64 }))).budget,
      { field: "max_output_tokens", value: 64 });
  });

  it("refuses a top-level budget member under another name, for both protocols", () => {
    const stray: Array<[WireProtocol, Record<string, unknown>]> = [
      ["openai_responses", codexBody({ max_tokens: 64 })],
      ["openai_responses", codexBody({ max_completion_tokens: 64 })],
      ["anthropic_messages", { ...claudeBody({ type: "adaptive" }), budget_tokens: 2048 }],
    ];
    for (const [protocol, body] of stray) {
      assert.throws(() => projectRequest(protocol, request(body)), /unprojected_budget_member/, JSON.stringify(Object.keys(body)));
    }
  });
});

describe("harness diagnostic and its classification", () => {
  // Plain words joined at runtime: a synthetic key, never provider-token-shaped.
  const key = ["synthetic", "gateway", "words"].join("-");

  it("keeps the error message and only the tail of stderr", () => {
    const stderr = `${"x".repeat(2000)}TAIL-MARKER`;
    const d = harnessDiagnostic({ error: new Error("boom"), stderr, redact: [] });
    assert.match(d, /^error: boom; stderr tail: /);
    assert.ok(d.endsWith("TAIL-MARKER"));
    assert.ok(d.length < 700, `bounded, got ${d.length}`);
  });

  it("bounds a long error message", () => {
    const d = harnessDiagnostic({ error: new Error("e".repeat(5000)), stderr: "", redact: [] });
    assert.ok(d.length < 600, `bounded, got ${d.length}`);
  });

  it("strips control characters", () => {
    const d = harnessDiagnostic({ error: new Error("a\u0000b\u001b[31mc"), stderr: "line1\r\nline2\u0085end", redact: [] });
    const controls = [...d].filter((ch) => { const c = ch.charCodeAt(0); return c < 0x20 || (c >= 0x7f && c <= 0x9f); });
    assert.deepEqual(controls, []);
    assert.match(d, /stderr tail: line1\s+line2\s*end$/);
  });

  it("never carries the key, in the error or in stderr", () => {
    const d = harnessDiagnostic({
      error: new Error(`401 for Bearer ${key}`), stderr: `x-api-key: ${key}\n${key}`, redact: [key],
    });
    assert.equal(d.includes(key), false);
    assert.match(d, /\[redacted\]/);
  });

  it("accepts a non-Error throw and no error", () => {
    assert.match(harnessDiagnostic({ error: "plain", stderr: "", redact: [] }), /^error: plain;/);
    assert.match(harnessDiagnostic({ stderr: "s", redact: [] }), /^error: ; stderr tail: s$/);
  });

  it("classifies effort case-insensitively", () => {
    assert.equal(diagnosticNamesEffort("error: invalid Effort level; stderr tail: "), true);
    assert.equal(diagnosticNamesEffort("error: XHIGH EFFORT unsupported"), true);
    assert.equal(diagnosticNamesEffort("error: connection refused; stderr tail: "), false);
  });

  const cause = new Error("no request met the positive control (0 recorded; requests meeting each criterion: {})");

  it("fails as a harness refusal before sending when the diagnostic names effort", () => {
    const e = noControlFailure("xhigh", "error: effort level xhigh is not supported; stderr tail: ", cause);
    assert.match(e.message, /^harness refused effort level xhigh before sending \(decision 9 contingency\)/);
    assert.match(e.message, /effort level xhigh is not supported/);
  });

  it("fails as a missing positive control otherwise", () => {
    const e = noControlFailure("low", "error: connection refused; stderr tail: ", cause);
    assert.match(e.message, /^no request met the positive control/);
    assert.match(e.message, /connection refused/);
    assert.equal(/decision 9/.test(e.message), false);
  });
});

describe("the all-matching control and the effort evidence (issue #5115)", () => {
  const spec: ControlSpec = { pathname: "/gw/v1/messages", authStyle: "bearer", key: "synthetic-key-words", model: "corp-opus", marker: "MARK", promptField: "messages" };
  const headers = { authorization: "Bearer synthetic-key-words", "content-type": "application/json" };
  const matching = (extra: Record<string, unknown> = {}, h: Record<string, string> = {}): CapturedRequest => ({
    url: "/gw/v1/messages?beta=true", headers: { ...headers, ...h },
    body: JSON.stringify({ model: "corp-opus", messages: [{ role: "user", content: "MARK hello" }], ...extra }),
  });
  const wrongModel = (): CapturedRequest => ({ ...matching(), body: JSON.stringify({ model: "other", messages: [{ role: "user", content: "MARK" }] }) });

  it("findControlRequests returns every request that meets the control, findControlRequest only the first", () => {
    const a = matching({ n: 1 });
    const b = matching({ n: 2 });
    const all = [wrongModel(), a, wrongModel(), b];
    assert.deepEqual(findControlRequests(all, spec), [a, b]);
    assert.equal(findControlRequest(all, spec), a);
    assert.deepEqual(findControlRequests([wrongModel()], spec), []);
  });

  it("reports a body field naming effort, at any object depth, with its value", () => {
    const e = effortEvidence(matching({ output_config: { effort: "high" }, nested: { deep: { reasoning_effort: "low" } } }));
    assert.deepEqual(e.fields, { "output_config.effort": "high", "nested.deep.reasoning_effort": "low" });
    assert.equal(sendsNoEffort(matching({ output_config: { effort: "high" } })), false);
  });

  it("reports an effort beta token (also among other tokens) and an effort-named header, never an unrelated beta", () => {
    const withBeta = matching({}, { "anthropic-beta": "claude-code-20250219,effort-2025-11-24,context-1m-2025-08-07" });
    assert.deepEqual(effortEvidence(withBeta).betas, ["effort-2025-11-24"]);
    assert.equal(sendsNoEffort(withBeta), false);
    assert.deepEqual(effortEvidence(matching({}, { "x-reasoning-level": "3" })).headers, ["x-reasoning-level"]);
    assert.equal(sendsNoEffort(matching({}, { "anthropic-beta": "claude-code-20250219,interleaved-thinking-2025-05-14" })), true);
  });

  it("a request with no effort member, beta or header sends none; prompt text that says effort is not a member", () => {
    assert.equal(sendsNoEffort(matching({ system: "give it your best effort", tools: [{ name: "effort", input_schema: { properties: { effort: {} } } }] })), true);
  });
});
