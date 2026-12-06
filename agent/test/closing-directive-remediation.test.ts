import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import {
  CLOSING_FOLLOW_UP_MAX_SHAS,
  buildClosingDirectiveFollowUp,
  closingAttemptLine,
  closingExhaustedLine,
  closingHoldBudgetSpent,
  closingLiftedLine,
  closingUnreadLine,
  closingWithheldLine,
} from "../src/closing-directive-remediation.js";

const ENV = {
  ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_SYSTEM: "/dev/null", GIT_TERMINAL_PROMPT: "0",
  GIT_AUTHOR_NAME: "t", GIT_AUTHOR_EMAIL: "t@t", GIT_COMMITTER_NAME: "t", GIT_COMMITTER_EMAIL: "t@t", GIT_EDITOR: "true",
};

let dir: string;
beforeEach(() => { dir = fs.mkdtempSync(path.join(os.tmpdir(), "closing-recipe-")); });
afterEach(() => fs.rmSync(dir, { recursive: true, force: true }));

function git(...args: string[]): string {
  return execFileSync("git", ["-C", dir, "-c", "commit.gpgsign=false", ...args], { env: ENV, encoding: "utf8" }).trim();
}
function sh(script: string): { status: number | null; out: string } {
  const r = spawnSync("bash", ["-c", script], { cwd: dir, env: ENV, encoding: "utf8" });
  return { status: r.status, out: `${r.stdout}${r.stderr}` };
}
function commit(file: string, message: string): string {
  fs.writeFileSync(path.join(dir, file), `${file}\n`);
  git("add", file);
  git("commit", "-q", "-m", message);
  return git("rev-parse", "HEAD");
}
function init(): void { git("init", "-q", "-b", "main"); }

/** The command lines of a recipe: indented lines that are not commentary. */
function recipeLines(text: string): string[] {
  return text.split("\n").filter((l) => l.startsWith("  ") && !/^\s+([0-9a-f]{40}|and \d+ more)$/.test(l));
}

const SHA = (c: string) => c.repeat(40);

describe("follow-up text", () => {
  const base = { issueIid: 42, shape: "tip" as const, attempt: 1, maxAttempts: 2, phase: "mid-run" as const, branch: "agent/issue-42", tip: SHA("c") };

  it("lists full SHAs, never any message text, and says attempt k of 2", () => {
    const text = buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a"), SHA("b")] });
    assert.ok(text.includes(SHA("a")) && text.includes(SHA("b")));
    assert.ok(text.includes("#42"));
    assert.ok(text.includes("attempt 1 of 2"));
    assert.ok(text.includes("checkpoint withholding is lifted") && text.includes("refused at publication"));
  });

  it("lists at most 200 SHAs then 'and N more'", () => {
    const shas = Array.from({ length: 205 }, (_, i) => i.toString(16).padStart(40, "0"));
    const text = buildClosingDirectiveFollowUp({ ...base, shas });
    assert.strictEqual(CLOSING_FOLLOW_UP_MAX_SHAS, 200);
    assert.ok(text.includes(shas[0]!) && text.includes(shas[199]!));
    assert.ok(!text.includes(shas[200]!));
    assert.ok(text.includes("and 5 more"));
  });

  it("rejects an invalid SHA, an empty list, bad counters and a bad linear shape", () => {
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: ["abc"] }));
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [`${SHA("a").slice(1)}\n`] }));
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [] }));
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], issueIid: 0 }));
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], attempt: 3 }));
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], shape: "linear" }));
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], shape: "linear", base: SHA("b"), abbrevs: ["a;rm"] }));
  });

  it("differs by phase in its ending only", () => {
    const mid = buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")] });
    const done = buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], phase: "done" });
    assert.notStrictEqual(mid, done);
    assert.ok(done.includes("last chance") && !mid.includes("last chance"));
  });

  it("the linear recipe tells the lead to stash (never commit) pending changes and never to use --autostash", () => {
    const text = buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], shape: "linear", base: SHA("b"), abbrevs: ["aaaaaaa"] });
    assert.ok(/git stash push/.test(text) && /git stash pop/.test(text));
    assert.ok(/--untracked-files=no/.test(text));
    assert.ok(/Do not commit pending changes/.test(text));
    assert.ok(!/commit or stash/.test(text));
    assert.ok(/do not use `--autostash`/.test(text));
    assert.ok(!recipeLines(text).some((l) => l.includes("autostash")));
  });

  it("both recipes open with the branch and proven-tip precondition, before any rewrite command", () => {
    for (const shape of ["tip", "linear"] as const) {
      const text = buildClosingDirectiveFollowUp({
        ...base, shas: [SHA("a")], shape, ...(shape === "linear" ? { base: SHA("b"), abbrevs: ["aaaaaaa"] } : {}),
      });
      const cmds = recipeLines(text).map((l) => l.trim()).filter((l) => !l.startsWith("(if it fails"));
      assert.strictEqual(cmds[0], `test "$(git symbolic-ref --quiet --short HEAD)" = 'agent/issue-42'`, shape);
      assert.strictEqual(cmds[1], `test "$(git rev-parse HEAD)" = "${SHA("c")}"`, shape);
      assert.ok(text.indexOf("symbolic-ref") < text.indexOf(shape === "tip" ? "git commit --amend" : "git rebase -i"), shape);
    }
  });

  it("rejects a branch or tip that is not safe to render into a shell", () => {
    for (const branch of ["", "-x", "a b", "a'b", "a;rm", "a\nb", "a..b", "a/", "a.lock", "$(x)"]) {
      assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], branch }), /run branch/, branch);
    }
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], tip: "abc" }), /tip/);
    assert.throws(() => buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], tip: `${SHA("c")}\n` }), /tip/);
  });

  it("no builder output contains the word published, and feed lines carry only hex", () => {
    const shas = Array.from({ length: 8 }, (_, i) => i.toString(16).padStart(40, "e"));
    const texts = [
      buildClosingDirectiveFollowUp({ ...base, shas }),
      buildClosingDirectiveFollowUp({ ...base, shas, phase: "done" }),
      buildClosingDirectiveFollowUp({ ...base, shas: [SHA("a")], shape: "linear", base: SHA("b"), abbrevs: ["aaaaaaa"] }),
      closingWithheldLine(shas), closingLiftedLine(shas, "hold_budget"), closingUnreadLine(),
      closingAttemptLine(shas, 1, 2), closingExhaustedLine(shas, 2),
    ];
    for (const t of texts) assert.ok(!/published/i.test(t), t);
    assert.strictEqual(closingWithheldLine([SHA("a")]),
      `checkpoint publish withheld: closing_directive (1 commit(s) carry a closing directive for the source issue: ${"a".repeat(12)}); the lead will be asked to reword them`);
    assert.ok(closingWithheldLine(shas).includes("and 3 more"));
    assert.ok(closingLiftedLine([SHA("a")], "inherited").includes("no reword is possible (inherited)"));
    assert.throws(() => closingLiftedLine([SHA("a")], "bad reason; rm"));
    assert.throws(() => closingWithheldLine(["xyz"]));
  });
});

describe("closingHoldBudgetSpent", () => {
  it("is spent at 6 held publishes or 30 minutes, not before", () => {
    assert.strictEqual(closingHoldBudgetSpent({ heldPublishes: 0 }, 1e12), false);
    assert.strictEqual(closingHoldBudgetSpent({ heldPublishes: 5, heldSince: 1000 }, 1000), false);
    assert.strictEqual(closingHoldBudgetSpent({ heldPublishes: 6, heldSince: 1000 }, 1000), true);
    assert.strictEqual(closingHoldBudgetSpent({ heldPublishes: 1, heldSince: 0 }, 30 * 60_000 - 1), false);
    assert.strictEqual(closingHoldBudgetSpent({ heldPublishes: 1, heldSince: 0 }, 30 * 60_000), true);
  });
});

describe("rendered recipes in throwaway repos", () => {
  /** Run the rendered recipe commands, substituting the message placeholder for each reword. */
  function expand(text: string, message: string, stops: number): string[] {
    const lines = recipeLines(text).map((l) => l.trim()).filter((l) => !l.startsWith("(if it fails"));
    const amend = lines.findIndex((l) => l.startsWith("git commit --amend --only"));
    const out = lines.flatMap((l, i) => {
      if (lines[amend + 1] === "git rebase --continue" && (i === amend || i === amend + 1)) return [];
      return [l];
    });
    if (lines[amend + 1] === "git rebase --continue") {
      const pairs = Array.from({ length: stops }, () => [lines[amend]!, lines[amend + 1]!]).flat();
      out.splice(amend, 0, ...pairs);
    }
    return out.map((l) => l.replace("<new message>", message));
  }
  function runRecipe(text: string, message: string, stops = 1): { status: number | null; out: string } {
    return sh(["set -e", ...expand(text, message, stops)].join("\n"));
  }

  /** The recipe body in one shell, then its final restore line in a SEPARATE shell: the restore must not need any shell variable. */
  function runSplitRestore(text: string, message: string, stops: number): { status: number | null; out: string } {
    const lines = expand(text, message, stops);
    const body = sh(["set -e", ...lines.slice(0, -1)].join("\n"));
    if (body.status !== 0) return body;
    const restore = sh(["set -e", lines[lines.length - 1]!].join("\n"));
    return { status: restore.status, out: body.out + restore.out };
  }

  it("tip-only: rewords HEAD, keeps a staged change staged, tree and parent unchanged", () => {
    init();
    commit("a.txt", "base");
    const tipSha = commit("b.txt", "tip\n\nCloses #5");
    fs.writeFileSync(path.join(dir, "staged.txt"), "staged\n");
    git("add", "staged.txt");
    const text = buildClosingDirectiveFollowUp({ shas: [tipSha], issueIid: 5, shape: "tip", attempt: 1, maxAttempts: 2, phase: "mid-run", branch: "main", tip: tipSha });
    const r = runRecipe(text, "tip\n\nRefs #5");
    assert.strictEqual(r.status, 0, r.out);
    assert.notStrictEqual(git("rev-parse", "HEAD"), tipSha);
    assert.strictEqual(git("log", "-1", "--format=%B").trim(), "tip\n\nRefs #5");
    assert.strictEqual(git("rev-parse", "HEAD^{tree}"), git("rev-parse", `${tipSha}^{tree}`));
    assert.strictEqual(git("rev-parse", "HEAD^"), git("rev-parse", `${tipSha}^`));
    assert.strictEqual(git("diff", "--cached", "--name-only"), "staged.txt");
  });

  function threeCommitRepo(): { base: string; hits: string[]; shas: string[] } {
    init();
    const base = commit("base.txt", "base");
    const c1 = commit("1.txt", "one\n\nCloses #5");
    const c2 = commit("2.txt", "two");
    const c3 = commit("3.txt", "three\n\nFixes #5");
    const c4 = commit("4.txt", "four");
    return { base, hits: [c1, c3], shas: [c1, c2, c3, c4] };
  }
  const linearText = (base: string, hits: string[]) => buildClosingDirectiveFollowUp({
    shas: hits, issueIid: 5, shape: "linear", base,
    abbrevs: hits.map((h) => git("rev-parse", "--short", h)), attempt: 1, maxAttempts: 2, phase: "mid-run",
    branch: "main", tip: git("rev-parse", "HEAD"),
  });

  it("linear: rewords two non-tip commits and all four verify checks pass", () => {
    const { base, hits } = threeCommitRepo();
    const old = git("rev-parse", "HEAD");
    const r = runRecipe(linearText(base, hits), "reworded\n\nRefs #5", 2);
    assert.strictEqual(r.status, 0, r.out);
    assert.notStrictEqual(git("rev-parse", "HEAD"), old);
    const msgs = git("log", "--reverse", "--format=%s", `${base}..HEAD`).split("\n");
    assert.deepStrictEqual(msgs, ["reworded", "two", "reworded", "four"]);
    assert.ok(!git("log", "--format=%B", `${base}..HEAD`).includes("Closes"));
    assert.strictEqual(git("log", "--reverse", "--format=%T", `${base}..HEAD`), git("log", "--reverse", "--format=%T", `${base}..${old}`));
  });

  it("linear: a staged change is stashed by the recipe itself, the rebase succeeds and the stash pops back", () => {
    const { base, hits } = threeCommitRepo();
    fs.writeFileSync(path.join(dir, "staged.txt"), "staged\n");
    git("add", "staged.txt");
    const r = runSplitRestore(linearText(base, hits), "reworded\n\nRefs #5", 2);
    assert.strictEqual(r.status, 0, r.out);
    assert.ok(!git("log", "--format=%B", `${base}..HEAD`).includes("Closes"));
    assert.strictEqual(git("diff", "--cached", "--name-only"), "staged.txt");
    assert.strictEqual(git("stash", "list"), "");
  });

  it("linear: an untracked-only file pushes no stash and the recipe works", () => {
    const { base, hits } = threeCommitRepo();
    fs.writeFileSync(path.join(dir, "untracked.txt"), "u\n");
    const r = runSplitRestore(linearText(base, hits), "reworded\n\nRefs #5", 2);
    assert.strictEqual(r.status, 0, r.out);
    assert.ok(!git("log", "--format=%B", `${base}..HEAD`).includes("Closes"));
    assert.strictEqual(git("stash", "list"), "");
    assert.ok(fs.existsSync(path.join(dir, "untracked.txt")));
  });

  /** The failure paths: stash pushed, then the documented restore (`reset --keep` or `rebase --abort`), then the final pop line. */
  function failurePath(restore: "reset" | "abort"): { out: string; old: string } {
    const { base, hits } = threeCommitRepo();
    fs.writeFileSync(path.join(dir, "staged.txt"), "staged\n");
    git("add", "staged.txt");
    const old = git("rev-parse", "HEAD");
    const lines = expand(linearText(base, hits), "reworded", 2);
    const popLine = lines[lines.length - 1]!;
    assert.ok(popLine.includes("git stash pop"), popLine);
    const rebaseAt = lines.findIndex((l) => l.startsWith("GIT_SEQUENCE_EDITOR"));
    const script = restore === "abort"
      ? ["set -e", ...lines.slice(0, rebaseAt + 1), "git rebase --abort"]
      : ["set -e", ...lines.slice(0, lines.findIndex((l) => l.startsWith("test -z"))), "git commit -q --allow-empty -m padding",
         "git reset --keep \"$old\""];
    const r = sh(script.join("\n"));
    assert.strictEqual(r.status, 0, r.out);
    // The restore line runs in its own shell: no variable from the recipe body is available to it.
    const r2 = sh(["set -e", popLine, 'echo "head=$(git rev-parse HEAD)"'].join("\n"));
    assert.strictEqual(r2.status, 0, r2.out);
    return { out: r2.out, old };
  }
  for (const restore of ["reset", "abort"] as const) {
    it(`linear: the stash is popped after ${restore === "reset" ? "git reset --keep" : "git rebase --abort"}`, () => {
      const { out, old } = failurePath(restore);
      assert.ok(out.includes(`head=${old}`), out);
      assert.strictEqual(git("diff", "--cached", "--name-only"), "staged.txt");
      assert.strictEqual(git("stash", "list"), "");
    });
  }

  it("precondition: a wrong branch or a moved HEAD stops both recipes before anything is rewritten", () => {
    for (const shape of ["tip", "linear"] as const) {
      for (const how of ["branch", "moved"] as const) {
        fs.rmSync(dir, { recursive: true, force: true });
        dir = fs.mkdtempSync(path.join(os.tmpdir(), "closing-recipe-"));
        const { base, hits } = threeCommitRepo();
        const text = shape === "linear" ? linearText(base, hits) : buildClosingDirectiveFollowUp({
          shas: [git("rev-parse", "HEAD")], issueIid: 5, shape: "tip", attempt: 1, maxAttempts: 2, phase: "mid-run",
          branch: "main", tip: git("rev-parse", "HEAD"),
        });
        if (how === "branch") git("switch", "-q", "-c", "other");
        else commit("extra.txt", "moved on");
        const head = git("rev-parse", "HEAD");
        const messages = git("log", "--format=%B", `${base}..HEAD`);
        const r = runRecipe(text, "reworded\n\nRefs #5", 2);
        assert.notStrictEqual(r.status, 0, `${shape}/${how}: ${r.out}`);
        assert.strictEqual(git("rev-parse", "HEAD"), head, `${shape}/${how}: HEAD unchanged`);
        assert.strictEqual(git("log", "--format=%B", `${base}..HEAD`), messages, `${shape}/${how}: messages unchanged`);
        assert.ok(!fs.existsSync(path.join(dir, ".git", "rebase-merge")), `${shape}/${how}: no rebase started`);
      }
    }
  });

  /** Apply `mutate` between the rebase and the verify lines of the recipe. */
  function runWithMutation(text: string, mutate: string): { status: number | null; out: string } {
    const lines = expand(text, "reworded", 2);
    const at = lines.findIndex((l) => l.startsWith("test -z"));
    return sh(["set -e", ...lines.slice(0, at), mutate, ...lines.slice(at)].join("\n"));
  }

  it("linear: a dropped, an edited and a re-based commit each fail verification", () => {
    const mutations = (base: string): string[] => [
      "git reset -q --hard HEAD~1", // a commit dropped
      "echo extra > extra.txt; git add extra.txt; git commit -q --amend --no-edit", // a commit edited
      `x=$(git commit-tree -m x -p ${base} ${base}^{tree}); git rebase -q --onto $x ${base}`, // re-based onto another base
    ];
    fs.rmSync(dir, { recursive: true, force: true });
    const made: string[] = [];
    for (let i = 0; i < 3; i++) {
      dir = fs.mkdtempSync(path.join(os.tmpdir(), "closing-recipe-"));
      made.push(dir);
      const { base, hits } = threeCommitRepo();
      const mutate = mutations(base)[i]!;
      const r = runWithMutation(linearText(base, hits), mutate);
      assert.notStrictEqual(r.status, 0, `${mutate}: ${r.out}`);
    }
    for (const d of made.slice(0, -1)) fs.rmSync(d, { recursive: true, force: true });
  });

  it("linear: `git reset --keep \"$old\"` restores the original commits after a failed check", () => {
    const { base, hits } = threeCommitRepo();
    const old = git("rev-parse", "HEAD");
    const r = runWithMutation(linearText(base, hits), "git commit -q --allow-empty -m padding");
    assert.notStrictEqual(r.status, 0, r.out);
    assert.strictEqual(sh(`old=${old}; git reset --keep "$old" && git rev-parse HEAD`).out.trim(), old);
  });
});
