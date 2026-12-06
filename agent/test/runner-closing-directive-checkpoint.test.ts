// issue #5042 — a closing directive in a run-authored commit message is flagged before the first routine
// checkpoint publish, through the real runner (real git, real mid-turn tick, real consumer seams).
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { api, git, input } from "./runner-harness.js";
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
      // The recipe acts only on the run branch at the tip the worker proved.
      assert.ok(turn.followUp!.includes(`test "$(git symbolic-ref --quiet --short HEAD)" = '${s.ctx.branch}'`), turn.followUp);
      assert.ok(turn.followUp!.includes(`test "$(git rev-parse HEAD)" = "${sha}"`), turn.followUp);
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
      // The second turn is still in the lead's hands: a tick holds instead of releasing the unmodified branch.
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending", "the last offered turn is outstanding");
      assert.deepEqual(s.uploads, []);
      assert.deepEqual(lines(await s.feed(), /exhausted/), []);
      // The next boundary judges after the last opportunity: exhausted, nothing more to offer.
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal(s.f.closingDirective.attempts, 2);
      s.elapse();
      assert.equal(await s.tick(), "published", "attempts exhausted: the withholding is lifted");
      assert.deepEqual(s.uploads, [sha]);
      const feed = await s.feed();
      assert.equal(lines(feed, /reword attempts exhausted \(2 of 2\)/).length, 1, JSON.stringify(feed));
    });
  });

  it("T5c: a consumer entry that defers (surviving tick process) still ends the outstanding offer, so the next tick lifts as exhausted", async () => {
    let alive = false;
    await scenario({ tickRig: true, hooks: { tickSpawn: { groupAlive: () => alive } } }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      for (let i = 0; i < 2; i++) {
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        assert.equal((await s.midRun()).action, "remediate");
      }
      assert.equal(s.f.closingDirective.attempts, 2);
      assert.equal((s.f.closingDirective as { offerOutstanding?: boolean }).offerOutstanding, true, "the second turn is outstanding");
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending", "the outstanding turn is held, re-arming the trigger");
      // The next mid-run entry returns early: a tick process survives. It still ends the outstanding offer.
      s.f.survivingTickGroups = [{ pgid: 424_242, identity: undefined, killConfirmed: true }];
      alive = true;
      assert.equal((await s.midRun()).action, "proceed");
      assert.ok(s.f.closingDirective.trigger, "the deferral keeps the trigger");
      assert.equal((s.f.closingDirective as { offerOutstanding?: boolean }).offerOutstanding, false, "the early return still cleared the outstanding offer");
      alive = false;
      s.f.survivingTickGroups = [];
      s.elapse();
      assert.equal(await s.tick(), "published", "no offer is outstanding: the exhausted withholding is lifted");
      assert.deepEqual(s.uploads, [sha]);
    });
  });

  it("T5b: a reword turn handed over at the done gate with no prior hold reports through the publish-outcome path, and a confirmed checkpoint then reports recovery", async () => {
    await scenario({}, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      assert.equal((await s.done()).action, "remediate");
      assert.equal(lines(await s.feed(), /closing-directive reword requested for 1 commit\(s\).*attempt 1 of 2/).length, 1);
      const fixed = amend(s.ctx.worktreePath, REFS(s.iid));
      assert.equal((await s.done()).action, "proceed");
      s.elapse();
      await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      assert.deepEqual(s.uploads, [fixed]);
      assert.notEqual(fixed, sha);
      const feed = await s.feed();
      assert.equal(lines(feed, /checkpoint publishing recovered — published to origin/).length, 1, JSON.stringify(feed));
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

  it("T22 (pending hold first): a routine tick holds and arms the trigger, the done gate defers, and the done checkpoint releases it with done_boundary and publishes", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      assert.deepEqual(s.f.closingDirective.trigger?.shas, [sha], "the hold armed the trigger");
      assert.deepEqual(s.uploads, []);
      const real = git.closingScanMessages.bind(git);
      // The done gate's own detection cannot read (a non-boundary failure): it defers and keeps the trigger.
      git.closingScanMessages = async () => { throw new Error("transient"); };
      try {
        assert.equal((await s.done()).action, "proceed", "the deferred done gate proceeds");
      } finally {
        git.closingScanMessages = real;
      }
      assert.deepEqual(s.f.closingDirective.trigger?.shas, [sha], "a deferral keeps the pending hold");
      assert.equal(s.f.closingDirective.attempts, 0);
      assert.deepEqual(s.uploads, []);
      s.elapse();
      await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      assert.deepEqual(s.uploads, [sha], "the done checkpoint never holds");
      const feed = await s.feed();
      assert.equal(lines(feed, /checkpoint withholding lifted.*\(done_boundary\)/).length, 1, JSON.stringify(feed));
      assert.equal(s.f.closingDirective.trigger, undefined, "the release cleared the trigger");
      assert.ok(s.f.closingDirective.released.has(sha));
      assert.equal(lines(feed, /checkpoint publishing recovered — published to origin/).length, 1, JSON.stringify(feed));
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

  /** Count the consumer's git reads (the closing scan and the branch-tip read that opens the run) from now on. */
  function countReads(names: readonly string[]): { n: () => number; restore: () => void } {
    const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
    const reals = names.map((k) => g[k]!.bind(git));
    let n = 0;
    names.forEach((k, i) => { g[k] = (...a) => { n++; return reals[i]!(...a); }; });
    return { n: () => n, restore: () => names.forEach((k, i) => { g[k] = reals[i]!; }) };
  }

  it("T14 (cleared trigger): after the boundary cleared the trigger, a new hit is released by the done CHECKPOINT with done_boundary, not by a tick", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const first = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      s.elapse(CLOSING_HOLD_MAX_MS);
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal(s.f.closingDirective.trigger, undefined, "the boundary cleared the trigger");
      const second = commitMsg(s.ctx.worktreePath, "b.txt", CLOSING(s.iid));
      assert.equal((await s.done()).action, "proceed", "the spent budget gives the done gate no turn");
      assert.equal(s.f.closingDirective.attempts, 0);
      s.elapse();
      await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      assert.deepEqual(s.uploads, [second], "the done checkpoint published the new hit's tip");
      const feed = await s.feed();
      const lifted = lines(feed, /checkpoint withholding lifted/);
      assert.ok(lifted.some((t) => t.includes(first.slice(0, 12)) && /\(hold_budget\)/.test(t)), JSON.stringify(lifted));
      const done = lifted.filter((t) => /\(done_boundary\)/.test(t));
      assert.equal(done.length, 1, JSON.stringify(lifted));
      assert.ok(done[0]!.includes(second.slice(0, 12)));
      assert.ok(s.f.closingDirective.released.has(second));
    });
  });

  it("T14 (clarification wait): a routine checkpoint before a clarification question, then only ticks while the run waits, spend the budget in 6 held publishes", async () => {
    await scenario({ tickRig: true, claim: { config: { question_timeout_seconds: 3600 } } }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      // The executor's checkpoint before it asks: held (publish 1).
      s.elapse();
      await s.routine();
      assert.deepEqual(s.uploads, []);
      assert.equal(s.f.closingDirective.heldPublishes, 1);
      // The question parks the run; the run is now waiting for the human with no mid-run seam.
      let parked = false;
      api.onState(s.f.runId, (body) => { if (body.status === "awaiting_input" && body.open_question_id) parked = true; });
      const asking = s.ctx.askUser!([{ question: "which one?", header: "Q1" }]);
      for (let i = 0; i < 200 && !parked; i++) await new Promise((r) => setTimeout(r, 25));
      assert.ok(parked, "the run parked for the question");
      for (let held = 2; held <= CLOSING_HOLD_MAX_PUBLISHES; held++) {
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending", `hold ${held} while waiting`);
      }
      assert.equal(s.f.closingDirective.heldPublishes, CLOSING_HOLD_MAX_PUBLISHES);
      assert.deepEqual(s.uploads, []);
      s.elapse();
      assert.equal(await s.tick(), "published", "the budget is spent while the run waits: lifted with hold_budget");
      assert.deepEqual(s.uploads, [sha]);
      assert.match((await s.feed()).join("\n"), /\(hold_budget\)/);
      const qid = api.states.filter((st) => st.runId === s.f.runId && st.body.status === "awaiting_input").at(-1)!.body.open_question_id!;
      api.setInputs(s.f.runId, [input("answer", JSON.stringify({ question_id: qid, answers: ["a"] }))]);
      assert.equal((await asking).kind, "answer");
    });
  });

  it("T14 (surviving tick process): with an expired budget, step 0 still releases at the mid-run seam although tickSurvivorsRemain is true", async () => {
    let alive = false;
    await scenario({ tickRig: true, hooks: { tickSpawn: { groupAlive: () => alive } } }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      s.f.survivingTickGroups = [{ pgid: 424_242, identity: undefined, killConfirmed: true }];
      alive = true;
      assert.equal((s.r as unknown as { tickSurvivorsRemain: (f: unknown) => boolean }).tickSurvivorsRemain(s.f), true, "a tick process survives");

      // Control: with the budget unspent the survivor defers the consumer and keeps the trigger.
      assert.equal((await s.midRun()).action, "proceed");
      assert.ok(s.f.closingDirective.trigger, "the survivor deferred the unspent-budget consumer");
      assert.equal(s.f.closingDirective.attempts, 0);
      assert.deepEqual(lines(await s.feed(), /lifted/), []);

      // Spent budget: step 0 runs before the survivor deferral.
      s.elapse(CLOSING_HOLD_MAX_MS);
      assert.equal((await s.midRun()).action, "proceed");
      assert.equal(s.f.closingDirective.trigger, undefined);
      assert.ok(s.f.closingDirective.released.has(sha));
      assert.equal(s.f.closingDirective.attempts, 0);
      assert.equal((s.r as unknown as { tickSurvivorsRemain: (f: unknown) => boolean }).tickSurvivorsRemain(s.f), true, "the survivor was still there");
      const lifted = lines(await s.feed(), /checkpoint withholding lifted/);
      assert.equal(lifted.length, 1, JSON.stringify(lifted));
      assert.match(lifted[0]!, /\(hold_budget\)/);
      alive = false;
      s.f.survivingTickGroups = [];
    });
  });

  it("T14c: step 0 is first and unconditional: a spent budget lifts with hold_budget before any git read, whatever evaluation would say", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      // Evaluation would now reject the candidate for a different reason (unverifiable).
      s.f.closingDirective.heldPublishes = CLOSING_HOLD_MAX_PUBLISHES;
      s.f.closingDirective.uploadOverflow = true;
      const reads = countReads(["closingScanMessages", "branchTip"]);
      try {
        assert.equal((await s.midRun()).action, "proceed");
        assert.equal(reads.n(), 0, "no git read happens before the budget check");
      } finally {
        reads.restore();
      }
      assert.equal(s.f.closingDirective.attempts, 0);
      assert.equal(s.f.closingDirective.trigger, undefined);
      assert.ok(s.f.closingDirective.released.has(sha));
      const lifted = lines(await s.feed(), /checkpoint withholding lifted/);
      assert.equal(lifted.length, 1, JSON.stringify(lifted));
      assert.match(lifted[0]!, /\(hold_budget\)/);
    });
  });

  it("T14d: step 0 runs even when no trigger is pending: a spent budget gives the done gate no turn and no attempt", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      s.f.closingDirective.trigger = undefined;
      s.f.closingDirective.heldPublishes = CLOSING_HOLD_MAX_PUBLISHES;
      const reads = countReads(["closingScanMessages"]);
      try {
        assert.equal((await s.done()).action, "proceed", "the hit is still pending but the budget is spent: no turn");
        assert.equal(reads.n(), 0);
      } finally {
        reads.restore();
      }
      assert.equal(s.f.closingDirective.attempts, 0);
      s.elapse();
      assert.equal(await s.tick(), "published", "the next routine publish releases the pending hit");
      assert.deepEqual(s.uploads, [sha]);
      assert.match((await s.feed()).join("\n"), /\(hold_budget\)/);
    });
  });

  it("T14g: a budget that runs out during the abbreviation lookup lifts (hold_budget): no attempt, no follow-up, no attempt line", async () => {
    const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
    const real = g.shortShas!.bind(git);
    try {
      await scenario({ tickRig: true }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        commitMsg(s.ctx.worktreePath, "b.txt", REFS(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        g.shortShas = async (...a) => { s.clock.t += CLOSING_HOLD_MAX_MS; return real(...a); };
        assert.equal((await s.midRun()).action, "proceed", "the linear shape needs the abbreviation lookup");
        assert.equal(s.f.closingDirective.attempts, 0);
        assert.equal(s.f.closingDirective.trigger, undefined);
        assert.ok(s.f.closingDirective.released.has(sha));
        const feed = await s.feed();
        assert.match(feed.join("\n"), /\(hold_budget\)/);
        assert.deepEqual(lines(feed, /reword requested/), []);
      });
    } finally {
      g.shortShas = real;
    }
  });

  it("T14h: a sink publish confirmation leaves the shared hold budget alone; the next confirmed routine publish resets it", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      const since = s.f.closingDirective.heldSince;
      assert.equal(s.f.closingDirective.heldPublishes, 1);
      const sink = await (s.r as unknown as {
        captureRecoveryRestorePoint: (c: unknown, f: unknown, l: unknown, site: string) => Promise<{ published: boolean }>;
      }).captureRecoveryRestorePoint(s.claim, s.f, (s.f as unknown as { runLog: unknown }).runLog, "recovery_capture");
      assert.equal(sink.published, true);
      assert.deepEqual(s.uploads, [sha]);
      assert.equal(s.f.closingDirective.heldPublishes, 1, "a sink confirmation does not reset the budget");
      assert.equal(s.f.closingDirective.heldSince, since);
      const next = commitMsg(s.ctx.worktreePath, "b.txt", REFS(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "published");
      assert.equal(s.uploads.at(-1), next);
      assert.equal(s.f.closingDirective.heldPublishes, 0, "a confirmed routine publish resets it");
      assert.equal(s.f.closingDirective.heldSince, undefined);
    });
  });

  it("T14e: the consumer's budget boundary: 6 held publishes or 30 minutes is spent, one less is not", async () => {
    for (const [count, spent] of [[CLOSING_HOLD_MAX_PUBLISHES, true], [CLOSING_HOLD_MAX_PUBLISHES - 1, false]] as const) {
      await scenario({ tickRig: true }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        s.f.closingDirective.heldPublishes = count;
        const decision = await s.midRun();
        assert.equal(decision.action, spent ? "proceed" : "remediate", `heldPublishes=${count}`);
        assert.equal(s.f.closingDirective.attempts, spent ? 0 : 1);
        assert.equal(lines(await s.feed(), /checkpoint withholding lifted/).length, spent ? 1 : 0);
      });
    }
    for (const [ms, spent] of [[CLOSING_HOLD_MAX_MS, true], [CLOSING_HOLD_MAX_MS - 1, false]] as const) {
      await scenario({ tickRig: true }, async (s) => {
        commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        s.elapse(ms);
        assert.equal((await s.midRun()).action, spent ? "proceed" : "remediate", `elapsed=${ms}`);
        assert.equal(s.f.closingDirective.attempts, spent ? 0 : 1);
      });
    }
  });

  it("T14f: a budget spent while the proof ran lifts instead of returning a turn", async () => {
    const g = git as unknown as Record<string, (...a: unknown[]) => Promise<unknown>>;
    const real = g.unpublishedRangeProof!.bind(git);
    try {
      await scenario({ tickRig: true }, async (s) => {
        const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
        s.elapse();
        assert.equal(await s.tick(), "closing_directive_pending");
        g.unpublishedRangeProof = async (...a) => { s.clock.t += CLOSING_HOLD_MAX_MS; return real(...a); };
        assert.equal((await s.midRun()).action, "proceed");
        assert.equal(s.f.closingDirective.attempts, 0);
        assert.equal(s.f.closingDirective.trigger, undefined);
        assert.ok(s.f.closingDirective.released.has(sha));
        assert.match((await s.feed()).join("\n"), /\(hold_budget\)/);
      });
    } finally {
      g.unpublishedRangeProof = real;
    }
  });
});

describe("the lifted line is a publish outcome (#5042)", () => {
  it("T21b: a lift is reported once per hit set, and a later confirmed upload reports the recovery", async () => {
    await scenario({ tickRig: true }, async (s) => {
      const sha = commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      assert.equal(await s.tick(), "closing_directive_pending");
      s.elapse(CLOSING_HOLD_MAX_MS);
      assert.equal((await s.midRun()).action, "proceed");
      // The same hit set is lifted again: the outcome key dedupes it.
      s.f.closingDirective.released.delete(sha);
      assert.equal(await s.tick(), "published");
      assert.deepEqual(s.uploads, [sha]);
      const feed = await s.feed();
      assert.equal(lines(feed, /checkpoint withholding lifted/).length, 1, JSON.stringify(feed));
    });
  });

  it("T21c: with no other outcome line, a lift alone arms the later recovery line", async () => {
    await scenario({}, async (s) => {
      commitMsg(s.ctx.worktreePath, "a.txt", CLOSING(s.iid));
      s.elapse();
      await s.ctx.checkpoint!({ reap: true, sink: "done_checkpoint" });
      const feed = await s.feed();
      const lifted = feed.findIndex((t) => /checkpoint withholding lifted.*done_boundary/.test(t));
      const recovered = feed.findIndex((t) => t === "checkpoint publishing recovered — published to origin");
      assert.ok(lifted >= 0, JSON.stringify(feed));
      assert.ok(recovered > lifted, JSON.stringify(feed));
      assert.equal(lines(feed, /withheld|failed|skipped|could not read/).length, 0, "the lift is the only outcome line");
    });
  });
});
