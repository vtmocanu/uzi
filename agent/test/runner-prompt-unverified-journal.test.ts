import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import fsp from "node:fs/promises";
import os from "node:os";
import path from "node:path";

import { Outbox, canonicalizeTerminalBody, type RawWriteSeam } from "../src/outbox.js";
import { resolvePendingTerminal } from "../src/terminal-resolve.js";
import { Worker } from "../src/worker.js";
import type { Config } from "../src/config.js";
import type { JudgeRunner } from "../src/judge-runner.js";
import type { ReviewRunner } from "../src/review-runner.js";
import type { ChatRunner } from "../src/chat-runner.js";
import type { RunRunner } from "../src/runner.js";
import { PROMPT_PUBLICATION_UNVERIFIED, REASON_ISSUES_PROMPT_DIFF_UNKNOWN } from "../src/runner.js";
import { nullLogger } from "./helpers.js";
import { FakeRecoveryClient, FakeRecoveryGit, makeRecoveryCoordinator } from "./codex-reap-fixture.js";
import { api, client, fakeGitlab, git, installHarness, runner } from "./runner-harness.js";
import {
  REDACTED_SUMMARY,
  assertNoSummaryInMessages,
  assertNothingPublished,
  assertUnverifiedBody,
  countPushes,
  failedWires,
  issuesClaim,
  lastMessageSeq,
  summaryExecutor,
  unknownDiff,
} from "./prompt-diff-unknown-fixture.js";

// #5157: the issues-mode prompt run with an unknown diff reports prompt_publication_unverified.
// These tests prove the report survives every delivery path: the write-ahead journal, a replay
// after a worker restart, the no-outbox retry, the reserve-exhausted fallback, and recovery custody.

installHarness();

const GEN = 8;
const tmpRoots: string[] = [];
afterEach(async () => {
  for (const r of tmpRoots.splice(0)) await fsp.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

function outboxOptions(rawWrite?: RawWriteSeam) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "runner-prompt-unverified-"));
  tmpRoots.push(dir);
  return {
    root: path.join(dir, "outbox"),
    log: nullLogger(),
    runMaxBytes: 64 * 1024 * 1024,
    maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000,
    ...(rawWrite ? { rawWrite } : {}),
  };
}

async function mkOutbox(rawWrite?: RawWriteSeam): Promise<{ outbox: Outbox; options: ReturnType<typeof outboxOptions> }> {
  const options = outboxOptions(rawWrite);
  const outbox = new Outbox(options);
  await outbox.init();
  return { outbox, options };
}

const runnerOpts = (outbox: Outbox) => ({ outbox, outboxTerminalMaxBytes: 1 << 20, gapFillMax: 100 });

/** A rawWrite seam that fails every terminal write with ENOSPC, so the journal reports
 *  reserve_exhausted and the outcome is sent unjournaled. */
const enospcTerminalWrite: RawWriteSeam = async (write, ctx) => {
  if (ctx.kind === "terminal") {
    throw Object.assign(new Error("no space left on device"), { code: "ENOSPC" });
  }
  await write();
};

describe("issues-mode prompt run with an unknown diff: terminal delivery (#5157)", () => {
  it("journal replay: the journaled body and both sends carry origin, reason, report_md and the fence", async () => {
    client.protocolFeatures = ["terminal_fence"];
    const forge = fakeGitlab();
    const pushes = countPushes();
    const { outbox } = await mkOutbox();
    unknownDiff();
    const claim = issuesClaim({ claim_generation: GEN });
    api.failStateWhen(claim.run_id, (b) => b.status === "failed", { httpStatus: 409, runStatus: "running" });
    await runner(summaryExecutor(true), forge.gitlab, undefined, runnerOpts(outbox)).execute(claim);

    assertNothingPublished(claim.run_id, pushes, forge);
    assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), true, "the refused report stays journaled");
    const journal = await outbox.readTerminalJournal(claim.run_id, GEN);
    assert.ok(journal);
    assertUnverifiedBody(journal.body as never, true);

    const fence = lastMessageSeq(claim.run_id);
    assert.ok(fence > 0, "the run emitted messages, so the fence is meaningful");
    const initial = failedWires(claim.run_id);
    assert.equal(initial.length, 1, "one refused send so far");
    assertUnverifiedBody(initial[0]!, true);
    assert.equal(initial[0]!.messages_through_seq, fence, "the first send fences every emitted message");

    // The api now accepts: replay the journal through the shared resolve primitive.
    await resolvePendingTerminal(
      { outbox, client, gapFillMax: 100, terminalMaxBytes: 1 << 20, log: nullLogger() },
      {
        runId: claim.run_id,
        claimGeneration: GEN,
        send: (b, sig) => client.reportState(claim.run_id, { ...b, claim_generation: GEN }, sig),
      },
    );
    const wires = failedWires(claim.run_id);
    assert.equal(wires.length, 2, "exactly one replay");
    assertUnverifiedBody(wires[1]!, true);
    assert.equal(wires[1]!.messages_through_seq, fence, "the replay carries the same fence");
    assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), false, "the applied replay retires the journal");
    assert.equal(lastMessageSeq(claim.run_id), fence, "nothing was emitted after the fence");
    assertNoSummaryInMessages(claim.run_id);
  });

  it("restart recovery: a fresh Outbox replays the journal at boot with the original generation", async () => {
    // claim_generation_fence: without it the client strips the generation from the wire body.
    client.protocolFeatures = ["terminal_fence", "claim_generation_fence"];
    const forge = fakeGitlab();
    const pushes = countPushes();
    const { outbox, options } = await mkOutbox();
    unknownDiff();
    const claim = issuesClaim({ claim_generation: GEN });
    api.failStateWhen(claim.run_id, (b) => b.status === "failed", { httpStatus: 409, runStatus: "running" });
    await runner(summaryExecutor(true), forge.gitlab, undefined, runnerOpts(outbox)).execute(claim);
    assertNothingPublished(claim.run_id, pushes, forge);
    assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), true);
    const fence = lastMessageSeq(claim.run_id);

    // The worker restarts: a new Outbox over the same root, then the boot terminal resolve.
    const restarted = new Outbox(options);
    await restarted.init();
    assert.deepEqual(
      restarted.listPendingTerminals().map((p) => [p.run_id, p.claim_generation]),
      [[claim.run_id, GEN]],
      "the restarted store offers the refused report",
    );
    const idle = { execute: async () => {}, recoveryInventoryPending: async () => false } as unknown as RunRunner;
    const worker = new Worker(
      { workerName: "w1", workerTemplate: "base", gapFillMax: 100, outboxTerminalMaxBytes: 1 << 20 } as unknown as Config,
      client,
      idle,
      { execute: async () => {} } as unknown as ChatRunner,
      { execute: async () => {} } as unknown as JudgeRunner,
      { execute: async () => {} } as unknown as ReviewRunner,
      nullLogger(),
      () => ({ ok: true, missing: [] }),
      restarted,
    );
    await (worker as unknown as { resolveBootTerminals(signal: AbortSignal): Promise<void> })
      .resolveBootTerminals(new AbortController().signal);

    assert.equal(restarted.hasPendingTerminal(claim.run_id, GEN), false, "the boot replay retired the journal");
    const replayed = failedWires(claim.run_id).at(-1)!;
    assertUnverifiedBody(replayed, true);
    assert.equal(replayed.claim_generation, GEN, "the replay is stamped with the original generation");
    assert.equal(replayed.messages_through_seq, fence);
    const applied = api.states.filter((s) => s.runId === claim.run_id && s.body.status === "failed");
    assert.equal(applied.length, 1, "exactly one failed report was applied");
    assert.equal(pushes.count(), 0, "the replay publishes nothing");
  });

  it("no-outbox retry: the generic-failure resend keeps origin, reason and report_md and sends no fence", async () => {
    client.protocolFeatures = ["terminal_fence"];
    const forge = fakeGitlab();
    const pushes = countPushes();
    // Arm the 503s at the moment of the finalize decision so the earlier running reports are
    // unaffected; the terminal send exhausts its three attempts and the 4th call (the
    // generic-failure resend) succeeds.
    unknownDiff(() => api.failStateNext(3, 503));
    const claim = issuesClaim({ claim_generation: GEN });
    await runner(summaryExecutor(true), forge.gitlab).execute(claim);

    assertNothingPublished(claim.run_id, pushes, forge);
    const wires = failedWires(claim.run_id);
    assert.equal(wires.length, 4, "three failed attempts, then the resend");
    for (const w of wires) {
      assertUnverifiedBody(w, true);
      assert.ok(!("messages_through_seq" in w), "a no-outbox send carries no fence");
    }
    const applied = api.states.filter((s) => s.runId === claim.run_id && s.body.status === "failed");
    assert.equal(applied.length, 1);
    assertUnverifiedBody(applied[0]!.body, true);
    assertNoSummaryInMessages(claim.run_id);
  });

  it("reserve exhausted with a pending message tail: the unjournaled send still carries origin and the fence", async () => {
    client.protocolFeatures = ["terminal_fence"];
    const forge = fakeGitlab();
    const pushes = countPushes();
    const { outbox } = await mkOutbox(enospcTerminalWrite);
    unknownDiff();
    const claim = issuesClaim({ claim_generation: GEN });
    api.answerStateOnce(claim.run_id, (b) => b.status === "failed", {
      httpStatus: 409, runStatus: "running", gateRevision: 0, reason: "messages_pending",
    });
    await runner(summaryExecutor(true), forge.gitlab, undefined, runnerOpts(outbox)).execute(claim);

    assertNothingPublished(claim.run_id, pushes, forge);
    assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), false, "nothing could be journaled");
    const fence = lastMessageSeq(claim.run_id);
    const wires = failedWires(claim.run_id);
    assert.ok(wires.length >= 1);
    for (const w of wires) {
      assertUnverifiedBody(w, true);
      assert.equal(w.messages_through_seq, fence, "every unjournaled send is fenced at the emitted tail");
    }
    assertNoSummaryInMessages(claim.run_id);
  });

  it("custody: the applied journaled failure drives the recovery capture for the committed work", async () => {
    client.protocolFeatures = ["terminal_fence"];
    const forge = fakeGitlab();
    const pushes = countPushes();
    const { outbox } = await mkOutbox();
    const { coord, root } = makeRecoveryCoordinator(new FakeRecoveryClient(), new FakeRecoveryGit());
    tmpRoots.push(root);
    const captures: Array<{ attemptedHeadSha?: string; closureMint?: string }> = [];
    const capture = coord.captureAndUpload.bind(coord);
    coord.captureAndUpload = async (input) => {
      captures.push({ attemptedHeadSha: input.attemptedHeadSha, closureMint: input.closureMint });
      return capture(input);
    };
    unknownDiff();
    const claim = issuesClaim({ claim_generation: GEN });
    await runner(summaryExecutor(true), forge.gitlab, undefined, { ...runnerOpts(outbox), recovery: coord }).execute(claim);

    assertNothingPublished(claim.run_id, pushes, forge);
    const applied = api.states.filter((s) => s.runId === claim.run_id && s.body.status === "failed");
    assert.equal(applied.length, 1);
    assert.equal(outbox.hasPendingTerminal(claim.run_id, GEN), false, "the applied report retired the journal");
    assert.ok(captures.length >= 1, "the committed work is captured for recovery");
    const barePath = git.barePathFor(claim.repo.clone_url);
    const tip = await git.trackingTip(barePath, `uzi/prompt-${claim.run_id}`);
    assert.ok(tip, "the committed head is in the worker bare");
    assert.ok(
      captures.every((c) => c.attemptedHeadSha === undefined || c.attemptedHeadSha === tip),
      "any head the capture names is the run's pinned head",
    );
  });
});

describe("canonicalizeTerminalBody on the unverified failure (#5157)", () => {
  const body = {
    status: "failed",
    fail_origin: PROMPT_PUBLICATION_UNVERIFIED,
    failure_reason: REASON_ISSUES_PROMPT_DIFF_UNKNOWN,
    report_md: REDACTED_SUMMARY,
  };

  it("under a tiny cap, keeps status and fail_origin and drops failure_reason and report_md whole", () => {
    const out = canonicalizeTerminalBody(body, 16);
    assert.deepEqual(out, { status: "failed", fail_origin: PROMPT_PUBLICATION_UNVERIFIED });
  });

  it("never truncates: each over-cap field is whole or absent, and a roomy cap keeps both", () => {
    for (const cap of [16, 64, 100, 120, 160, 200]) {
      const out = canonicalizeTerminalBody(body, cap);
      assert.equal(out.status, "failed");
      assert.equal(out.fail_origin, PROMPT_PUBLICATION_UNVERIFIED);
      for (const k of ["failure_reason", "report_md"] as const) {
        assert.ok(out[k] === undefined || out[k] === body[k], `${k} at cap ${cap} is whole or absent`);
      }
    }
    assert.deepEqual(canonicalizeTerminalBody(body, 1 << 20), body);
  });
});
