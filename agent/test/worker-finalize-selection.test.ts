import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import { Worker } from "../src/worker.js";
import type { Config } from "../src/config.js";
import type { WorkerClient } from "../src/client.js";
import type { RunRunner } from "../src/runner.js";
import type { ChatRunner } from "../src/chat-runner.js";
import type { JudgeRunner } from "../src/judge-runner.js";
import type { ReviewRunner } from "../src/review-runner.js";
import { canonicalizeTerminalBody, type Outbox } from "../src/outbox.js";
import { nullLogger } from "./helpers.js";
import { mkSweepOutbox } from "./worker-sweep-rig.js";

// Issue #5162 (review item 4): the finalize sweep honours a held unjournaled selection. A cached acceptance no longer
// retires the record while the selection is held; only a fresh terminal ownership read for this run does, and a
// selection that appears after a cached check is refused at the unlink.
const RUN = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa";
const roots: string[] = [];
afterEach(async () => {
  for (const root of roots.splice(0)) await fs.rm(root, { recursive: true, force: true });
});

type Seam = { sweepPendingFinalizes(signal?: AbortSignal): Promise<void>; acceptedFinalizes: Map<string, Readonly<object>> };
const running = async () => ({ status: "running", claim_generation: 1 });

async function select(outbox: Outbox, generation = 1): Promise<void> {
  // A terminal body over the journal cap cannot be journaled: the opted-in install records the selection.
  const oversized = canonicalizeTerminalBody({ status: "completed", branch: "b", report_md: "y".repeat(1_400_000) }, 1 << 22);
  const res = await outbox.journalTerminal(RUN, generation, "running", 0, oversized, "terminal", { selectUnjournaled: true });
  assert.equal(res.journaled, false);
  assert.equal(outbox.hasUnjournaledSelection(RUN, generation), true);
}

function sweeper(outbox: Outbox, ownership: () => Promise<unknown>, isExecuting?: (runId: string) => boolean): Seam {
  return new Worker({} as Config, { getRunOwnership: ownership } as unknown as WorkerClient,
    { recoveryInventoryPending: async () => false, ...(isExecuting ? { isExecuting } : {}) } as unknown as RunRunner,
    {} as ChatRunner, {} as JudgeRunner, {} as ReviewRunner, nullLogger(),
    () => ({ ok: true, missing: [] }), outbox, new Map()) as unknown as Seam;
}

async function rig(generation = 1) {
  const r = await mkSweepOutbox();
  roots.push(r.root);
  await r.outbox.journalFinalize(RUN, generation);
  return { ...r, identity: r.outbox.finalizeRecordIdentity(RUN, generation)! };
}

describe("finalize sweep and a held unjournaled selection (issue #5162)", () => {
  it("control: without a selection the cached acceptance retires the record with no ownership read", async () => {
    const { outbox, identity } = await rig();
    let reads = 0;
    const w = sweeper(outbox, async () => { reads++; return running(); });
    w.acceptedFinalizes.set(`${RUN}:1`, identity);
    await w.sweepPendingFinalizes();
    assert.equal(outbox.finalizeRecordIdentity(RUN, 1), undefined);
    assert.equal(reads, 0);
  });

  it("a cached acceptance does not retire the record while a selection is held: a fresh terminal read is required", async () => {
    const { outbox, identity } = await rig();
    await select(outbox);
    let reads = 0;
    const w = sweeper(outbox, async () => { reads++; return running(); });
    w.acceptedFinalizes.set(`${RUN}:1`, identity);
    await w.sweepPendingFinalizes();
    assert.equal(outbox.finalizeRecordIdentity(RUN, 1), identity, "retained");
    assert.equal(reads, 1, "the cached shortcut was skipped for a fresh ownership read");
    assert.equal(outbox.hasUnjournaledSelection(RUN, 1), true);
  });

  for (const [label, claimGeneration] of [["the same generation", 1], ["a higher generation", 99]] as const) {
    it(`a fresh terminal ownership read at ${label} retires the record and leaves the selection held`, async () => {
      const { outbox } = await rig();
      await select(outbox);
      const w = sweeper(outbox, async () => ({ status: "completed", claim_generation: claimGeneration }));
      await w.sweepPendingFinalizes();
      assert.equal(outbox.finalizeRecordIdentity(RUN, 1), undefined, "retired");
      assert.equal(outbox.hasUnjournaledSelection(RUN, 1), true, "the settled exception does not release the selection");
      assert.deepEqual(await outbox.journalTerminal(RUN, 1, "running", 0, { status: "failed" }),
        { journaled: false, reason: "unjournaled_selection" }, "a competing install still defers");
    });
  }

  it("a held selection with a nonterminal fresh read retains the record", async () => {
    const { outbox, identity } = await rig();
    await select(outbox);
    const w = sweeper(outbox, running);
    await w.sweepPendingFinalizes();
    assert.equal(outbox.finalizeRecordIdentity(RUN, 1), identity);
  });

  it("a selection recorded after the cached check is refused at the unlink", async () => {
    const { outbox, identity } = await rig();
    let calls = 0;
    let selecting: Promise<void> | undefined;
    // The eligibility predicate runs after the authority check; its second evaluation (before the queued deletion)
    // starts the selecting install, which owns the run lock ahead of the deletion.
    const w = sweeper(outbox, running, () => {
      if (++calls === 2) selecting = select(outbox);
      return false;
    });
    w.acceptedFinalizes.set(`${RUN}:1`, identity);
    await w.sweepPendingFinalizes();
    await selecting;
    assert.ok(selecting, "the selection was installed between the cached check and the deletion");
    assert.equal(outbox.finalizeRecordIdentity(RUN, 1), identity, "the record is retained");
  });
});
