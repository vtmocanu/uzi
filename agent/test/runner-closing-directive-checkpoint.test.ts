// issue #5042 — a closing directive in a run-authored commit message is flagged before the first routine
// checkpoint publish, through the real runner (real git, real mid-turn tick, real consumer seams).
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { git } from "./runner-harness.js";
import { installHarness } from "./runner-harness.js";
import { CLOSING_HOLD_MAX_MS, CLOSING_HOLD_MAX_PUBLISHES } from "../src/closing-directive-remediation.js";
import { CLOSING, CONFIRMED, REFS, amend, commitMsg, lines, scenario } from "./runner-closing-directive-fixture.js";

installHarness();

const hasFull = (text: string, sha: string): boolean => text.includes(sha);

describe("closing directive flagged before the first routine checkpoint publish (#5042)", () => {
  it("T1: the real mid-turn tick withholds a closing commit, the next boundary turn names it, and the reworded commit publishes", async () => {
    const res = await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.deepEqual(s.uploads, [], "the closing commit was not uploaded");
      const feed = await s.feed();
      const withheld = lines(feed, /checkpoint publish withheld: closing_directive/);
      assert.equal(withheld.length, 1, JSON.stringify(feed));
      assert.ok(withheld[0]!.includes(sha.slice(0, 12)));
      assert.ok(!feed.some((t) => /Closes|Fix the thing/.test(t)), "no commit text on the feed");
      assert.ok(!feed.some((t) => /published/.test(t)), "nothing claims a publish before a confirmed upload");
      // The next boundary turn names the commit and tells the lead how to reword it.
      const turn = await s.midRun();
      assert.equal(turn.action, "remediate");
      assert.ok(hasFull(turn.followUp!, sha));
      assert.match(turn.followUp!, /attempt 1 of 2/);
      assert.ok(!/Fix the thing/.test(turn.followUp!), "no commit text in the follow-up");
      const fixed = amend(s.ctx.worktreePath, REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [fixed]);
      assert.notEqual(s.uploads[0], sha);
      const after = await s.feed();
      assert.ok(after.includes("checkpoint publishing recovered — published to origin"), JSON.stringify(after));
    });
    assert.equal(res.status, "completed");
  });

  it("T2: Refs #N is not flagged and uploads with no turn", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [sha]);
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal((await s.done()).action, "proceed");
      const feed = await s.feed();
      assert.deepEqual(lines(feed, /closing|withheld|lifted/), []);
    });
  });

  it("T6: the done gate turns a closing commit into a reword turn before the done checkpoint", async () => {
    await scenario({}, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      const turn = await s.done();
      assert.equal(turn.action, "remediate");
      assert.ok(hasFull(turn.followUp!, sha));
      assert.match(turn.followUp!, /last chance/);
      const fixed = amend(s.ctx.worktreePath, REFS(s.iid));
      assert.equal((await s.done()).action, "proceed");
      s.elapse();
      await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      assert.deepEqual(s.uploads, [fixed]);
    });
  });

  it("T5: two reword turns ignored lift the withholding, and the next routine publish proceeds", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.equal((await s.midRun()).action, "remediate");
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.equal((await s.midRun()).action, "remediate");
      assert.equal(s.f.closingDirective.attempts, 2);
      s.elapse();
      assert.equal(await s.tick(), "published", "attempts exhausted: the withholding is lifted");
      assert.deepEqual(s.uploads, [sha]);
      const feed = await s.feed();
      assert.equal(lines(feed, /reword attempts exhausted \(2 of 2\)/).length, 1, JSON.stringify(feed));
    });
  });

  it("T22: a deferred done gate leaves the hit pending and the done checkpoint releases it (done_boundary) and publishes", async () => {
    await scenario({}, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      const real = git.closingScanMessages.bind(git);
      let calls = 0;
      git.closingScanMessages = async (...a) => {
        // The done gate's own detection fails (non-boundary: unread), so it defers; later reads are real.
        if (calls++ === 0) return null;
        return real(...a);
      };
      try {
        assert.equal((await s.done()).action, "proceed", "an unreadable detection defers the gate");
        s.elapse();
        await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      } finally {
        git.closingScanMessages = real;
      }
      assert.deepEqual(s.uploads, [sha], "a done checkpoint never holds");
      const feed = await s.feed();
      assert.equal(lines(feed, /done_boundary/).length, 1, JSON.stringify(feed));
    });
  });

  it("T21: a release line never claims a publish; failure, skip and the later confirmation use the existing lines", async () => {
    for (const failing of [{ ok: false, httpStatus: 503 }, { ok: true, body: { published: false, ref: "x", skipped: "not_descendant" } }]) {
      // The upload keeps failing (a 5xx is retried within one logical upload) until the test confirms it,
      // so the outcome never depends on how many retries a loaded host fits in.
      let confirm = false;
      await scenario({ publish: () => (confirm ? CONFIRMED : failing) }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
        assert.equal(s.uploads[0], sha);
        const feed = await s.feed();
        const lifted = feed.findIndex((t) => /checkpoint withholding lifted/.test(t));
        assert.ok(lifted >= 0, JSON.stringify(feed));
        assert.ok(feed.some((t) => /checkpoint publish (failed: HTTP 503|skipped: not_descendant)/.test(t)), JSON.stringify(feed));
        assert.ok(!feed.some((t) => /published/.test(t)), "no worker line says published before a confirmed upload");
        confirm = true;
        s.elapse();
        const next = commitMsg(s.ctx.worktreePath, "b.txt", REFS(s.iid));
        await s.routine();
        assert.equal(s.uploads.at(-1), next);
        assert.equal(s.uploads.length > 1, true);
        const after = await s.feed();
        assert.equal(lines(after, /checkpoint publishing recovered — published to origin/).length, 1, JSON.stringify(after));
      });
    }
  });
});

describe("hold budget (#5042)", () => {
  it("T14: the budget is shared and spent by 6 held publishes or 30 minutes; only a confirmed publish resets it", async () => {
    assert.equal(CLOSING_HOLD_MAX_PUBLISHES, 6);
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      for (let i = 0; i < CLOSING_HOLD_MAX_PUBLISHES; i++) {
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending", `hold ${i + 1}`);
      }
      assert.equal(s.f.closingDirective.heldPublishes, CLOSING_HOLD_MAX_PUBLISHES);
      s.elapse();
      assert.equal(await s.tick(), "published", "the budget is spent: released with hold_budget");
      assert.deepEqual(s.uploads, [sha]);
      assert.equal(s.f.closingDirective.heldPublishes, 0, "a confirmed publish resets the budget");
      assert.match((await s.feed()).join("\n"), /\(hold_budget\)/);
    });
    await scenario({ tickRig: true }, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      const since = s.f.closingDirective.heldSince;
      assert.ok(since !== undefined);
      // A second hit mid-budget does not restart the budget.
      commitMsg(s.ctx.worktreePath, "b.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.equal(s.f.closingDirective.heldSince, since);
      s.elapse(CLOSING_HOLD_MAX_MS);
      assert.equal(await s.tick(), "published", "30 minutes since the first hold");
    });
  });

  it("T14 (boundary after expiry): a spent budget lifts at the mid-run seam and at the done gate with no turn and no attempt", async () => {
    for (const boundary of ["midRun", "done"] as const) {
      await scenario({ tickRig: true }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        assert.ok(s.f.closingDirective.trigger);
        s.elapse(CLOSING_HOLD_MAX_MS);
        const decision = await s[boundary]();
        assert.equal(decision.action, "proceed");
        assert.equal(s.f.closingDirective.attempts, 0);
        assert.equal(s.f.closingDirective.trigger, undefined);
        assert.ok(s.f.closingDirective.released.has(sha));
        // S1: a new hit after the trigger was cleared gets no turn at the next boundary either.
        commitMsg(s.ctx.worktreePath, "b.txt", CLOSING(s.iid));
        assert.equal((await s[boundary]()).action, "proceed");
        assert.equal(s.f.closingDirective.attempts, 0);
        s.elapse();
        assert.equal(await s.tick(), "published");
        assert.match((await s.feed()).join("\n"), /\(hold_budget\)/);
      });
    }
  });
});
