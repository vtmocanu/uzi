import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { evalGradeMessageSink } from "../src/main.js";

// Issue #5115: an eval grade posts its usage frames and its provider-effort notice through one ordered sink. The
// notice is best-effort: a notice that fails to post must never fail the usage posts that follow it.

type Frame = Parameters<Parameters<typeof evalGradeMessageSink>[0]>[0];

describe("the eval grade message sink", () => {
  it("posts usage and notices in order on one seq counter", async () => {
    const posted: Frame[] = [];
    const sink = evalGradeMessageSink(async (frame) => { posted.push(frame); }, () => {});
    await sink.postUsage({ event: "init" });
    await sink.postNotice("provider model note");
    await sink.postUsage({ event: "result" });
    assert.deepEqual(posted.map((f) => f.seq), [1, 2, 3]);
    assert.deepEqual(posted.map((f) => f.payload), [{ event: "init" }, { text: "provider model note" }, { event: "result" }]);
  });

  it("a rejected notice does not fail the usage post that follows it", async () => {
    const posted: Frame[] = [];
    const sink = evalGradeMessageSink(async (frame) => {
      if (typeof frame.payload.text === "string") throw new Error("notice refused");
      posted.push(frame);
    }, () => {});
    await sink.postUsage({ event: "init" });
    await assert.rejects(sink.postNotice("provider model note"), /notice refused/, "the failure reaches the best-effort caller");
    await sink.postUsage({ event: "result" });
    assert.deepEqual(posted.map((f) => f.payload), [{ event: "init" }, { event: "result" }]);
  });

  it("a failed usage post still fails what follows it", async () => {
    let failNext = false;
    const sink = evalGradeMessageSink(async () => { if (failNext) throw new Error("usage refused"); }, () => {});
    failNext = true;
    await assert.rejects(sink.postUsage({ event: "init" }), /usage refused/);
    failNext = false;
    await assert.rejects(sink.postUsage({ event: "result" }), /usage refused/, "the usage chain keeps its failure");
  });

  it("the output guard runs before every post and a refusal posts nothing", async () => {
    const posted: Frame[] = [];
    let refuse = false;
    const sink = evalGradeMessageSink(async (frame) => { posted.push(frame); }, () => { if (refuse) throw new Error("guard refused"); });
    await sink.postUsage({ event: "init" });
    refuse = true;
    assert.throws(() => sink.postNotice("n"), /guard refused/);
    assert.throws(() => sink.postUsage({ event: "result" }), /guard refused/);
    assert.equal(posted.length, 1);
  });
});
