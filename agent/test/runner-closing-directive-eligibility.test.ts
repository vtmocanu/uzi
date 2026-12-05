// issue #5042 — when a reword turn is possible, and every way it is not (each lifts the withholding with one
// diagnostic and lets the routine publish proceed). Real runner, real git.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { CheckpointSoftDeadlineError } from "../src/git.js";
import { api, git, installHarness } from "./runner-harness.js";
import {
  CLOSING, ENV, IDENT, REFS, amend, commitMsg, gitIn, lines, scenario, type Scene,
} from "./runner-closing-directive-fixture.js";

installHarness();

const LIFTED = /checkpoint withholding lifted/;

/** Run the recipe's rebase line from a linear follow-up, then reword every stop, like a lead would. */
function runLinearRecipe(tree: string, followUp: string, msg: string): void {
  const line = followUp.split("\n").find((l) => l.trimStart().startsWith("GIT_SEQUENCE_EDITOR="));
  assert.ok(line, "the follow-up carries the rebase recipe");
  const env = { ...ENV, GIT_EDITOR: "true", GIT_COMMITTER_NAME: "t", GIT_COMMITTER_EMAIL: "t@t", GIT_AUTHOR_NAME: "t", GIT_AUTHOR_EMAIL: "t@t" };
  const sh = (cmd: string): void => { execFileSync("sh", ["-c", cmd], { cwd: tree, env, stdio: "pipe" }); };
  sh(line.trim());
  for (let i = 0; i < 20; i++) {
    const dir = execFileSync("git", ["-C", tree, "rev-parse", "--git-path", "rebase-merge"], { env, encoding: "utf8" }).trim();
    const inRebase = (() => { try { execFileSync("test", ["-d", dir.startsWith("/") ? dir : `${tree}/${dir}`]); return true; } catch { return false; } })();
    if (!inRebase) return;
    sh(`git ${IDENT.join(" ")} commit -q --amend --only -m '${msg.replace(/'/g, "")}'`);
    sh("git rebase --continue");
  }
  assert.fail("the rebase did not finish");
}

describe("rewrite range and eligibility (#5042)", () => {
  it("T4: a tip amend ends the hold, the checkpoint uploads, and the non-closing publication guard no longer refuses", async () => {
    const res = await scenario({ claim: { config: { non_closing: { reason: "Human acceptance pending" } } } }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      const turn = await s.done();
      assert.equal(turn.action, "remediate");
      const fixed = amend(s.ctx.worktreePath, REFS(s.iid));
      assert.equal((await s.done()).action, "proceed");
      s.elapse();
      await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      assert.deepEqual(s.uploads, [fixed]);
    });
    // The harness forge does not complete a publication here, so only the refusal itself is asserted absent;
    // a completed delivery needs the publication fixture of runner-closing-commit-refusal.test.ts.
    const failed = api.states.find((st) => st.runId === res.runId && st.body.status === "failed")?.body;
    assert.doesNotMatch(String(failed?.failure_reason ?? ""), /non-closing delivery refused: commit message/);
  });

  it("T4 control: reword turns ignored leave the publication-time refusal of a non-closing delivery unchanged", async () => {
    const res = await scenario({ claim: { config: { non_closing: { reason: "Human acceptance pending" } } } }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      assert.equal((await s.done()).action, "remediate");
      assert.equal((await s.done()).action, "remediate");
      assert.equal((await s.done()).action, "proceed", "exhausted: no third turn");
    });
    const failed = api.states.find((st) => st.runId === res.runId && st.body.status === "failed")?.body;
    assert.equal(res.status, "failed");
    assert.match(String(failed?.failure_reason), /non-closing delivery refused: commit message\(s\) close issue/);
  });

  it("T4b: a flagged non-tip commit with a clean descendant is reworded with the linear recipe and then uploads", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      const base = gitIn(tree, ["rev-parse", "HEAD"]);
      const flagged = commitMsg(tree, "a.txt", CLOSING(s.iid));
      const clean = commitMsg(tree, "b.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      const turn = await s.midRun();
      assert.equal(turn.action, "remediate");
      assert.ok(turn.followUp!.includes(flagged));
      assert.ok(!turn.followUp!.includes(clean.slice(0, 40) + "\n"), "only the flagged commit is listed");
      assert.ok(turn.followUp!.includes(base), "the recipe starts from the base");
      const treesBefore = gitIn(tree, ["log", "--reverse", "--format=%T", `${base}..HEAD`]);
      runLinearRecipe(tree, turn.followUp!, REFS(s.iid));
      assert.equal(gitIn(tree, ["log", "--reverse", "--format=%T", `${base}..HEAD`]), treesBefore, "messages only");
      const tip = gitIn(tree, ["rev-parse", "HEAD"]);
      assert.notEqual(tip, clean);
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [tip]);
    });
  });

  it("T10: a hit reachable from another ref (another run, origin) is lifted as uploaded, with a diagnostic", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const flagged = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      const clean = commitMsg(s.ctx.worktreePath, "b.txt", REFS(s.iid));
      // A ref of another run reaches a clean DESCENDANT of the flagged commit: the whole range is published.
      gitIn(s.f.barePath, ["fetch", "-q", s.ctx.worktreePath, `${clean}:refs/uzi-checkpoints/other-run`]);
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [clean]);
      const feed = await s.feed();
      assert.match(lines(feed, LIFTED).join("\n"), /\(uploaded\)/, JSON.stringify(feed));
      assert.ok(feed.join("\n").includes(flagged.slice(0, 12)));
    });
  });

  it("T19: an unresolvable uploaded tip, or an overflowed upload record, proves nothing: no turn", async () => {
    await scenario({ tickRig: true }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.f.closingDirective.uploadedTips.push("0".repeat(40));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.match((await s.feed()).join("\n"), /\(uploaded\)/);
    });
    await scenario({ tickRig: true }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.f.closingDirective.uploadOverflow = true;
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.match((await s.feed()).join("\n"), /\(unverifiable\)/);
    });
  });

  it("T10/T19 (upload record): a clean descendant the run itself uploaded makes a later rewrite range that contains it ineligible, with no ref made by the test", async () => {
    const sinkUpload = (s: Scene) => (s.r as unknown as {
      captureRecoveryRestorePoint: (c: unknown, f: unknown, l: unknown, site: string) => Promise<{ published: boolean }>;
    }).captureRecoveryRestorePoint(s.claim, s.f, (s.f as unknown as { runLog: unknown }).runLog, "recovery_capture");
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      const base = gitIn(tree, ["rev-parse", "HEAD"]);
      const flagged = commitMsg(tree, "a.txt", CLOSING(s.iid));
      const clean = commitMsg(tree, "b.txt", REFS(s.iid));
      // The run uploads the clean descendant through a sink (a sink is never held): the real upload record.
      assert.equal((await sinkUpload(s)).published, true);
      assert.deepEqual(s.uploads, [clean]);
      assert.ok(s.f.closingDirective.uploadedTips.includes(clean), "the confirmed upload landed in uploadedTips");
      // The branch moves elsewhere and uploads a different tip, so the floor no longer covers the first range.
      gitIn(tree, ["reset", "-q", "--hard", base]);
      const other = commitMsg(tree, "c.txt", REFS(s.iid));
      assert.equal((await sinkUpload(s)).published, true);
      assert.equal(s.uploads.at(-1), other);
      // The lead returns to the uploaded work and adds a commit: the closing commit is a hit again, and its
      // rewrite range (flagged, clean, new) contains the uploaded clean commit.
      gitIn(tree, ["reset", "-q", "--hard", clean]);
      const next = commitMsg(tree, "d.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published", "no hold: the range is not provably unpublished");
      assert.equal(s.uploads.at(-1), next);
      const feed = await s.feed();
      assert.match(lines(feed, LIFTED).join("\n"), /\(uploaded\)/, JSON.stringify(feed));
      assert.ok(feed.join("\n").includes(flagged.slice(0, 12)));
      assert.deepEqual(lines(feed, /checkpoint publish withheld/), []);
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal(s.f.closingDirective.attempts, 0, "no reword turn was offered");
    });
  });

  it("T7/T11: a closing commit the clone already had at hand-off is never flagged or reworded in the next flight", async () => {
    // Run 1 commits a closing message; its routine publish is withheld, so the commit lives only in the worker's
    // bare and in the branch run 1's finalize pushes. Run 2 resumes the same branch.
    let carried = "";
    const first = await scenario({}, async (s) => {
      carried = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      await s.routine();
    });
    assert.equal(first.status, "completed");
    await scenario({ iid: first.iid, tickRig: true }, async (s) => {
      assert.equal(gitIn(s.ctx.worktreePath, ["merge-base", "--is-ancestor", carried, "HEAD"]), "", "the commit is part of the resumed branch");
      assert.equal(s.f.closingDirective.snapshot?.has(carried), true, "the hand-off snapshot holds the recovered commit");
      const fresh = commitMsg(s.ctx.worktreePath, "b.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.equal(s.uploads.at(-1), fresh);
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal((await s.done()).action, "proceed");
      assert.equal(s.f.closingDirective.attempts, 0);
      assert.deepEqual(lines(await s.feed(), /closing_directive|reword requested/), []);
    });
  });

  it("T7b: a closing commit that sat in the clone's object store at hand-off, on no ref, and is resurrected later is inherited", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      const head = gitIn(tree, ["rev-parse", "HEAD"]);
      // The commit exists only as a dangling object when the hand-off snapshot is taken: on no floor and no bare ref.
      const dangling = commitMsg(tree, "a.txt", CLOSING(s.iid));
      gitIn(tree, ["reset", "-q", "--hard", head]);
      const snapshot = await git.commitObjectSnapshot(tree);
      assert.ok(snapshot?.has(dangling), "the snapshot holds the dangling commit");
      s.f.closingDirective.snapshot = snapshot!;
      gitIn(tree, ["update-ref", "HEAD", dangling]);
      gitIn(tree, ["reset", "-q", "--hard", "HEAD"]);
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [dangling]);
      const feed = await s.feed();
      assert.match(lines(feed, LIFTED).join("\n"), /\(inherited\)/, JSON.stringify(feed));
      assert.deepEqual(lines(feed, /withheld/), []);
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal(s.f.closingDirective.attempts, 0);
    });
  });

  it("T7c: a new flagged commit whose rewrite range holds a pre-existing clean commit is inherited too", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      commitMsg(tree, "a.txt", CLOSING(s.iid));
      const clean = commitMsg(tree, "b.txt", REFS(s.iid));
      // Only the clean descendant (a member of the rewrite range, not a hit) pre-dates the hand-off.
      s.f.closingDirective.snapshot = { has: (sha: string) => sha === clean };
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [clean]);
      assert.match(lines(await s.feed(), LIFTED).join("\n"), /\(inherited\)/);
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal(s.f.closingDirective.attempts, 0);
    });
  });

  it("T8: a local-only bridge floor that contains the commit means the finalize bridge would re-add it: lifted as bridge_retained", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const flagged = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      // A bridge checkpoint floor that was never published (the state bridgeBareTrackingRefIfDivergent leaves);
      // set directly because the divergent-tip flow pins the old head instead of bridging in this harness.
      s.f.checkpointFloor = flagged;
      s.elapse();
      assert.equal(await s.tick(), "published");
      const feed = await s.feed();
      assert.match(lines(feed, LIFTED).join("\n"), /\(bridge_retained\)/, JSON.stringify(feed));
      assert.ok(feed.join("\n").includes(flagged.slice(0, 12)));
    });
  });

  it("T17: a hold leaves the time gate alone: the very next tick judges the reworded commit and publishes", async () => {
    await scenario({ tickRig: true }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.equal(await s.tick(), "closing_directive_pending", "not time_gate_closed: the hold did not spend the gate");
      const fixed = amend(s.ctx.worktreePath, REFS(s.iid));
      assert.equal(await s.tick(), "published", "no further interval is needed once the commit is reworded");
      assert.deepEqual(s.uploads, [fixed]);
    });
  });
});

describe("precedence, errors and sinks (#5042)", () => {
  it("T12: the secret hold wins at the hold site, with no closing line", async () => {
    await scenario({}, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.f.secretRemediation = { attempts: 0, flaggedCommits: [sha] };
      s.elapse();
      await s.routine();
      assert.deepEqual(s.uploads, []);
      const feed = await s.feed();
      assert.equal(lines(feed, /secret_remediation_pending/).length, 1, JSON.stringify(feed));
      assert.deepEqual(lines(feed, /closing|withheld|lifted/), []);
    });
  });

  it("T13: an unreadable scan lifts nothing and publishes with one diagnostic; a boundary failure is rethrown; any other error defers", async () => {
    const real = git.closingScanMessages.bind(git);
    try {
      await scenario({ tickRig: true }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        git.closingScanMessages = async () => null;
        s.elapse();
        assert.equal(await s.tick(), "published");
        assert.equal(lines(await s.feed(), /could not read the new commit messages/).length, 1);
      });
      await scenario({ tickRig: true }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        git.closingScanMessages = real;
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        git.closingScanMessages = async () => { throw new CheckpointSoftDeadlineError(); };
        await assert.rejects(s.midRun(), (e: Error) => e instanceof CheckpointSoftDeadlineError);
        git.closingScanMessages = async () => { throw new Error("transient"); };
        const deferred = await s.midRun();
        assert.equal(deferred.action, "proceed");
        assert.ok(s.f.closingDirective.trigger, "a deferral keeps the trigger");
        assert.equal(s.f.closingDirective.attempts, 0);
      });
    } finally {
      git.closingScanMessages = real;
    }
  });

  it("T15: a sink publish is never held; the next routine check finds the commit under the uploaded floor", async () => {
    await scenario({ tickRig: true }, async (s: Scene) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      const sink = await (s.r as unknown as {
        captureRecoveryRestorePoint: (c: unknown, f: unknown, l: unknown, site: string) => Promise<{ published: boolean }>;
      }).captureRecoveryRestorePoint(s.claim, s.f, (s.f as unknown as { runLog: unknown }).runLog, "recovery_capture");
      assert.equal(sink.published, true);
      assert.deepEqual(s.uploads, [sha], "the sink uploaded the commit unheld");
      assert.ok(s.f.closingDirective.uploadedTips.includes(sha));
      const later = commitMsg(s.ctx.worktreePath, "b.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.equal(s.uploads.at(-1), later);
      assert.equal((await s.midRun()).action, "proceed");
    });
  });

  it("T20: a pinned pack whose source is not the judged candidate publishes nothing: closing_source_moved", async () => {
    let moved = false;
    await scenario({
      tickRig: true,
      hooks: {
        afterClosingDetection: async () => {
          if (!moved) return;
          moved = false;
          // Move the tracking ref after the closing check and before the pinned scan.
          const bare = git.barePathFor((await import("./runner-harness.js")).fx.originPath);
          const other = gitIn(bare, ["rev-parse", "refs/heads/main"]);
          gitIn(bare, ["update-ref", `refs/uzi-runner/${branchOf}`, other]);
        },
      },
    }, async (s) => {
      branchOf = s.ctx.branch;
      commitMsg(s.ctx.worktreePath, "a.txt", REFS(s.iid));
      s.elapse();
      moved = true;
      const outcome = await s.tick();
      assert.equal(outcome, "closing_source_moved");
      assert.deepEqual(s.uploads, []);
    });
  });
});

let branchOf = "";
