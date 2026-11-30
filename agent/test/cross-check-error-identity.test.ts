import { it } from "node:test";
import assert from "node:assert/strict";
import { crossCheckErrorIdentity, crossCheckMalformedDetails } from "../src/cross-check-error-identity.js";
import { RequestError, StateReportUnappliedError, CodexRequestFailure, CodexOperationAdmissionError } from "../src/client.js";
import { CrossCheckMalformedError } from "../src/codex/cross-check.js";
import { CrossCheckCheckerUnavailableError } from "../src/codex/model-rejection.js";
import { CrossCheckConfinementError } from "../src/cross-check-confinement.js";
import { CodexTransportError } from "../src/codex/transport.js";
import { TrustedExecutionRefusal } from "../src/trusted-execution-refusal.js";
import { CodexLaunchError, SupervisedChildExitTimeoutError, RunnerCommandNotStartedError } from "../src/codex/launcher.js";
import { CodexAppServerAuthError } from "../src/codex/appserver-auth.js";

const SENTINEL = "SENTINEL-identity-4897";

// Instances are built without running constructors so the table needs no per-class argument knowledge.
const bare = (cls: { prototype: object }): unknown => Object.create(cls.prototype);

const recognised: [string, { prototype: object }][] = [
  ["Error", Error], ["SyntaxError", SyntaxError], ["TypeError", TypeError], ["RangeError", RangeError],
  ["RequestError", RequestError], ["StateReportUnappliedError", StateReportUnappliedError],
  ["CodexRequestFailure", CodexRequestFailure], ["CodexOperationAdmissionError", CodexOperationAdmissionError],
  ["CrossCheckMalformedError", CrossCheckMalformedError], ["CrossCheckCheckerUnavailableError", CrossCheckCheckerUnavailableError],
  ["CrossCheckConfinementError", CrossCheckConfinementError], ["CodexTransportError", CodexTransportError],
  ["TrustedExecutionRefusal", TrustedExecutionRefusal], ["CodexLaunchError", CodexLaunchError],
  ["SupervisedChildExitTimeoutError", SupervisedChildExitTimeoutError], ["RunnerCommandNotStartedError", RunnerCommandNotStartedError],
  ["CodexAppServerAuthError", CodexAppServerAuthError],
];
for (const [name, cls] of recognised) {
  it("identity names " + name, () => {
    assert.deepEqual(crossCheckErrorIdentity(bare(cls), false), { error_name: name, local_abort: false });
  });
}

it("identity names genuine DOMException abort and timeout, else DOMException", () => {
  assert.equal(crossCheckErrorIdentity(new DOMException("m", "AbortError"), true).error_name, "AbortError");
  assert.equal(crossCheckErrorIdentity(new DOMException("m", "TimeoutError"), false).error_name, "TimeoutError");
  assert.equal(crossCheckErrorIdentity(new DOMException(SENTINEL, SENTINEL), false).error_name, "DOMException");
  assert.equal(crossCheckErrorIdentity(new DOMException("m", "AbortError"), true).local_abort, true);
});

it("identity is frozen", () => {
  assert.ok(Object.isFrozen(crossCheckErrorIdentity(new Error("x"), false)));
});

it("http_status is kept only for the status-bearing classes and valid values", () => {
  assert.equal(crossCheckErrorIdentity(new RequestError("GET", "/x", 502, "b"), false).http_status, 502);
  const sr = Object.assign(bare(StateReportUnappliedError) as object, { status: 409 });
  assert.equal(crossCheckErrorIdentity(sr, false).http_status, 409);
  const ad = Object.assign(bare(CodexOperationAdmissionError) as object, { status: 503 });
  assert.equal(crossCheckErrorIdentity(ad, false).http_status, 503);
  assert.equal(crossCheckErrorIdentity(Object.assign(new Error("x"), { status: 502 }), false).http_status, undefined);
  for (const bad of [999, 99, 600, "502", Number.NaN, 502.5, Infinity]) {
    const e = Object.assign(bare(RequestError) as object, { status: bad });
    assert.equal("http_status" in crossCheckErrorIdentity(e, false), false, String(bad));
  }
  let fired = false;
  const getter = Object.defineProperty(bare(RequestError) as object, "status", { get() { fired = true; return 502; } });
  assert.equal("http_status" in crossCheckErrorIdentity(getter, false), false);
  assert.equal(fired, false);
});

it("error_code is allowlisted, own data only, one cause level", () => {
  assert.equal(crossCheckErrorIdentity(Object.assign(new Error("x"), { code: "ETIMEDOUT" }), false).error_code, "ETIMEDOUT");
  assert.equal(crossCheckErrorIdentity(new TypeError("x", { cause: { code: "UND_ERR_SOCKET" } }), false).error_code, "UND_ERR_SOCKET");
  assert.equal(crossCheckErrorIdentity(new Error("x", { cause: { cause: { code: "EPIPE" } } }), false).error_code, undefined);
  assert.equal("error_code" in crossCheckErrorIdentity(Object.assign(new Error("x"), { code: SENTINEL }), false), false);
  assert.equal("error_code" in crossCheckErrorIdentity(Object.assign(new Error("x"), { code: "provider_error" }), false), false);
  let fired = false;
  const getter = Object.defineProperty(new Error("x"), "code", { get() { fired = true; return "ECONNRESET"; } });
  assert.equal("error_code" in crossCheckErrorIdentity(getter, false), false);
  assert.equal(fired, false);
  const inherited = Object.create(Object.assign(new Error("x"), { code: "ECONNRESET" }));
  assert.equal("error_code" in crossCheckErrorIdentity(inherited, false), false);
});

it("hostile errors cannot brand themselves", () => {
  class SentinelNamedError extends Error {}
  const spoofName = Object.assign(new Error("x"), { name: SENTINEL });
  const spoofCtor = Object.defineProperty(new SentinelNamedError("x"), "constructor", { value: Error });
  const staticName = Object.defineProperty(class extends Error {}, "name", { value: SENTINEL });
  for (const e of [new SentinelNamedError("x"), spoofCtor, new staticName("x")]) {
    assert.equal(crossCheckErrorIdentity(e, false).error_name, "other");
    assert.equal(JSON.stringify(crossCheckErrorIdentity(e, false)).includes("Sentinel"), false);
  }
  assert.equal(crossCheckErrorIdentity(spoofName, false).error_name, "Error");
  assert.equal(JSON.stringify(crossCheckErrorIdentity(spoofName, false)).includes(SENTINEL), false);
});

it("proxies with throwing traps and primitives collapse to other", () => {
  const trap = () => { throw new Error(SENTINEL); };
  const proxy = new Proxy({}, { getPrototypeOf: trap, getOwnPropertyDescriptor: trap, get: trap, has: trap });
  assert.deepEqual(crossCheckErrorIdentity(proxy, true), { error_name: "other", local_abort: true });
  for (const v of [undefined, null, 42, SENTINEL, true, Symbol("s")]) {
    assert.deepEqual(crossCheckErrorIdentity(v, false), { error_name: "other", local_abort: false });
  }
});

it("one prototype snapshot selects both the name and the status gate", () => {
  // A proxy that answers RequestError.prototype first and Error.prototype afterwards must not yield an
  // Error identity carrying an HTTP status (or the reverse).
  let reads = 0;
  const target = Object.create(RequestError.prototype, { status: { value: 502, enumerable: true } });
  const flip = new Proxy(target, { getPrototypeOf: () => (reads++ === 0 ? RequestError.prototype : Error.prototype) });
  assert.deepEqual(crossCheckErrorIdentity(flip, false), { error_name: "RequestError", local_abort: false, http_status: 502 });
  assert.equal(reads, 1);
});

const SUBREASONS = ["invalid_json", "verdict_schema", "finding_schema", "findings_cap", "code_findings", "result_cap", "unknown",
  "foreign_item", "delta_after_completion", "invalid_item_identity", "stream_cap", "completion_invalid", "stream_mismatch",
  "invalid_phase", "structured_output_retries"] as const;

for (const sub of SUBREASONS) {
  it("malformed details keep subreason " + sub, () => {
    assert.deepEqual(crossCheckMalformedDetails(new CrossCheckMalformedError("m", sub)), { subreason: sub });
  });
}

it("malformed details validate subreason and shape", () => {
  const withShape = (shape: unknown) => Object.assign(new CrossCheckMalformedError("m", "invalid_json"), { finalTextShape: shape });
  const good = { final_text_bytes: 12, final_text_empty: false, final_text_starts_with_code_fence: true };
  assert.deepEqual(crossCheckMalformedDetails(withShape(good)), { subreason: "invalid_json", finalTextShape: good });
  assert.ok(Object.isFrozen(crossCheckMalformedDetails(withShape(good))));
  assert.deepEqual(crossCheckMalformedDetails(Object.assign(new Error("m"), { subreason: SENTINEL })), { subreason: "unknown" });
  assert.deepEqual(crossCheckMalformedDetails(new CrossCheckMalformedError("m")), { subreason: "unknown" });
  for (const bad of [
    { ...good, final_text_bytes: SENTINEL }, { ...good, final_text_bytes: -1 }, { ...good, final_text_bytes: 1.5 },
    { ...good, final_text_bytes: Number.MAX_SAFE_INTEGER + 1 }, { ...good, final_text_empty: "false" },
    { ...good, final_text_starts_with_code_fence: 1 }, { final_text_bytes: 1 }, null, SENTINEL,
  ]) {
    const out = crossCheckMalformedDetails(withShape(bad));
    assert.equal("finalTextShape" in out, false);
    assert.equal(JSON.stringify(out).includes(SENTINEL), false);
  }
  let fired = false;
  const getter = Object.defineProperty(new Error("m"), "subreason", { get() { fired = true; return "invalid_json"; } });
  assert.deepEqual(crossCheckMalformedDetails(getter), { subreason: "unknown" });
  assert.equal(fired, false);
  const trap = () => { throw new Error(SENTINEL); };
  assert.deepEqual(crossCheckMalformedDetails(new Proxy({}, { getOwnPropertyDescriptor: trap, get: trap })), { subreason: "unknown" });
  for (const v of [undefined, null, 42, SENTINEL]) assert.deepEqual(crossCheckMalformedDetails(v), { subreason: "unknown" });
});
