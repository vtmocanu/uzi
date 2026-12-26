// Issue #5283: executes the fail-closed TMPDIR recipe exactly as RUN_SCRATCH_GUIDANCE
// ships it (taken from the rendered prompt, never a hand-copied string), so a drift in
// the prompt text reddens this test. Allocation failure must keep the command from
// starting; on success a child must see the allocated absolute TMPDIR.
import { describe, it, type TestContext } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { isAbsolute, join } from "node:path";
import { LEAD_GUARDRAIL_APPEND, SUBAGENT_SAFETY_APPEND } from "../src/prompt.js";

const ALLOC_PREFIX = "`d=$(mktemp -d ";
const RUN_LINE = "`TMPDIR=\"$d\" <command>`";

function extractRecipe(text: string): { alloc: string; run: string } {
  const lines = text.split("\n");
  const allocs = lines.filter((l) => l.startsWith(ALLOC_PREFIX));
  const runs = lines.filter((l) => l === RUN_LINE);
  assert.equal(allocs.length, 1, "exactly one allocation line");
  assert.equal(runs.length, 1, "exactly one run line");
  const unquote = (l: string): string => {
    assert.ok(l.startsWith("`") && l.endsWith("`"), `recipe line is one code span: ${l}`);
    return l.slice(1, -1);
  };
  return { alloc: unquote(allocs[0]!), run: unquote(runs[0]!) };
}

/** A fresh mock checkout root, removed after the test even when an assertion fails. */
function mockCheckout(t: TestContext): string {
  const root = mkdtempSync(join(tmpdir(), "tmpdir-recipe-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return root;
}

/**
 * Runs the recipe with `<command>` replaced by a literal probe. Fixture paths travel as
 * positional arguments ("$1", "$2"), never spliced into shell source, so a TMPDIR path
 * holding a quote or a `$&`-style replacement token cannot change what the shell parses.
 */
function runRecipe(text: string, cwd: string, command: string, args: string[]): number | null {
  const { alloc, run } = extractRecipe(text);
  assert.ok(run.includes("<command>"));
  const script = `${alloc}\n${run.replace("<command>", () => command)}\n`;
  const r = spawnSync("/bin/sh", ["-c", script, "sh", ...args], {
    cwd,
    env: { ...process.env, PWD: cwd },
    encoding: "utf8",
  });
  return r.status;
}

const sources = [
  ["lead guardrail append", LEAD_GUARDRAIL_APPEND],
  ["subagent safety append", SUBAGENT_SAFETY_APPEND],
] as const;

describe("scratch TMPDIR recipe executes fail-closed (#5283)", () => {
  for (const [label, text] of sources) {
    it(`${label}: a missing .uzi/scratch keeps the command from starting`, (t) => {
      const root = mockCheckout(t);
      const marker = join(root, "launched");
      const status = runRecipe(text, root, `touch "$1"`, [marker]);
      assert.equal(status, 1, "the recipe must exit 1 when allocation fails");
      assert.equal(existsSync(marker), false, "the command must not start");
    });

    it(`${label}: a .uzi/scratch regular file keeps the command from starting`, (t) => {
      const root = mockCheckout(t);
      mkdirSync(join(root, ".uzi"));
      writeFileSync(join(root, ".uzi", "scratch"), "not a directory\n");
      const marker = join(root, "launched");
      const status = runRecipe(text, root, `touch "$1"`, [marker]);
      assert.equal(status, 1, "the recipe must exit 1 when allocation fails");
      assert.equal(existsSync(marker), false, "the command must not start");
    });

    it(`${label}: on success a child sees the allocated absolute TMPDIR, even after cd`, (t) => {
      const root = mockCheckout(t);
      mkdirSync(join(root, ".uzi", "scratch"), { recursive: true });
      const seen = join(root, "seen-tmpdir");
      const made = join(root, "made-file");
      const status = runRecipe(
        text,
        root,
        `sh -c 'printf "%s" "$TMPDIR" > "$1"; cd / && mktemp > "$2"' sh "$1" "$2"`,
        [seen, made],
      );
      assert.equal(status, 0, "the recipe must succeed when scratch exists");
      const dir = readFileSync(seen, "utf8");
      assert.ok(isAbsolute(dir), `TMPDIR must be absolute: ${dir}`);
      assert.ok(dir.startsWith(join(root, ".uzi", "scratch", "tmp.")), `TMPDIR must sit under scratch: ${dir}`);
      assert.ok(statSync(dir).isDirectory(), "the allocated TMPDIR must be a directory");
      assert.notEqual(dir, process.env.TMPDIR, "the child must not see the parent's TMPDIR");
      const file = readFileSync(made, "utf8").trim();
      assert.ok(file.startsWith(`${dir}/`), `a bare mktemp after cd must land in TMPDIR: ${file}`);
      assert.equal(readdirSync(dir).length, 1, "exactly the child's temp file");
    });
  }
});
