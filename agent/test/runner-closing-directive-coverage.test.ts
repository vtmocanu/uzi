// issue #5042 — the remaining planned cases over the real runner: a rewritten published tip (T3), a completed
// non-closing finalize after a reword (T4), secret precedence at the done gate and the mid-run seam (T12), a
// boundary failure while stopped (T13) and the owed-pin budget (T18).
import { describe, it } from "node:test";
import fs from "node:fs";
import path from "node:path";
import assert from "node:assert/strict";
import { git, installHarness } from "./runner-harness.js";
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

  // A GitHub-PAT-shaped value the test scanner flags, assembled at runtime (never a literal token).
  const secretFile = (): string => `TOKEN=${"gh" + "p_" + "aB3dE7fG9hJ2kL5mN8pQ1rS4tU6vW0xY2zA7"}\n`;

  for (const boundary of ["done", "midRun"] as const) {
    it(`T12: a real secret remediation wins at the ${boundary} seam while a closing hit is pending, then the closing turn follows`, async () => {
      await scenario({ tickRig: true }, async (s) => {
        const tree = s.ctx.worktreePath;
        const closing = commitMsg(tree, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        // A secret lands above it. The closing hold keeps judging each tick first, so the real secret scan
        // (the seam that arms the mid-run trigger) is run directly, exactly as a tick's publish scan would.
        fs.writeFileSync(path.join(tree, "env.txt"), secretFile());
        gitIn(tree, ["add", "env.txt"]);
        gitIn(tree, [...IDENT, "commit", "-q", "-m", "add env"]);
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        const scanned = await (s.r as unknown as {
          scanCheckpointForPublish: (f: unknown, bare: string, branch: string) => Promise<{ kind: string; outcome?: string }>;
        }).scanCheckpointForPublish(s.f, s.f.barePath, s.ctx.branch);
        assert.deepEqual([scanned.kind, scanned.outcome], ["blocked", "secret_found"]);
        assert.ok(s.f.closingDirective.trigger, "the closing trigger is pending behind the secret one");
        const first = await s[boundary]();
        assert.equal(first.action, "remediate");
        assert.ok(!first.followUp!.includes("closing keyword"), "the secret turn, not the closing one, is returned");
        assert.equal(s.f.closingDirective.attempts, 0, "no closing attempt was spent while the secret remediation won");
        // The lead drops the secret commit: the closing turn is next.
        gitIn(tree, ["reset", "-q", "--hard", "HEAD~1"]);
        const second = await s[boundary]();
        assert.equal(second.action, "remediate");
        assert.ok(second.followUp!.includes(closing) && second.followUp!.includes("closing keyword"));
        assert.equal(s.f.closingDirective.attempts, 1);
      });
    });
  }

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
        // After the second attempt the withholding is lifted and the checkpoint goes out.
        assert.equal(await s.tick(), attempt < 2 ? "closing_directive_pending" : "published");
      }
      assert.equal(s.f.closingDirective.attempts, 2);
      const owed = (await countOwed()) - before;
      assert.ok(owed >= 0 && owed <= 2, `at most two extra owed heads, saw ${owed}`);
      assert.equal(s.f.owedLimitStop, undefined);
      const feed = await s.feed();
      assert.ok(!feed.some((t) => /tracking preservation refused|owed-head limit/.test(t)), JSON.stringify(feed));
    });
  });
});
