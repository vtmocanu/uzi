import { describe, it } from "node:test";
import assert from "node:assert/strict";

import { providerEffortNoticeText, resolveProviderEffort, sdkProviderEffortEntry } from "../src/provider-binding.js";

// Issue #5115 (D3): the one precedence rule a provider model-map entry's effort applies to a model call.

describe("resolveProviderEffort", () => {
  it("an off entry sends nothing and reports the replaced level", () => {
    assert.deepEqual(resolveProviderEffort({ effort: "off" }, "high", false), { effort: undefined, change: { kind: "off", requested: "high" } });
    assert.deepEqual(resolveProviderEffort({ effort: "off" }, "medium", true), { effort: undefined, change: { kind: "off", requested: "medium" } });
  });

  it("an off entry over a built-in pass that sends nothing reports the engine default it suppressed", () => {
    assert.deepEqual(resolveProviderEffort({ effort: "off" }, undefined, true), { effort: undefined, change: { kind: "off", requested: undefined } });
  });

  it("an off entry over an explicit Runtime default (no level, not built-in) sends nothing and reports nothing", () => {
    assert.deepEqual(resolveProviderEffort({ effort: "off" }, undefined, false), { effort: undefined });
  });

  it("a mapped level replaces only uzi's built-in default", () => {
    assert.deepEqual(resolveProviderEffort({ effort: "low" }, "medium", true), { effort: "low", change: { kind: "mapped", requested: "medium", mapped: "low" } });
    assert.deepEqual(resolveProviderEffort({ effort: "xhigh" }, undefined, true), { effort: "xhigh", change: { kind: "mapped", requested: undefined, mapped: "xhigh" } });
  });

  it("an explicit request beats a mapped level", () => {
    assert.deepEqual(resolveProviderEffort({ effort: "low" }, "high", false), { effort: "high" });
    assert.deepEqual(resolveProviderEffort({ effort: "low" }, undefined, false), { effort: undefined }, "an explicit Runtime default stays effortless");
  });

  it("a mapped level equal to the built-in request changes nothing and reports nothing", () => {
    assert.deepEqual(resolveProviderEffort({ effort: "medium" }, "medium", true), { effort: "medium" });
  });

  it("an absent effort or no entry keeps the request", () => {
    assert.deepEqual(resolveProviderEffort({}, "high", true), { effort: "high" });
    assert.deepEqual(resolveProviderEffort(undefined, "high", true), { effort: "high" });
    assert.deepEqual(resolveProviderEffort(undefined, undefined, true), { effort: undefined });
  });
});

describe("sdkProviderEffortEntry", () => {
  const map = {
    sonnet: { model: "Corp-Model", effort: "low" as const },
    opus: { model: "corp-model", effort: "off" as const },
    haiku: { model: "corp-small" },
  };

  it("folds the same-gateway-model off rule into the routed entry", () => {
    assert.equal(sdkProviderEffortEntry(map, "sonnet")?.effort, "off");
    assert.equal(sdkProviderEffortEntry(map, "CORP-MODEL")?.effort, "off");
  });

  it("routes an alias, a gateway id and the default slot", () => {
    assert.equal(sdkProviderEffortEntry(map, "haiku")?.model, "corp-small");
    assert.equal(sdkProviderEffortEntry(map, "corp-small")?.effort, undefined);
    assert.equal(sdkProviderEffortEntry(map, undefined)?.model, "Corp-Model");
    assert.equal(sdkProviderEffortEntry(map, "inherit")?.model, "Corp-Model");
  });

  it("is undefined for no map or an unmapped model", () => {
    assert.equal(sdkProviderEffortEntry(undefined, "sonnet"), undefined);
    assert.equal(sdkProviderEffortEntry(map, "fable"), undefined);
  });
});

describe("providerEffortNoticeText", () => {
  it("names the model, the mapped value and what it replaced", () => {
    assert.equal(providerEffortNoticeText("corp-model", { kind: "off", requested: "high" }),
      'provider model "corp-model" is mapped with effort off: no reasoning effort sent (requested high)');
    assert.equal(providerEffortNoticeText("corp-model", { kind: "mapped", requested: "medium", mapped: "low" }),
      'provider model "corp-model" maps effort low: it replaces medium (uzi default)');
    assert.equal(providerEffortNoticeText("corp-model", { kind: "mapped", requested: undefined, mapped: "low" }),
      'provider model "corp-model" maps effort low: it replaces the engine default');
  });
});
