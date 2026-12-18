import { it } from "node:test";
import assert from "node:assert/strict";
import { installHarness } from "./runner-harness.js";
import { reportRetirementFixture } from "./report-retirement-fixture.js";
import { canonicalizeTerminalBody } from "../src/outbox.js";

installHarness();

// Issue #5162 (review item 4): a held unjournaled selection retains the finalize record on every deletion route,
// except the exact-generation report settlement, whose proof callback runs only after the api reported this run's
// exact generation terminal.
it("finalize retirement under a held selection: a plain retirement retains, the exact settlement retires, the selection stays held", async t => {
  const f = await reportRetirementFixture(t);
  if (process.platform !== "linux") return; // archive report retirement needs Linux procfs inspection
  await f.replayPositive();
  assert.equal((await f.outbox.journalFinalize(f.claim.run_id, 2)).written, true);
  const identity = f.outbox.finalizeRecordIdentity(f.claim.run_id, 2)!;
  // An over-cap terminal body cannot be journaled: the opted-in install ends `reserve_exhausted` and records the selection.
  const oversized = canonicalizeTerminalBody({ status: "completed", branch: "b", report_md: "y".repeat(1_400_000) }, 1 << 22);
  const result = await f.outbox.journalTerminal(f.claim.run_id, 2, "running", 0, oversized, "terminal", { selectUnjournaled: true });
  assert.equal(result.journaled, false);
  assert.ok(f.outbox.hasUnjournaledSelection(f.claim.run_id, 2), "the selection is held");

  assert.equal(await f.outbox.retireFinalize(f.claim.run_id, 2), false, "a plain retirement retains the record");
  assert.equal(f.outbox.finalizeRecordIdentity(f.claim.run_id, 2), identity);

  await f.positiveStage("finalize retirement", () => f.r.retireRecoveryReport(f.claim.run_id, 2, {
    expectedIdentity: identity, signal: new AbortController().signal, deadline: Date.now() + f.headroomMs,
  }, "finalize", f.outbox), () => !f.outbox.finalizeRecordIdentity(f.claim.run_id, 2), f.assertFinalizePending);
  assert.equal(f.outbox.finalizeRecordIdentity(f.claim.run_id, 2), undefined, "the exact settlement retired the record");
  assert.equal(f.outbox.hasUnjournaledSelection(f.claim.run_id, 2), true, "the exception does not release the selection");
  assert.deepEqual(await f.outbox.journalTerminal(f.claim.run_id, 2, "running", 0, { status: "failed" }),
    { journaled: false, reason: "unjournaled_selection" }, "a competing install still defers");
});
