import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  GITLEAKS_DEFAULT_RULE_IDS,
  GITLEAKS_MODULE_SUM,
  GITLEAKS_RULE_IDS_SHA256,
  GITLEAKS_RULE_IDS_VERSION,
} from "../src/gitleaks-rule-ids.js";
import { isValidRuleId } from "../src/secret-finding-render.js";

// issue #4918: agent/src/gitleaks-rule-ids.ts is GENERATED (scripts/gen-gitleaks-rule-ids.sh) from the
// pinned gitleaks release. Hermetic: no network, no gitleaks binary. This test is what makes a pin bump
// (Renovate moves the two agent Dockerfiles and Taskfile.yml GITLEAKS_VERSION) fail until the list is regenerated.

const here = path.dirname(fileURLToPath(import.meta.url));
const read = (rel: string): string => fs.readFileSync(path.resolve(here, rel), "utf8");

/** The one capture group of `re` over `text`; throws unless the pin appears exactly once. */
function singlePin(text: string, re: RegExp, label: string): string {
  const flags = re.flags.includes("g") ? re.flags : `${re.flags}g`;
  const found = [...text.matchAll(new RegExp(re.source, flags))].map((m) => m[1]!);
  assert.equal(found.length, 1, `${label} must declare the gitleaks pin exactly once (found ${found.length})`);
  return found[0]!;
}

describe("gitleaks default rule ids", () => {
  const ids = [...GITLEAKS_DEFAULT_RULE_IDS];

  it("is sorted bytewise, with no duplicate line in the generated source", () => {
    assert.deepEqual(ids, [...ids].sort(), "ids are in C-locale (ASCII) order");
    const source = read("../src/gitleaks-rule-ids.ts");
    const lines = [...source.matchAll(/^ {2}"([^"\n]+)",$/gm)].map((m) => m[1]);
    assert.equal(lines.length, ids.length, "every id is its own line and none repeats");
  });

  it("holds 222 ids, each within the rule id grammar, including generic-api-key", () => {
    assert.equal(GITLEAKS_DEFAULT_RULE_IDS.size, 222);
    assert.ok(GITLEAKS_DEFAULT_RULE_IDS.has("generic-api-key"));
    const bad = ids.find((id) => !isValidRuleId(id));
    assert.equal(bad, undefined, `first id outside the grammar: ${bad}`);
  });

  it("does not hold the worker's exact-value rule ids or an arbitrary id", () => {
    for (const id of ["uzi-run-env", "uzi-provider-key", "not-a-gitleaks-rule"]) {
      assert.equal(GITLEAKS_DEFAULT_RULE_IDS.has(id), false, id);
    }
  });

  it("hashes (sorted ids, LF-joined, trailing LF) to the recorded digest", () => {
    const digest = createHash("sha256").update(ids.join("\n") + "\n").digest("hex");
    assert.equal(digest, GITLEAKS_RULE_IDS_SHA256);
    // Non-vacuous: dropping one id changes the digest.
    const dropped = createHash("sha256").update(ids.slice(1).join("\n") + "\n").digest("hex");
    assert.notEqual(dropped, GITLEAKS_RULE_IDS_SHA256);
  });

  it("records the release and module sum the ids were read from", () => {
    assert.match(GITLEAKS_RULE_IDS_VERSION, /^v\d+\.\d+\.\d+$/);
    assert.match(GITLEAKS_MODULE_SUM, /^h1:[A-Za-z0-9+/]{43}=$/);
  });
});

describe("gitleaks pin parity", () => {
  const dockerPin = /gitleaks\/v8@(v\d+\.\d+\.\d+)/;
  const taskPin = /^\s*GITLEAKS_VERSION:\s*"(v[^"]+)"/m;

  it("the base worker image installs the vendored release", () => {
    assert.equal(singlePin(read("../templates/base/Dockerfile"), dockerPin, "templates/base/Dockerfile"), GITLEAKS_RULE_IDS_VERSION);
  });

  it("the jvm worker image installs the vendored release", () => {
    assert.equal(singlePin(read("../templates/jvm/Dockerfile"), dockerPin, "templates/jvm/Dockerfile"), GITLEAKS_RULE_IDS_VERSION);
  });

  it("the repo gate's Taskfile.yml pin is the vendored release", () => {
    assert.equal(singlePin(read("../../Taskfile.yml"), taskPin, "Taskfile.yml"), GITLEAKS_RULE_IDS_VERSION);
  });

  it("the pin extractor refuses a file with no pin or two pins", () => {
    assert.throws(() => singlePin("RUN true\n", dockerPin, "none"), /exactly once \(found 0\)/);
    const two = "go install github.com/zricethezav/gitleaks/v8@v1.2.3\n# gitleaks/v8@v1.2.3\n";
    assert.throws(() => singlePin(two, dockerPin, "two"), /exactly once \(found 2\)/);
    assert.throws(() => singlePin('  GITLEAKS_VERSION: "v1.2.3"\n  GITLEAKS_VERSION: "v1.2.3"\n', taskPin, "two"), /found 2/);
  });
});
