// issue #5042 — the remaining planned cases over the real runner: a rewritten published tip (T3), a completed
// non-closing finalize after a reword (T4), secret precedence at the done gate and the mid-run seam (T12), a
// boundary failure while stopped (T13) and the owed-pin budget (T18).
import { describe, it } from "node:test";
import fs from "node:fs";
import path from "node:path";
import assert from "node:assert/strict";
import { api, git, installHarness } from "./runner-harness.js";
import { CheckpointSoftDeadlineError } from "../src/git.js";
import { SecretRemediationStoppedError } from "../src/executor.js";
import { CheckpointUnsafeCleanupError, GitBoundaryAbortError } from "../src/checkpoint-stop.js";
import {
  CLOSING, IDENT, REFS, amend, commitMsg, gitIn, lines, scenario,
} from "./runner-closing-directive-fixture.js";

installHarness();

describe("rewritten published tip, completed finalize, precedence and owed pins (#5042)", () => {
  it("T3: a published clean commit rewritten into a closing commit diverges from the last checkpoint, is held, reworded and published", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const clean = commitMsg(s.ctx.worktreePath, "a.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [clean]);
      // Rewrite the published commit: same tree, a closing message. Its tip no longer descends from the checkpoint.
      const rewritten = amend(s.ctx.worktreePath, CLOSING(s.iid));
      assert.notEqual(rewritten, clean);
      assert.notEqual(gitIn(s.ctx.worktreePath, ["merge-base", rewritten, clean]), clean, "diverged, not a descendant");
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.deepEqual(s.uploads, [clean], "the rewritten closing commit was not uploaded");
      const feed = await s.feed();
      assert.equal(lines(feed, /checkpoint publish withheld: closing_directive/).length, 1, JSON.stringify(feed));
      assert.ok(feed.join("\n").includes(rewritten.slice(0, 12)));
      const turn = await s.midRun();
      assert.equal(turn.action, "remediate");
      assert.ok(turn.followUp!.includes(rewritten));
      const fixed = amend(s.ctx.worktreePath, REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.equal(s.uploads.at(-1), fixed);
    });
  });

  it("T4 (completed): a declared non-closing run reworded at the done gate uploads and the finalize completes", async () => {
    const res = await scenario({
      follow: true,
      claim: { config: { non_closing: { reason: "Human acceptance pending" } } },
      result: { nonClosing: { reason: "Human acceptance pending" } },
    }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      assert.equal((await s.done()).action, "remediate");
      amend(s.ctx.worktreePath, REFS(s.iid));
      assert.equal((await s.done()).action, "proceed");
    });
    assert.equal(res.status, "completed");
  });

  it("T4 (one scenario): the reworded SHA's done checkpoint is confirmed AND the declared non-closing finalize completes", async () => {
    const res = await scenario({
      follow: true,
      claim: { config: { non_closing: { reason: "Human acceptance pending" } } },
      result: { nonClosing: { reason: "Human acceptance pending" } },
    }, async (s) => {
      const flagged = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      assert.equal((await s.done()).action, "remediate");
      const fixed = amend(s.ctx.worktreePath, REFS(s.iid));
      assert.notEqual(fixed, flagged);
      assert.equal((await s.done()).action, "proceed");
      s.elapse();
      await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      assert.deepEqual(s.uploads, [fixed], "only the reworded SHA was uploaded");
      assert.ok(s.f.closingDirective.uploadedTips.includes(fixed), "the confirmed upload of the reworded SHA is recorded");
      assert.equal(s.f.lastCheckpointRefTip, fixed, "the checkpoint ref advanced to the reworded SHA on a confirmed publish");
      assert.ok(!s.f.closingDirective.uploadedTips.includes(flagged), "the closing SHA never left the worker");
      assert.deepEqual(lines(await s.feed(), /lifted|withheld/), []);
    });
    assert.equal(res.status, "completed", "the non-closing finalize completed (no publication-time refusal)");
    const failed = api.states.find((st) => st.runId === res.runId && st.body.status === "failed");
    assert.equal(failed, undefined);
  });

  // A GitHub-PAT-shaped value the test scanner flags, assembled at runtime (never a literal token).
  const secretFile = (): string => `TOKEN=${"gh" + "p_" + "aB3dE7fG9hJ2kL5mN8pQ1rS4tU6vW0xY2zA7"}\n`;

  for (const boundary of ["done", "midRun"] as const) {
    it(`T12: a fresh secret is discovered by the tick itself and its remediation wins at the ${boundary} seam over a closing hit, then the closing turn follows`, async () => {
      await scenario({ tickRig: true }, async (s) => {
        const tree = s.ctx.worktreePath;
        const closing = commitMsg(tree, "a.txt", CLOSING(s.iid));
        // A secret lands above the closing commit before the first tick judges either.
        fs.writeFileSync(path.join(tree, "env.txt"), secretFile());
        gitIn(tree, ["add", "env.txt"]);
        gitIn(tree, [...IDENT, "commit", "-q", "-m", "add env"]);
        s.elapse();
        assert.equal(await s.tick(), "secret_found", "the secret outcome wins; the closing hold does not apply");
        assert.deepEqual(s.uploads, []);
        assert.equal(s.f.closingDirective.trigger, undefined, "no closing trigger was armed");
        assert.equal(s.f.closingDirective.heldPublishes, 0, "no closing hold was counted");
        assert.deepEqual(lines(await s.feed(), /closing_directive|withheld/), []);
        const first = await s[boundary]();
        assert.equal(first.action, "remediate");
        assert.ok(!first.followUp!.includes("closing keyword"), "the secret turn, not the closing one, is returned");
        assert.equal(s.f.closingDirective.attempts, 0, "no closing attempt was spent while the secret remediation won");
        // The lead drops the secret commit: the closing hit is judged and held next.
        gitIn(tree, ["reset", "-q", "--hard", "HEAD~1"]);
        s.elapse();
        if (boundary === "midRun") assert.equal(await s.tick(), "closing_directive_pending");
        const second = await s[boundary]();
        assert.equal(second.action, "remediate");
        assert.ok(second.followUp!.includes(closing) && second.followUp!.includes("closing keyword"));
        assert.equal(s.f.closingDirective.attempts, 1);
      });
    });
  }

  it("T12 (milestone, non-GitHub forge): the overlay function resolves to nothing, so the publish scans itself and the secret wins over the closing hold", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      commitMsg(tree, "a.txt", CLOSING(s.iid));
      fs.writeFileSync(path.join(tree, "env.txt"), secretFile());
      gitIn(tree, ["add", "env.txt"]);
      gitIn(tree, [...IDENT, "commit", "-q", "-m", "add env"]);
      await s.ctx.checkpoint!({ reap: true, progress: { completed: ["m1"], in_progress: [] } });
      assert.deepEqual(s.uploads, [], "nothing was uploaded");
      assert.equal(s.f.closingDirective.trigger, undefined, "no closing trigger was armed");
      assert.equal(s.f.closingDirective.heldPublishes, 0, "no closing hold was counted");
      assert.deepEqual(lines(await s.feed(), /closing_directive|withheld/), []);
      const turn = await s.midRun();
      assert.equal(turn.action, "remediate");
      assert.ok(!turn.followUp!.includes("closing keyword"), "the secret turn, not the closing one, is returned");
      assert.equal(s.f.closingDirective.attempts, 0, "no closing attempt was spent while the secret remediation won");
    });
  });

  describe("a local scan deadline is not a hard stop", () => {
    const g = (): Record<string, (...a: unknown[]) => Promise<unknown>> => git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
    const sleep = (ms: number) => new Promise<void>((r) => setTimeout(r, ms));
    for (const seam of ["midRun", "done"] as const) {
      it(`${seam}: the scope's own timer expiring mid-read is closing:unread and a deferral, never a failure`, async () => {
        const real = g().packFloorFor!.bind(git);
        const realTracking = g().trackingTip!.bind(git);
        try {
          await scenario({ tickRig: true }, async (s) => {
            const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
            s.elapse();
            assert.equal(await s.tick(), "closing_directive_pending");
            // The read budget (computed first) is generous; the scope's own timer (read next) is 30 ms, so the
            // read outlives that timer while its own deadline is far off, then reaches git inside the aborted scope.
            // The seam reads the budget right after its tracking-tip check, so the counting starts there: an
            // earlier read at the done seam must not consume the generous first value.
            let reads = 0;
            let armed = false;
            Object.defineProperty((s.r as unknown as { checkpointTestHooks: object }).checkpointTestHooks, "scanDeadlineMs", {
              configurable: true, get: () => (!armed ? 60_000 : reads++ === 0 ? 60_000 : 30),
            });
            g().trackingTip = async (...a) => { const t = await realTracking(...a); reads = 0; armed = true; return t; };
            g().packFloorFor = async (...a) => { await sleep(150); return real(...a); };
            const d = await s[seam]();
            g().packFloorFor = real;
            g().trackingTip = realTracking;
            assert.equal(d.action, "proceed");
            assert.equal(s.f.closingDirective.attempts, 0);
            assert.ok(s.f.closingDirective.trigger, "a deferral keeps the trigger");
            assert.ok(!s.f.closingDirective.released.has(sha));
            assert.equal(lines(await s.feed(), /could not read the new commit messages/).length, 1);
          });
        } finally {
          g().packFloorFor = real;
          g().trackingTip = realTracking;
        }
      });
    }

    it("a genuine hard stop during the same read still propagates as the boundary failure", async () => {
      const real = g().packFloorFor!.bind(git);
      try {
        await scenario({ tickRig: true }, async (s) => {
          commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
          s.elapse();
          assert.equal(await s.tick(), "closing_directive_pending");
          g().packFloorFor = async () => { s.f.steering.markCancelled(); await sleep(20); throw new GitBoundaryAbortError("hard stop"); };
          await assert.rejects(s.midRun(), (e: unknown) => e instanceof GitBoundaryAbortError);
          assert.equal(s.f.closingDirective.attempts, 0);
        });
      } finally {
        g().packFloorFor = real;
      }
    });
  });

  it("T13: a boundary failure while the stop is aborted is rethrown as itself at both seams (never SecretRemediationStopped, never proceed); a plain failure is not", async () => {
    const real = git.closingScanMessages.bind(git);
    try {
      for (const seam of ["midRun", "done"] as const) {
        for (const make of [
          () => new GitBoundaryAbortError("checkpoint authority revoked"),
          () => new CheckpointUnsafeCleanupError("cleanup unproven"),
          () => new CheckpointSoftDeadlineError(),
        ]) {
          await scenario({ tickRig: true }, async (s) => {
            commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
            s.elapse();
            assert.equal(await s.tick(), "closing_directive_pending");
            const failure = make();
            git.closingScanMessages = async () => {
              // Cancelling revokes the checkpoint authority: the scope's stop signal is aborted when the failure surfaces.
              s.f.steering.markCancelled();
              throw failure;
            };
            await assert.rejects(s[seam](), (e: unknown) => e === failure, `${seam}: ${failure.constructor.name}`);
            assert.equal(s.f.closingDirective.attempts, 0);
            assert.ok(s.f.closingDirective.trigger, "a rethrow leaves the trigger pending");
            git.closingScanMessages = real;
          });
        }
      }
      // Control: a NON-boundary failure while stopped is the stop's own outcome, not the failure.
      await scenario({ tickRig: true }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        git.closingScanMessages = async () => { s.f.steering.markCancelled(); throw new Error("plain"); };
        assert.equal((await s.midRun()).action, "proceed", "mid-run defers a plain failure");
        await assert.rejects(s.done(), (e: unknown) => e instanceof SecretRemediationStoppedError);
        git.closingScanMessages = real;
      });
    } finally {
      git.closingScanMessages = real;
    }
  });

  it("interactive issue run: no reword consumer exists, so a closing commit is never held; the withholding is lifted once with reason interactive", async () => {
    await scenario({ tickRig: true, claim: { interactive: true } }, async (s) => {
      const closing = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.equal(s.uploads.at(-1), closing);
      assert.equal(s.f.closingDirective.trigger, undefined);
      assert.equal(s.f.closingDirective.heldPublishes, 0);
      const feed = await s.feed();
      assert.equal(lines(feed, /checkpoint withholding lifted .*\(interactive\)/).length, 1, JSON.stringify(feed));
      assert.equal(lines(feed, /checkpoint publish withheld: closing_directive/).length, 0, JSON.stringify(feed));
    });
  });

  it("T18: two reword attempts leave at most two extra owed heads and never reach the owed cap", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const tree = s.ctx.worktreePath;
      const countOwed = async (): Promise<number> => (await git.enumerateOwedCandidates(s.f.barePath, s.f.runId)).length;
      commitMsg(tree, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      const before = await countOwed();
      for (let attempt = 1; attempt <= 2; attempt++) {
        assert.equal((await s.midRun()).action, "remediate");
        // The lead rewrites the head but leaves a closing keyword in it: each rewrite diverges from the tracking tip.
        amend(tree, `attempt ${attempt}\n\nCloses #${s.iid}\n`);
        s.elapse();
        // After the second attempt the last turn is still outstanding, so the tick holds again.
        assert.equal(await s.tick(), "closing_directive_pending");
      }
      assert.equal(s.f.closingDirective.attempts, 2);
      // The next boundary judges after the last opportunity: the withholding is lifted and the checkpoint goes out.
      assert.equal((await s.midRun()).action, "proceed");
      s.elapse();
      assert.equal(await s.tick(), "published");
      const owed = (await countOwed()) - before;
      assert.ok(owed >= 0 && owed <= 2, `at most two extra owed heads, saw ${owed}`);
      assert.equal(s.f.owedLimitStop, undefined);
      const feed = await s.feed();
      assert.ok(!feed.some((t) => /tracking preservation refused|owed-head limit/.test(t)), JSON.stringify(feed));
    });
  });
});
