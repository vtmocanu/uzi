// Issue #5115 (O1): the agent copy of the Codex built-in effort-slug matcher, pinned against the
// shared capture fixtures/provider-effort-wire/codex-builtin-slugs.json.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import {
  CODEX_BUILTIN_EFFORT_SLUGS,
  CODEX_BUILTIN_EFFORT_SLUGS_RUNTIME,
  codexBuiltinEffortSlug,
} from "../src/codex/builtin-effort-slugs.js";

const RECAPTURE = "re-capture fixtures/provider-effort-wire/codex-builtin-slugs.json against the new runtime "
  + "(e2e/codex-m4 live enumeration) and update both the Go (providers.CodexBuiltinEffortSlugs) and the agent "
  + "(src/codex/builtin-effort-slugs.ts) sets";

interface Fixture {
  codex_version: string;
  match: string;
  slugs: string[];
  observed: Array<{ name: string; effort_injected: boolean }>;
}

const fixture = JSON.parse(readFileSync(fileURLToPath(new URL("../../fixtures/provider-effort-wire/codex-builtin-slugs.json", import.meta.url)), "utf8")) as Fixture;

describe("Codex built-in effort slug matcher", () => {
  it("the module constants equal the fixture", () => {
    assert.equal(CODEX_BUILTIN_EFFORT_SLUGS_RUNTIME, fixture.codex_version, RECAPTURE);
    assert.deepEqual([...CODEX_BUILTIN_EFFORT_SLUGS], fixture.slugs, RECAPTURE);
  });

  it("the pinned runtime in codex-package.lock is the runtime the slug set was captured with", () => {
    const lock = readFileSync(fileURLToPath(new URL("../codex/codex-package.lock", import.meta.url)), "utf8");
    const match = /^CODEX_VERSION=(\S+)$/m.exec(lock);
    assert.ok(match, "codex-package.lock has a CODEX_VERSION line");
    assert.equal(match[1], CODEX_BUILTIN_EFFORT_SLUGS_RUNTIME, `the Codex runtime pin changed: ${RECAPTURE}`);
  });

  it("matches every observed name the runtime gave a default effort", () => {
    const injected = fixture.observed.filter(o => o.effort_injected);
    assert.ok(injected.length > 0);
    const missed = injected.filter(o => codexBuiltinEffortSlug(o.name) === undefined).map(o => JSON.stringify(o.name));
    assert.deepEqual(missed.slice(0, 5), []);
  });

  it("does not match the controls", () => {
    for (const name of ["gw-model-a", "custom-model", "gpt", "gpt-5", "gpt-6", "corp-gpt-6-astra", ""]) {
      assert.equal(codexBuiltinEffortSlug(name), undefined, JSON.stringify(name));
    }
    for (const o of fixture.observed.filter(o => !o.effort_injected && /^(gw-model-a|custom-model)$/.test(o.name))) {
      assert.equal(codexBuiltinEffortSlug(o.name), undefined, o.name);
    }
  });

  it("is conservative: case-insensitive, whole name or any segment after a slash; returns the matched slug", () => {
    const cases: Array<[string, string]> = [
      ["GPT-6-ASTRA", "gpt-6-astra"], ["Gpt-5.5", "gpt-5.5"], ["gpt-5.5-mini", "gpt-5.5"],
      ["corp/openai/gpt-6-astra", "gpt-6-astra"], ["x/y/z/gpt-5.5", "gpt-5.5"], ["Corp/GPT-6-astra", "gpt-6-astra"],
    ];
    for (const [name, slug] of cases) {
      assert.equal(codexBuiltinEffortSlug(name), slug, name);
    }
  });
});
