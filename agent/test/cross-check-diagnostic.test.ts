import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { crossCheckDiagnostic, crossCheckExecutionError, crossCheckProviderError, providerClassOf } from "../src/cross-check-diagnostic.js";

const LITERALS = ["authentication_failed", "oauth_org_not_allowed", "account_on_hold", "verification_required",
  "billing_error", "rate_limit", "overloaded", "invalid_request", "model_not_found",
  "server_error", "unknown", "max_output_tokens", "cloud_credential_error"];

describe("providerClassOf", () => {
  it("maps each pinned literal to itself", () => {
    for (const literal of LITERALS) assert.equal(providerClassOf(literal), literal);
  });
  it("returns undefined for anything else", () => {
    for (const value of ["Rate_limit", "rate_limit ", "", 42, {}, undefined, null, ["rate_limit"]]) {
      assert.equal(providerClassOf(value), undefined);
    }
  });
});

describe("crossCheckDiagnostic provider_class", () => {
  it("carries the class only for a Claude provider_error, in order, frozen", () => {
    for (const literal of LITERALS) {
      const d = crossCheckDiagnostic(crossCheckProviderError(literal), "plan", "claude");
      assert.deepEqual(Object.keys(d), ["event", "stage", "harness", "reason_class", "code", "provider_class", "text"]);
      assert.equal(d.provider_class, literal);
      assert.equal(d.code, "provider_error");
      assert.equal(Object.isFrozen(d), true);
    }
  });
  it("omits the key for an unpinned value", () => {
    const error = crossCheckProviderError("not-pinned");
    assert.equal(error.message, "cross-check model error");
    const d = crossCheckDiagnostic(error, "code", "claude");
    assert.equal(d.code, "provider_error");
    assert.equal("provider_class" in d, false);
  });
  it("omits the key for Codex", () => {
    const d = crossCheckDiagnostic(crossCheckProviderError("rate_limit"), "plan", "codex");
    assert.equal(d.code, "provider_error");
    assert.equal("provider_class" in d, false);
  });
  it("never carries the key on other codes or unbranded errors", () => {
    for (const error of [crossCheckExecutionError("provider_error"), crossCheckExecutionError("transport_ended"),
      crossCheckExecutionError("provider_key_shape"), new Error("rate_limit"), undefined]) {
      const d = crossCheckDiagnostic(error, "plan", "claude");
      assert.equal("provider_class" in d, false);
    }
  });
});
