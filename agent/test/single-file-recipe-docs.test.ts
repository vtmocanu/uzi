// The documented single-file agent test recipe must carry the same preload and timeout the
// launcher (test/run-unit-tests.ts) passes to every file. A file that imports none of the
// hermetic modules otherwise sees the host's live process table under the recipe, and can
// reach a different verdict than the gate.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

const PRELOAD = "--import ./test/setup/hermetic-proc.ts";
const TIMEOUT = "--test-timeout=120000";

function read(relative: string): string {
  return readFileSync(fileURLToPath(new URL(relative, import.meta.url)), "utf8");
}

function recipeLines(text: string): string[] {
  return text.split("\n").filter((line) =>
    line.includes("cd agent &&") && line.includes("node --import tsx") && / --test\b/.test(line));
}

describe("documented single-file agent test recipe", () => {
  it("the launcher still passes the hermetic preload and the timeout", () => {
    const launcher = read("./run-unit-tests.ts");
    assert.ok(launcher.includes('"./test/setup/hermetic-proc.ts"'), "run-unit-tests.ts lost the hermetic-proc preload");
    assert.ok(launcher.includes(`"${TIMEOUT}"`), "run-unit-tests.ts lost the test timeout");
  });

  for (const doc of ["../../AGENTS.md", "../../.claude/rules/agent.md"]) {
    it(`${doc.slice(6)} carries both flags on every recipe line`, () => {
      const lines = recipeLines(read(doc));
      assert.ok(lines.length > 0, `no single-file recipe found in ${doc}`);
      for (const line of lines) {
        // Only the command counts: a flag that survives only in the trailing shell comment is not passed.
        const command = line.split(/\s#/)[0]!;
        assert.ok(command.includes(PRELOAD), `recipe command lacks ${PRELOAD}: ${line}`);
        assert.ok(command.includes(TIMEOUT), `recipe command lacks ${TIMEOUT}: ${line}`);
      }
    });
  }
});
