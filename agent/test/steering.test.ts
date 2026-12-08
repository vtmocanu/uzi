import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  SteeringChannel,
  ChatSteering,
  PauseNowSignal,
  CredentialSwitchSignal,
  type PlanVerdict,
} from "../src/steering.js";
import { RequestError, type WorkerClient } from "../src/client.js";
import type { UserInput } from "../src/protocol.js";
import { buildAgentGuardHook, NESTED_AGENT_TOOL } from "../src/guardrails.js";
import type { HookInput } from "@anthropic-ai/claude-agent-sdk";
import { nullLogger, stopStartedChannels, withReceipts } from "./helpers.js";

/** Issue #1800: follow-up outcomes and chat messages now carry the input id; most tests here
 *  assert only the kind and text, so they compare it with the id stripped. */
function noId<T extends object>(o: T): Omit<T, "id"> {
  const { id: _id, ...rest } = o as T & { id?: unknown };
  return rest;
}

// The steering channel is the single /inputs poller; it routes verdicts,
// follow-ups, and cancel. Driven with a scripted getInputs — no live server.

// Issue #1663: stop every started channel after each test, even one whose assertion threw.
afterEach(stopStartedChannels);

function fakeClient(batches: UserInput[][]): WorkerClient {
  let i = 0;
  // PRD #1247 M5: getInputs now returns { inputs, credentialSwitch? }; the poller reads `.inputs`.
  return withReceipts({ getInputs: async () => ({ inputs: batches[i++] ?? [] }) } as unknown as WorkerClient);
}


// Every input gets a fresh id, as real run_user_inputs rows do (issue #1660: follow-ups are
// de-duplicated by id, so a shared constant id would read as one repeated row).
let nextInputId = 1;
const inp = (kind: UserInput["kind"], body?: string): UserInput => ({ id: nextInputId++, kind, body: body ?? null });
const tick = (ms = 10): Promise<void> => new Promise((r) => setTimeout(r, ms));
/** Issue #1604: a revise verdict carries its input id (the re-gate settles it); these cases
 *  compare the rest of the verdict. */
const withoutId = (v: PlanVerdict): PlanVerdict => {
  if (v.kind !== "revise") return v;
  const { inputId: _inputId, ...rest } = v;
  return rest;
};

function makeChannel(batches: UserInput[][], cancel = new AbortController()): { ch: SteeringChannel; cancel: AbortController } {
  const ch = new SteeringChannel(fakeClient(batches), "run-1", 1, nullLogger(), cancel);
  return { ch, cancel };
}

describe("D2b cancellation observation", () => {
  it("API cancellation is sticky without observer recursion or input receipts", async () => {
    let observations = 0;
    const cancel = new AbortController();
    const ch = new SteeringChannel(fakeClient([]), "run-1", 1, nullLogger(), cancel, {
      onCancel: () => { observations++; },
    });
    cancel.abort(new PauseNowSignal());
    ch.abortLifecycle(new PauseNowSignal());
    ch.rearmLifecycle();
    const lifecycle = ch.lifecycleSignal();
    ch.markCancelled();
    ch.markCancelled();
    assert.equal(ch.isCancelled(), true);
    assert.equal(observations, 0);
    ch.abortLifecycle();
    ch.rearmLifecycle();
    assert.equal(ch.lifecycleSignal(), lifecycle);
    assert.equal(lifecycle.aborted, true);
    assert.deepEqual(await ch.awaitVerdict(), { kind: "cancel" });
  });

  it("first observer runs after sticky cancel before abort listeners", async () => {
    const cancel = new AbortController();
    const events: string[] = [];
    const ch = new SteeringChannel(fakeClient([[inp("cancel")]]), "run-1", 1, nullLogger(), cancel, {
      onCancel: () => { assert.equal(ch.isCancelled(), true); events.push("observe"); },
    });
    cancel.signal.addEventListener("abort", () => events.push("model"));
    ch.lifecycleSignal().addEventListener("abort", () => events.push("lifecycle"));
    ch.start();
    await ch.awaitVerdict();
    assert.deepEqual(events, ["observe", "model", "lifecycle"]);
    await ch.stop();
  });

  it("throwing cancellation observer still stops model and lifecycle", async () => {
    const cancel = new AbortController();
    const ch = new SteeringChannel(fakeClient([[inp("cancel")]]), "run-1", 1, nullLogger(), cancel, {
      onCancel: () => { throw new Error("observer fixture"); },
    });
    ch.start();
    for (let n = 0; n < 100 && !cancel.signal.aborted; n++) await tick(1);
    assert.equal(ch.isCancelled(), true);
    assert.equal(cancel.signal.aborted, true);
    assert.equal(ch.lifecycleSignal().aborted, true);
    await ch.stop();
  });
});

describe("#2493 terminal lifecycle", () => {
  it("identity survives pause rearm and recoverable switch; terminal abort keeps first reason", () => {
    const { ch } = makeChannel([[]]);
    const signal = ch.terminalLifecycleSignal();
    ch.abortLifecycle(new PauseNowSignal(), false);
    ch.rearmLifecycle();
    assert.equal(ch.terminalLifecycleSignal(), signal);
    assert.equal(signal.aborted, false, "owner/wall pause must not poison terminal signal");
    ch.abortLifecycle(new CredentialSwitchSignal(), false);
    ch.rearmLifecycle();
    assert.equal(ch.terminalLifecycleSignal(), signal);
    assert.equal(signal.aborted, false, "recoverable switch must not poison terminal signal");
    ch.requestDiskStop();
    assert.equal(signal.aborted, false, "disk pause must not poison terminal signal");
    const reason = new Error("terminal fixture");
    ch.abortLifecycle(reason);
    ch.abortLifecycle(new Error("later reason"));
    ch.rearmLifecycle();
    assert.equal(ch.terminalLifecycleSignal(), signal);
    assert.equal(signal.reason, reason, "terminal abort preserves first reason");
  });

  it("production owner cancel aborts stable terminal signal after pause", async () => {
    const { ch } = makeChannel([[inp("pause", "now")], [inp("pause_cancel")], [inp("cancel")]]);
    const terminal = ch.terminalLifecycleSignal();
    ch.start();
    for (let n = 0; n < 300 && !ch.isCancelled(); n++) await tick();
    assert.equal(ch.isCancelled(), true);
    assert.equal(terminal.aborted, true, "cancel writer aborts terminal signal");
    await ch.stop();
  });
});

describe("SteeringChannel", () => {
  it("resolves the gate verdict on approve_plan", async () => {
    const { ch } = makeChannel([[inp("approve_plan")]]);
    ch.start();
    const v = await ch.awaitVerdict();
    // An approve with no body carries an ABSENT selection parse (PRD #37): the
    // executor resolves it to the run's default source.
    assert.deepStrictEqual(v, { kind: "approve", selection: { status: "absent" } } satisfies PlanVerdict);
    await ch.stop();
  });

  it("resolves reject with the input body as the reason (defaulted when blank)", async () => {
    const { ch } = makeChannel([[inp("reject_plan", "do it differently")]]);
    ch.start();
    assert.deepStrictEqual(await ch.awaitVerdict(), { kind: "reject", reason: "do it differently" });
    await ch.stop();

    const { ch: ch2 } = makeChannel([[inp("reject_plan", "")]]);
    ch2.start();
    assert.deepStrictEqual(await ch2.awaitVerdict(), { kind: "reject", reason: "plan rejected" });
    await ch2.stop();
  });

  it("buffers a verdict that arrives before the gate asks (no lost wakeup)", async () => {
    const { ch } = makeChannel([[inp("approve_plan")]]);
    ch.start();
    await tick(); // let the poll consume + buffer the verdict first
    assert.deepStrictEqual(await ch.awaitVerdict(), { kind: "approve", selection: { status: "absent" } });
    await ch.stop();
  });

  it("aborts the cancel controller AND resolves a cancel verdict on cancel", async () => {
    const { ch, cancel } = makeChannel([[inp("cancel")]]);
    ch.start();
    assert.deepStrictEqual(await ch.awaitVerdict(), { kind: "cancel" });
    assert.strictEqual(cancel.signal.aborted, true);
    await ch.stop();
  });

  it("queues follow-ups FIFO for injection between turns", async () => {
    const { ch } = makeChannel([[inp("follow_up", "first"), inp("follow_up", "second")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.pullFollowUp()?.body, "first");
    assert.strictEqual(ch.pullFollowUp()?.body, "second");
    assert.strictEqual(ch.pullFollowUp()?.body, undefined);
    await ch.stop();
  });

  it("survives a poll error and keeps polling", async () => {
    let calls = 0;
    const client = {
      getInputs: async () => {
        calls++;
        if (calls === 1) throw new Error("transient");
        return { inputs: calls === 2 ? [inp("approve_plan")] : [] };
      },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(withReceipts(client), "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    assert.deepStrictEqual(await ch.awaitVerdict(), { kind: "approve", selection: { status: "absent" } });
    await ch.stop();
  });
});

// PRD #1190 M2 — the owner-requested pause. `pause` sets the sticky pauseMode and, for the
// `now` mode ONLY, aborts the in-flight turn via PauseNowSignal (DISTINCT from cancel, which
// uses the default AbortError and fails the run). `pause_cancel` clears the flag; the claim
// seeds it on resume. The actual park BOUNDARY is decided server-side (the running-report ACK),
// so the channel only carries the request/mode and the `now` abort.
describe("SteeringChannel — pause (PRD #1190 M2)", () => {
  it("route('pause','milestone') sets pauseMode and does NOT abort the turn", async () => {
    const { ch, cancel } = makeChannel([[inp("pause", "milestone")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.getPauseMode(), "milestone", "the milestone mode is recorded");
    assert.strictEqual(cancel.signal.aborted, false, "a milestone pause must NOT abort the in-flight turn");
    await ch.stop();
  });

  it("route('pause','now') aborts the turn with a PauseNowSignal, NOT the cancel error", async () => {
    const { ch, cancel } = makeChannel([[inp("pause", "now")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.getPauseMode(), "now", "the now mode is recorded");
    assert.strictEqual(cancel.signal.aborted, true, "a now pause drops the in-flight turn");
    // The abort REASON is a PauseNowSignal — this is what lets the executor park rather than
    // fail: a cancel aborts the same controller with the default AbortError (a DOMException),
    // which must remain distinguishable from a pause.
    assert.ok(
      cancel.signal.reason instanceof PauseNowSignal,
      `the abort reason must be a PauseNowSignal, got ${String(cancel.signal.reason)}`,
    );
    assert.ok(
      !(cancel.signal.reason instanceof DOMException),
      "a now pause must NOT abort with the default AbortError the cancel path uses",
    );
    await ch.stop();
  });

  it("a bare 'pause' body defaults to the milestone (non-destructive) mode", async () => {
    const { ch, cancel } = makeChannel([[inp("pause")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.getPauseMode(), "milestone", "an absent body defaults to milestone");
    assert.strictEqual(cancel.signal.aborted, false, "the default mode does not abort");
    await ch.stop();
  });

  it("route('pause_cancel') clears a pending pauseMode", async () => {
    // Both in ONE batch (routed in order: pause sets the flag, pause_cancel clears it), so the
    // assertion does not race the poll cadence.
    const { ch } = makeChannel([[inp("pause", "milestone"), inp("pause_cancel")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.getPauseMode(), null, "pause_cancel (routed after the pause) withdraws it");
    await ch.stop();
  });

  it("seedPauseRequested reconstructs the flag from the claim on resume (no fresh input)", () => {
    const { ch } = makeChannel([[]]);
    assert.strictEqual(ch.getPauseMode(), null, "no pause pending on a fresh channel");
    ch.seedPauseRequested("now");
    assert.strictEqual(ch.getPauseMode(), "now", "the claim's pause_mode seeds the sticky flag");
  });

  it("seedPauseRequested ignores an unrecognised mode (leaves the flag null)", () => {
    const { ch } = makeChannel([[]]);
    ch.seedPauseRequested("garbage");
    assert.strictEqual(ch.getPauseMode(), null, "a garbage mode never sets a pause");
    ch.seedPauseRequested(undefined);
    assert.strictEqual(ch.getPauseMode(), null, "an absent mode never sets a pause");
  });

  it("a now pause after a cancel does not double-abort (cancel already won, it is terminal)", async () => {
    const { ch, cancel } = makeChannel([[inp("cancel")], [inp("pause", "now")]]);
    ch.start();
    await tick();
    assert.strictEqual(cancel.signal.aborted, true, "cancel aborted the controller");
    const reasonAfterCancel = cancel.signal.reason;
    await tick();
    // The pause routes and records its mode, but must NOT re-abort an already-aborted controller
    // (an AbortController cannot be reset) — the cancel reason stands.
    assert.strictEqual(cancel.signal.reason, reasonAfterCancel, "the cancel abort reason is not clobbered");
    assert.ok(
      !(cancel.signal.reason instanceof PauseNowSignal),
      "cancel remains the terminal outcome; the later now pause does not overwrite it",
    );
    await ch.stop();
  });

  // PRD #1190 rework (N2): the sticky cancel flag is exposed via isCancelled() so the executor can
  // re-check it at each loop boundary — a cancel that lands after the shared controller was spent by
  // a `now` pause is still honored because this durable flag records it.
  it("isCancelled() reports the sticky cancel flag", async () => {
    const { ch } = makeChannel([[inp("cancel")]]);
    assert.strictEqual(ch.isCancelled(), false, "no cancel seen on a fresh channel");
    ch.start();
    await tick();
    assert.strictEqual(ch.isCancelled(), true, "a cancel input sets the sticky flag");
    await ch.stop();
  });

  // PRD #1190 rework (N2): onPauseNow is a RE-ARMABLE interrupt invoked on EVERY `now` pause, so a
  // second `now` after the shared controller is already aborted still fires it — this is what lets
  // the executor drop the restarted turn on a second `now`.
  it("onPauseNow fires on every now pause, even after the controller is already aborted", async () => {
    // Two `now` pauses in separate batches; the controller aborts on the FIRST and cannot re-abort,
    // so the second `now` can only be delivered by the re-armable interrupt.
    const { ch, cancel } = makeChannel([[inp("pause", "now")], [inp("pause", "now")]]);
    let fired = 0;
    ch.onPauseNow(() => {
      fired++;
    });
    ch.start();
    await tick(30); // let both batches route (pollMs=1)
    assert.strictEqual(cancel.signal.aborted, true, "the first now pause aborted the shared controller");
    assert.strictEqual(
      fired,
      2,
      "the interrupt fired for BOTH now pauses — re-armed even after the controller was already spent",
    );
    await ch.stop();
  });

  // A `milestone` pause must NOT fire the pause-now interrupt (only `now` drops the turn).
  it("onPauseNow does NOT fire for a milestone pause", async () => {
    const { ch } = makeChannel([[inp("pause", "milestone")]]);
    let fired = 0;
    ch.onPauseNow(() => {
      fired++;
    });
    ch.start();
    await tick();
    assert.strictEqual(fired, 0, "a milestone pause never drops the in-flight turn");
    await ch.stop();
  });
});

// PRD #1809 D4 — the hard disk-pressure layer's worker-local `disk` stop. requestDiskStop() drops
// the in-flight turn exactly like a `now`/`wall` pause and records mode "disk", which the executor
// routes to the data_volume_full disk park. It is not an owner pause: no input clears or replaces it,
// and it is never seeded from a claim.
describe("SteeringChannel — disk stop (PRD #1809 D4)", () => {
  it("requestDiskStop() aborts the turn with a PauseNowSignal, fires the re-armable interrupt, and records 'disk'", () => {
    const { ch, cancel } = makeChannel([[]]);
    let fired = 0;
    ch.onPauseNow(() => {
      fired++;
    });
    ch.requestDiskStop();
    assert.strictEqual(ch.getPauseMode(), "disk");
    assert.ok(cancel.signal.reason instanceof PauseNowSignal, "the turn drop is a pause-now abort, not a cancel");
    assert.strictEqual(fired, 1);
    ch.requestDiskStop();
    assert.strictEqual(fired, 1, "idempotent");
  });

  it("a disk stop interrupts work entered after a now pause spent the shared controller", async () => {
    const { ch, cancel } = makeChannel([[inp("pause", "now")]]);
    let interrupts = 0;
    let restartedWork: AbortController | undefined;
    ch.onPauseNow(() => {
      interrupts++;
      restartedWork?.abort();
    });
    ch.start();
    for (let n = 0; n < 300 && interrupts === 0; n++) await tick();
    assert.strictEqual(interrupts, 1, "the first now pause spent the shared controller");
    assert.strictEqual(cancel.signal.aborted, true);
    assert.strictEqual(ch.lifecycleSignal().aborted, true);
    ch.rearmLifecycle();
    assert.strictEqual(ch.lifecycleSignal().aborted, false, "the continued flight can checkpoint again");
    restartedWork = new AbortController();
    assert.strictEqual(restartedWork.signal.aborted, false, "restarted work entered before disk pressure");
    ch.requestDiskStop();
    assert.strictEqual(ch.lifecycleSignal().aborted, true, "disk pressure stops the rearmed checkpoint lifecycle");
    assert.strictEqual(interrupts, 2, "the disk interrupt fired after the first abort");
    assert.strictEqual(restartedWork.signal.aborted, true, "the entered restarted work was stopped");
    assert.strictEqual(ch.getPauseMode(), "disk");
    await ch.stop();
  });

  it("an owner pause or pause_cancel arriving after it neither clears nor replaces the disk stop", async () => {
    const { ch } = makeChannel([[inp("pause", "now"), inp("pause", "milestone"), inp("pause_cancel")]]);
    ch.requestDiskStop();
    ch.start();
    await tick();
    assert.strictEqual(ch.getPauseMode(), "disk");
    await ch.stop();
  });

  it("is never seeded from a claim", () => {
    const { ch } = makeChannel([[]]);
    ch.seedPauseRequested("disk");
    assert.strictEqual(ch.getPauseMode(), null);
  });
});

// PRD #1497 M2 — the wall-clock park. The sweep files a system-authored `pause` input whose body is
// "wall". It aborts the in-flight turn EXACTLY like `now` (so the run parks in seconds, not at the
// next milestone), records mode "wall", and is STICKY-STICKY: `pause_cancel` cannot clear it (only
// clearWallMode after a refused wall_park, or the park landing, does). The mode is read via
// getPauseMode(); the PauseNowSignal that drops the turn carries no mode.
describe("SteeringChannel — wall park (PRD #1497 M2)", () => {
  it("route('pause','wall') aborts the turn with a PauseNowSignal (like now) and records mode 'wall'", async () => {
    const { ch, cancel } = makeChannel([[inp("pause", "wall")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.getPauseMode(), "wall", "the wall mode is recorded");
    assert.strictEqual(cancel.signal.aborted, true, "a wall pause drops the in-flight turn like a now pause");
    assert.ok(
      cancel.signal.reason instanceof PauseNowSignal,
      `the abort reason must be a PauseNowSignal, got ${String(cancel.signal.reason)}`,
    );
    await ch.stop();
  });

  it("onPauseNow fires for a wall pause (it drops the in-flight turn, like now)", async () => {
    const { ch } = makeChannel([[inp("pause", "wall")]]);
    let fired = 0;
    ch.onPauseNow(() => {
      fired++;
    });
    ch.start();
    await tick();
    assert.strictEqual(fired, 1, "a wall pause drops the in-flight turn via the re-armable interrupt");
    await ch.stop();
  });

  it("seedPauseRequested('wall') seeds the sticky wall mode (a re-claim with pause_pending + wall)", () => {
    const { ch } = makeChannel([[]]);
    assert.strictEqual(ch.getPauseMode(), null, "no pause pending on a fresh channel");
    ch.seedPauseRequested("wall");
    assert.strictEqual(ch.getPauseMode(), "wall", "the claim's pause_mode='wall' seeds the sticky flag");
  });

  it("pause_cancel does NOT clear a pending 'wall' mode (the system's involuntary park is not the owner's to withdraw)", async () => {
    // pause (wall) then pause_cancel in ONE batch: the pause sets wall, the pause_cancel must NOT clear it.
    const { ch } = makeChannel([[inp("pause", "wall"), inp("pause_cancel")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.getPauseMode(), "wall", "pause_cancel cannot withdraw a wall park");
    await ch.stop();
  });

  it("clearWallMode() clears a 'wall' mode but a following owner pause survives; it is a no-op with no wall pending", () => {
    const { ch } = makeChannel([[]]);
    ch.seedPauseRequested("wall");
    ch.clearWallMode();
    assert.strictEqual(ch.getPauseMode(), null, "clearWallMode cleared the wall mode (refused wall_park path)");
    // clearWallMode on a NON-wall mode is a no-op (only wall is cleared).
    ch.seedPauseRequested("now");
    ch.clearWallMode();
    assert.strictEqual(ch.getPauseMode(), "now", "clearWallMode leaves a non-wall mode intact");
  });
});

// PRD #1247 M5b — the held-state credential switch. A `credential_switch {generation}` field rides
// EVERY /inputs response (incl. an empty one). The channel acts on it ONLY when the generation
// matches THIS claim's (claimGeneration): it records the pending switch, trips the shared controller
// with a CredentialSwitchSignal reason (DISTINCT from a cancel), invokes the re-armable interrupt,
// and rejects any parked gate/answer/follow-up waiter (a run idling at the gate/question/follow-up
// has no live SDK turn to abort). A mismatched generation targets a superseded claim and is ignored.
describe("SteeringChannel — credential switch (PRD #1247 M5b)", () => {
  // A client whose getInputs yields scripted { inputs?, credentialSwitch? } batches (min-clamped so
  // the last batch repeats every subsequent tick, modelling the signal riding EVERY poll).
  function switchClient(
    batches: Array<{ inputs?: UserInput[]; credentialSwitch?: { generation: number } }>,
  ): WorkerClient {
    let i = 0;
    return {
      getInputs: async () => {
        const b = batches[Math.min(i, batches.length - 1)] ?? {};
        i++;
        return { inputs: b.inputs ?? [], credentialSwitch: b.credentialSwitch };
      },
    } as unknown as WorkerClient;
  }

  it("fires on a matching generation: records the pending switch, aborts WITH a CredentialSwitchSignal reason, and interrupts", async () => {
    const cancel = new AbortController();
    let interrupts = 0;
    const ch = new SteeringChannel(
      switchClient([{ credentialSwitch: { generation: 7 } }]),
      "run-1",
      1,
      nullLogger(),
      cancel,
      { claimGeneration: 7 },
    );
    ch.onCredentialSwitch(() => {
      interrupts++;
    });
    ch.start();
    for (let n = 0; n < 300 && ch.pendingCredentialSwitch() === undefined; n++) await tick();
    assert.strictEqual(ch.pendingCredentialSwitch(), 7, "the pending switch generation is recorded");
    assert.strictEqual(cancel.signal.aborted, true, "the shared controller is aborted");
    assert.ok(
      cancel.signal.reason instanceof CredentialSwitchSignal,
      "aborted WITH a CredentialSwitchSignal reason (so the executor maps it to a switch, not a cancel)",
    );
    // Let several more matching polls run: the fire is idempotent (once per pending switch).
    await tick(20);
    assert.strictEqual(interrupts, 1, "the re-armable interrupt fires exactly once, not every tick");
    await ch.stop();
  });

  it("BLOCKING-3: rearmCredentialSwitch re-opens the trip so a LATER same-generation signal fires again", async () => {
    const cancel = new AbortController();
    let interrupts = 0;
    const ch = new SteeringChannel(
      switchClient([{ credentialSwitch: { generation: 7 } }]), // re-offered on EVERY poll
      "run-1",
      1,
      nullLogger(),
      cancel,
      { claimGeneration: 7 },
    );
    ch.onCredentialSwitch(() => {
      interrupts++;
    });
    ch.start();
    for (let n = 0; n < 300 && ch.pendingCredentialSwitch() === undefined; n++) await tick();
    assert.strictEqual(interrupts, 1, "the switch tripped once");
    await tick(20);
    assert.strictEqual(interrupts, 1, "and stays tripped-once while pending (the once-only guard drops repeats)");
    // A give-up whose clear the server POSITIVELY confirmed re-arms the channel. The SAME-generation
    // signal — a re-request the owner makes on the STILL-OPEN claim, whose generation is pinned to
    // claim_generation for the claim's lifetime — is still offered on every poll and must trip AGAIN.
    // Without the re-arm the once-only guard would drop every subsequent signal for the claim forever.
    ch.rearmCredentialSwitch();
    assert.strictEqual(ch.pendingCredentialSwitch(), undefined, "rearm clears the pending switch");
    for (let n = 0; n < 300 && interrupts < 2; n++) await tick();
    assert.strictEqual(interrupts, 2, "the re-armed channel fires the switch again on the next matching poll");
    assert.strictEqual(ch.pendingCredentialSwitch(), 7, "and re-records the pending generation");
    await ch.stop();
  });

  it("MAJOR-6: a signal inside a defer window is HELD (not tripped/aborting), then fires once the window closes", async () => {
    const cancel = new AbortController();
    let interrupts = 0;
    const ch = new SteeringChannel(
      switchClient([{ credentialSwitch: { generation: 7 } }]), // re-offered every poll
      "run-1",
      1,
      nullLogger(),
      cancel,
      { claimGeneration: 7 },
    );
    ch.onCredentialSwitch(() => {
      interrupts++;
    });
    // Open a defer window BEFORE the poll loop can trip (the executor opens it around a revision turn).
    ch.beginCredentialSwitchDefer();
    ch.start();
    await tick(30); // several polls inside the window
    assert.strictEqual(ch.pendingCredentialSwitch(), undefined, "inside the defer window the switch is NOT recorded (no pending set)");
    assert.strictEqual(interrupts, 0, "inside the defer window the re-armable interrupt does NOT fire");
    assert.strictEqual(cancel.signal.aborted, false, "inside the defer window the current turn is NOT aborted");
    // Close the window: the same-generation signal, still offered every poll, now trips.
    ch.endCredentialSwitchDefer();
    for (let n = 0; n < 300 && ch.pendingCredentialSwitch() === undefined; n++) await tick();
    assert.strictEqual(ch.pendingCredentialSwitch(), 7, "once the window closes the switch trips at the next matching poll");
    assert.strictEqual(interrupts, 1, "and the interrupt fires exactly once");
    await ch.stop();
  });

  it("does NOT act on a switch whose generation does not match this claim (a superseded claim)", async () => {
    const cancel = new AbortController();
    let interrupts = 0;
    const ch = new SteeringChannel(
      switchClient([{ credentialSwitch: { generation: 5 } }]),
      "run-1",
      1,
      nullLogger(),
      cancel,
      { claimGeneration: 7 },
    );
    ch.onCredentialSwitch(() => {
      interrupts++;
    });
    ch.start();
    await tick(20);
    assert.strictEqual(ch.pendingCredentialSwitch(), undefined, "a mismatched generation is ignored");
    assert.strictEqual(cancel.signal.aborted, false, "the controller is NOT aborted for a stale signal");
    assert.strictEqual(interrupts, 0, "the interrupt never fires for a stale signal");
    await ch.stop();
  });

  it("rejects a parked plan-gate waiter with a CredentialSwitchSignal (idle at the gate — no live turn to abort)", async () => {
    const ch = new SteeringChannel(
      switchClient([{ credentialSwitch: { generation: 7 } }]),
      "run-1",
      1,
      nullLogger(),
      new AbortController(),
      { claimGeneration: 7 },
    );
    // Park the gate waiter BEFORE starting the poll loop, so the switch deterministically rejects an
    // already-parked waiter (the gate-switch case, D13: no SDK turn is running at the gate).
    const parked = ch.awaitVerdict();
    ch.start();
    await assert.rejects(parked, (e) => e instanceof CredentialSwitchSignal);
    await ch.stop();
  });

  it("rejects a parked answer waiter (a run idling at an ask_user question) with a CredentialSwitchSignal", async () => {
    const ch = new SteeringChannel(
      switchClient([{ credentialSwitch: { generation: 7 } }]),
      "run-1",
      1,
      nullLogger(),
      new AbortController(),
      { claimGeneration: 7 },
    );
    const parked = ch.awaitAnswer("q-1");
    ch.start();
    await assert.rejects(parked, (e) => e instanceof CredentialSwitchSignal);
    await ch.stop();
  });

  it("rejects a parked interactive follow-up waiter (a task run idling between turns) with a CredentialSwitchSignal", async () => {
    // The audit flagged the follow-up waiter as untested for the switch: an interactive task run
    // parked at awaitFollowUp has no live SDK turn to abort, so — like the gate and answer waiters —
    // the parked promise itself must reject with a CredentialSwitchSignal so the executor's
    // follow-up-wait switch handling (runThroughSwitch) can release or re-park it.
    const ch = new SteeringChannel(
      switchClient([{ credentialSwitch: { generation: 7 } }]),
      "run-1",
      1,
      nullLogger(),
      new AbortController(),
      { claimGeneration: 7 },
    );
    const parked = ch.awaitFollowUp(60_000);
    ch.start();
    await assert.rejects(parked, (e) => e instanceof CredentialSwitchSignal);
    await ch.stop();
  });
});

// issue #559 M2: the channel tracks the highest follow_up input id it has already DELIVERED
// to the executor (getLastDeliveredFollowUpId) — the wake-guard watermark the runner reports
// as open_followup_id at the interactive park. Buffering a follow-up does NOT advance it; only
// delivery (the takeFollowUp shift) does, which is what keeps it stable across the park
// report's DB round-trip.
describe("SteeringChannel — last-delivered follow-up watermark (issue #559)", () => {
  const inpId = (kind: UserInput["kind"], id: number, body?: string): UserInput => ({
    id,
    kind,
    body: body ?? null,
  });

  it("threads the input id through route/follow_up; pullFollowUp advances the watermark to the delivered id", async () => {
    // Mutation: drop the `id` param on route() (or store body only) → the queue loses the id
    // and the watermark can never advance past 0.
    const { ch } = makeChannel([
      [inpId("follow_up", 3, "a"), inpId("follow_up", 7, "b")],
    ]);
    ch.start();
    await tick(); // poll consumes + buffers both — buffering must NOT advance the watermark
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 0, "buffered, not delivered");
    assert.strictEqual(ch.pullFollowUp()?.body, "a");
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 3, "advanced to the first delivered id");
    assert.strictEqual(ch.pullFollowUp()?.body, "b");
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 7, "advanced to the second delivered id");
    assert.strictEqual(ch.pullFollowUp()?.body, undefined);
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 7, "an empty pull leaves it unchanged");
    await ch.stop();
  });

  it("awaitFollowUp's drain-after-arm advances the watermark; buffering alone does NOT (the race property)", async () => {
    // The race the whole feature closes: a follow-up merely BUFFERED (consumed by the poll loop
    // while no waiter is armed) must not move the watermark, so a report in flight cannot fold
    // it in. Only arming + delivering it advances the watermark. Mutation: make pullFollowUp/
    // awaitFollowUp shift `this.followUps` directly instead of via takeFollowUp → delivery no
    // longer advances the watermark and the final assert reddens.
    const { ch } = makeChannel([[inpId("follow_up", 12, "task")]]);
    ch.start();
    await tick(); // buffered, no waiter armed yet
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 0, "a buffered follow-up does not advance it");
    const outcome = await ch.awaitFollowUp(60_000); // immediate-return branch drains the buffer
    assert.deepStrictEqual(noId(outcome), { kind: "followup", body: "task" });
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 12, "delivery advanced it");
    await ch.stop();
  });

  it("serviceFollowUp (poll-loop delivery to a parked waiter) advances the watermark", async () => {
    // The third delivery site: the waiter is armed BEFORE the first poll routes, so the follow-up
    // is delivered from serviceFollowUp (post-route), not the immediate-return branch. Mutation:
    // leave serviceFollowUp shifting `this.followUps` directly → the watermark stays 0.
    const { ch } = makeChannel([[inpId("follow_up", 9, "y")]]);
    ch.start();
    const parked = ch.awaitFollowUp(60_000); // arm before the first poll routes anything
    const outcome = await parked;
    assert.deepStrictEqual(noId(outcome), { kind: "followup", body: "y" });
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 9, "serviceFollowUp advanced it");
    await ch.stop();
  });

  it("the watermark is monotone (Math.max) across out-of-order delivered ids", async () => {
    // A lower id delivered after a higher one must NOT regress the watermark. Mutation: replace
    // Math.max(...) with a plain assignment in takeFollowUp → the second pull drops it to 4.
    // Issue #1673 routes one batch in id order, so the lower id arrives in a later batch.
    const { ch } = makeChannel([[inpId("follow_up", 10, "hi")], [inpId("follow_up", 4, "lo")]]);
    ch.start();
    await tick();
    assert.strictEqual(ch.pullFollowUp()?.body, "hi");
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 10);
    await tick(30);
    assert.strictEqual(ch.pullFollowUp()?.body, "lo");
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 10, "a lower delivered id never regresses it");
    await ch.stop();
  });
});

// PRD #1416 M2: the worker-authoritative safety-steer slot. It originates IN-PROCESS (the
// runner's divergence detection), never from a server input, so it is entirely separate from the
// follow-up machinery — not routed, no input id, no wake-guard watermark, and invisible to the
// follow-up-outcome peek (D3). These drive the slot directly; no poll loop is needed.
describe("SteeringChannel — worker-authoritative safety steer (PRD #1416 M2)", () => {
  it("push then pull returns the steer and clears the slot", () => {
    const { ch } = makeChannel([]);
    ch.pushSafetySteer("restore the published tip as an ancestor");
    assert.strictEqual(ch.pullSafetySteer(), "restore the published tip as an ancestor");
    assert.strictEqual(ch.pullSafetySteer(), undefined, "the slot is cleared after one pull");
  });

  it("pushing twice keeps the latest (a later arm overwrites an unconsumed one)", () => {
    const { ch } = makeChannel([]);
    ch.pushSafetySteer("first");
    ch.pushSafetySteer("second");
    assert.strictEqual(ch.pullSafetySteer(), "second");
    assert.strictEqual(ch.pullSafetySteer(), undefined);
  });

  it("pulling an empty slot returns undefined", () => {
    const { ch } = makeChannel([]);
    assert.strictEqual(ch.pullSafetySteer(), undefined);
  });

  it("does NOT advance the follow-up watermark and does NOT make hasPendingFollowUpOutcome true (D3)", () => {
    // The whole point of D3: the worker steer must not corrupt the follow-up wake-guard. Mutation:
    // routing the steer through the follow-up queue (push → this.followUps) would advance the
    // watermark and flip hasPendingFollowUpOutcome, reddening both asserts.
    const { ch } = makeChannel([]);
    ch.pushSafetySteer("worker guidance");
    assert.strictEqual(ch.getLastDeliveredFollowUpId(), 0, "the steer never touches the follow-up watermark");
    assert.strictEqual(ch.hasPendingFollowUpOutcome(), false, "the steer is not a follow-up outcome");
    // And it is still deliverable via its own slot, unaffected by the follow-up machinery.
    assert.strictEqual(ch.pullSafetySteer(), "worker guidance");
  });
});

// PRD #41: plan revision at the gate. The channel epoch-stamps every verdict/revise so
// one written against a stale plan version is discardable, and a revise both enqueues
// (FIFO) and wakes the gate.
describe("SteeringChannel — plan revision (PRD #41)", () => {
  /** A client whose input batches are pushed on demand, so a test can interleave epoch
   *  bumps between what the poll loop consumes. Returns [] until a batch is pushed.
   *
   *  `consumed()` is the deterministic replacement for a bare `tick()` between a `push`
   *  and the `bumpEpoch()` that must follow the consumption (issue #242). The poll loop
   *  routes (and epoch-stamps) a dispensed batch synchronously BEFORE it polls again, so
   *  any getInputs call after a dispense proves the previously dispensed batch was routed
   *  at the epoch that was current when it was dispensed. Awaiting `consumed()` therefore
   *  waits — with no fixed delay, so it holds under any CPU contention — until every batch
   *  pushed so far has been routed. A bare `tick(10)` only *assumed* that finished in 10ms;
   *  under load the input could be consumed AFTER the epoch bump and stamped one epoch too
   *  late, which is the flake this replaces. */
  function pushableClient(): {
    client: WorkerClient;
    push: (b: UserInput[]) => void;
    consumed: () => Promise<void>;
  } {
    const queue: UserInput[][] = [];
    let pushedBatches = 0; // non-empty batches pushed
    let routedBatches = 0; // non-empty batches the loop has dispensed AND routed
    let dispensedPending = false;
    let waiters: { need: number; resolve: () => void }[] = [];
    const settle = (): void => {
      waiters = waiters.filter((w) => {
        if (routedBatches >= w.need) {
          w.resolve();
          return false;
        }
        return true;
      });
    };
    const client = {
      getInputs: async () => {
        // Any poll after a dispense proves the prior dispensed batch was routed.
        if (dispensedPending) {
          dispensedPending = false;
          routedBatches++;
          settle();
        }
        const b = queue.shift();
        if (b && b.length) {
          dispensedPending = true;
          return { inputs: b };
        }
        return { inputs: [] };
      },
    } as unknown as WorkerClient;
    return {
      client,
      push: (b) => {
        if (b.length) pushedBatches++;
        queue.push(b);
      },
      consumed: () =>
        new Promise<void>((resolve) => {
          waiters.push({ need: pushedBatches, resolve });
          settle();
        }),
    };
  }

  it("routes revise_plan into a FIFO queue, one round per awaitGateEvent", async () => {
    const { ch } = makeChannel([[inp("revise_plan", "first"), inp("revise_plan", "second")]]);
    const e = ch.bumpEpoch();
    ch.start();
    assert.deepStrictEqual(withoutId(await ch.awaitGateEvent(e)), { kind: "revise", feedback: "first" } satisfies PlanVerdict);
    assert.deepStrictEqual(withoutId(await ch.awaitGateEvent(e)), { kind: "revise", feedback: "second" });
    await ch.stop();
  });

  it("a lone revise wakes a parked gate immediately (no verdict buffered)", async () => {
    const { ch } = makeChannel([[inp("revise_plan", "adjust the approach")]]);
    const e = ch.bumpEpoch();
    ch.start();
    // awaitGateEvent parks first (nothing buffered), then the routed revise wakes it.
    assert.deepStrictEqual(withoutId(await ch.awaitGateEvent(e)), { kind: "revise", feedback: "adjust the approach" });
    await ch.stop();
  });

  it("a current-epoch revise beats a buffered current-epoch approve ([revise, approve] batch)", async () => {
    // Both land in ONE batch at the same epoch. The gate must take the revision round —
    // approving the pre-feedback plan would defeat the point of the feedback.
    const { ch } = makeChannel([[inp("revise_plan", "please tweak"), inp("approve_plan")]]);
    const e = ch.bumpEpoch();
    ch.start();
    assert.deepStrictEqual(withoutId(await ch.awaitGateEvent(e)), { kind: "revise", feedback: "please tweak" });
    await ch.stop();
  });

  it("order within the batch does not matter: [approve, revise] still takes the revise, not the approve", async () => {
    // The gate is serviced once per poll batch (not per input), so an approve at the HEAD
    // of the batch can't resolve the gate before the trailing revise routes. Servicing
    // per-input would silently drop the revise (and still burn a server cap slot). The
    // approve is left buffered — proven stale at the next epoch — not consumed.
    const notices: string[] = [];
    const { client, push } = pushableClient();
    const ch = new SteeringChannel(withReceipts(client), "run-1", 1, nullLogger(), new AbortController(), { notify: (t) => notices.push(t) });
    const e = ch.bumpEpoch();
    ch.start();
    push([inp("approve_plan"), inp("revise_plan", "tweak it")]); // approve FIRST in the batch
    assert.deepStrictEqual(withoutId(await ch.awaitGateEvent(e)), { kind: "revise", feedback: "tweak it" });
    // The batched approve was buffered, not dropped: at the next epoch it is the stale
    // pre-feedback version and is discarded with a notice, and a fresh approve then lands.
    const e2 = ch.bumpEpoch();
    const p = ch.awaitGateEvent(e2);
    push([inp("approve_plan")]);
    assert.deepStrictEqual(await p, { kind: "approve", selection: { status: "absent" } });
    assert.ok(notices.some((n) => n.includes("Approval ignored")), notices.join("\n"));
    await ch.stop();
  });

  it("discards a PRIOR-epoch approve with a feed notice; a current-epoch approve lands", async () => {
    const notices: string[] = [];
    const { client, push, consumed } = pushableClient();
    const ch = new SteeringChannel(withReceipts(client), "run-1", 1, nullLogger(), new AbortController(), { notify: (t) => notices.push(t) });
    ch.bumpEpoch(); // epoch 1
    ch.start();
    push([inp("approve_plan")]); // consumed + buffered at epoch 1
    await consumed(); // deterministically wait until it is routed at epoch 1 (issue #242)
    const e2 = ch.bumpEpoch(); // the plan was revised; epoch 1 is now stale
    // The buffered epoch-1 approve is discarded (with a notice) the moment we await epoch 2.
    const p = ch.awaitGateEvent(e2);
    push([inp("approve_plan")]); // a fresh approve, stamped at epoch 2
    assert.deepStrictEqual(await p, { kind: "approve", selection: { status: "absent" } });
    assert.ok(notices.some((n) => n.includes("Approval ignored")), notices.join("\n"));
    await ch.stop();
  });

  it("discards a PRIOR-epoch reject with a verdict-specific feed notice (not 'Approval ignored')", async () => {
    // PRD #41 Decision 3: a stale REJECT is discarded exactly like a stale approve (only
    // cancel is epoch-exempt), but the feed wording must read correctly for a rejection.
    const notices: string[] = [];
    const { client, push, consumed } = pushableClient();
    const ch = new SteeringChannel(withReceipts(client), "run-1", 1, nullLogger(), new AbortController(), { notify: (t) => notices.push(t) });
    ch.bumpEpoch(); // epoch 1
    ch.start();
    push([inp("reject_plan", "no thanks")]); // consumed + buffered at epoch 1
    await consumed(); // deterministically wait until it is routed at epoch 1 (issue #242)
    const e2 = ch.bumpEpoch(); // the plan was revised; the epoch-1 reject is now stale
    const p = ch.awaitGateEvent(e2);
    push([inp("approve_plan")]); // a fresh approve at epoch 2 resolves the gate
    assert.deepStrictEqual(await p, { kind: "approve", selection: { status: "absent" } });
    assert.ok(notices.some((n) => n.includes("Rejection ignored")), notices.join("\n"));
    assert.ok(!notices.some((n) => n.includes("Approval ignored")), "reject must not read as an approval notice");
    await ch.stop();
  });

  it("discards a stale (prior-epoch) queued revise with a feed notice", async () => {
    const notices: string[] = [];
    const { client, push, consumed } = pushableClient();
    const ch = new SteeringChannel(withReceipts(client), "run-1", 1, nullLogger(), new AbortController(), { notify: (t) => notices.push(t) });
    ch.bumpEpoch(); // epoch 1
    ch.start();
    push([inp("revise_plan", "old feedback")]); // queued at epoch 1
    await consumed(); // deterministically wait until it is routed at epoch 1 (issue #242)
    const e2 = ch.bumpEpoch(); // plan moved on; the queued revise is now stale
    const p = ch.awaitGateEvent(e2); // drops the stale revise (with a notice), then parks
    push([inp("approve_plan")]); // fresh approve at epoch 2 resolves the gate
    assert.deepStrictEqual(await p, { kind: "approve", selection: { status: "absent" } });
    assert.ok(notices.some((n) => n.includes("Feedback ignored")), notices.join("\n"));
    await ch.stop();
  });

  it("cancel is epoch-exempt: it applies even when stamped at an older epoch", async () => {
    const cancel = new AbortController();
    const { client, push, consumed } = pushableClient();
    const ch = new SteeringChannel(withReceipts(client), "run-1", 1, nullLogger(), cancel);
    ch.bumpEpoch(); // epoch 1
    ch.start();
    push([inp("cancel")]); // seen at epoch 1
    await consumed(); // deterministically wait until the cancel is routed at epoch 1 (no wall-clock tick; issue #242)
    ch.bumpEpoch(); // epoch 2 — a stale approve would be dropped here, but cancel is exempt
    assert.deepStrictEqual(await ch.awaitGateEvent(2), { kind: "cancel" } satisfies PlanVerdict);
    assert.strictEqual(cancel.signal.aborted, true);
    await ch.stop();
  });
});

// ChatSteering (PRD #39 Decision 2): the chat lane's blocking await-next-follow-up.
// It owns the idle clock inside the poll loop, so a follow_up consumed on the same
// poll where idle would elapse is delivered, never dropped (team task #8).
describe("ChatSteering", () => {
  it("delivers a follow_up as a message", async () => {
    const ch = new ChatSteering(fakeClient([[inp("follow_up", "how does X work?")]]), "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "message", text: "how does X work?" });
    await ch.stop();
  });

  it("delivers a follow_up buffered during a turn (no waiter registered yet)", async () => {
    const ch = new ChatSteering(fakeClient([[inp("follow_up", "buffered")]]), "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    await tick(); // the poll consumes + buffers it while nobody is parked
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "message", text: "buffered" });
    await ch.stop();
  });

  it("idle-completes after idleMs of no input (source owns the idle clock)", async () => {
    let clock = 0;
    const ch = new ChatSteering(fakeClient([[]]), "chat-1", 1, nullLogger(), new AbortController(), { now: () => clock });
    ch.start();
    const p = ch.awaitFollowUp(50); // parked at clock=0
    await tick(); // several polls, clock still 0 → not idle
    clock = 500; // advance past idleMs
    assert.deepStrictEqual(await p, { kind: "idle" });
    await ch.stop();
  });

  it("does NOT drop a follow_up that races the idle tick (team task #8)", async () => {
    // The poll that returns the follow_up ALSO advances the clock past idleMs — idle
    // and a message are both "due" in the same poll. Because the poll loop routes then
    // services the waiter (message checked before idle), the message wins. There is no
    // separate idle timer that could have fired first, so the consumed input is never lost.
    let clock = 0;
    let calls = 0;
    const client = {
      getInputs: async () => {
        calls++;
        if (calls >= 3) {
          clock = 10_000; // idle window (50) long elapsed...
          return { inputs: [inp("follow_up", "raced-in")] }; // ...but a follow_up arrives THIS poll
        }
        return { inputs: [] };
      },
    } as unknown as WorkerClient;
    const ch = new ChatSteering(withReceipts(client), "chat-1", 1, nullLogger(), new AbortController(), { now: () => clock });
    ch.start();
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(50)), { kind: "message", text: "raced-in" });
    await ch.stop();
  });

  it("ends (and aborts the shared controller) on a cancel input — End chat", async () => {
    const cancel = new AbortController();
    const ch = new ChatSteering(fakeClient([[inp("cancel")]]), "chat-1", 1, nullLogger(), cancel);
    ch.start();
    assert.deepStrictEqual(await ch.awaitFollowUp(100000), { kind: "ended" });
    assert.strictEqual(cancel.signal.aborted, true, "cancel aborts the controller so a turn in flight also stops");
    await ch.stop();
  });

  it("settles a parked waiter with ended on stop() (worker shutdown)", async () => {
    const ch = new ChatSteering(fakeClient([[]]), "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    const p = ch.awaitFollowUp(100000); // parks (no input, huge idle)
    await tick();
    await ch.stop();
    assert.deepStrictEqual(await p, { kind: "ended" });
  });

  it("retries a failed GET before idle and delivers the follow-up", async () => {
    let gets = 0;
    const row = inp("follow_up", "after GET retry");
    const client = withReceipts({ getInputs: async () => {
      if (++gets === 1) throw Error("lost GET reply");
      return { inputs: gets === 2 ? [row] : [] };
    } } as unknown as WorkerClient);
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "message", text: "after GET retry" });
    await ch.stop();
    assert.ok(gets >= 2);
  });

  it("still services the idle deadline after a GET failure", async () => {
    let clock = 0;
    const client = { getInputs: async () => { clock = 100; throw Error("temporary GET failure"); } } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController(), { now: () => clock });
    const outcome = ch.awaitFollowUp(50);
    ch.start();
    assert.deepStrictEqual(await outcome, { kind: "idle" });
    await ch.stop();
  });

  it("holds one ACK batch through reply loss, routes every row in ID order, and drains on stop", async () => {
    const rows = [{ id: 8, kind: "follow_up", body: "eight" }, { id: 7, kind: "follow_up", body: "seven" }] as UserInput[];
    let gets = 0;
    let acks = 0;
    let applies = 0;
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: rows }; },
      ackInputs: async (_run: string, ids: number[], generation: number) => {
        assert.deepStrictEqual(ids, [8, 7]);
        assert.strictEqual(generation, 4);
        if (++acks === 1) throw Error("lost ACK reply");
        return { inputs: rows, active: true };
      },
      applyInputs: async (_run: string, ids: number[]) => { applies++; assert.deepStrictEqual(ids, [8, 7]); return { inputs: rows, active: true }; },
    } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController(), {}, 4);
    ch.start();
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "message", text: "seven" });
    assert.strictEqual(gets, 1);
    assert.strictEqual(applies, 0, "waiter was serviced before applied began");
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "message", text: "eight" });
    await ch.stop();
    assert.strictEqual(acks, 2);
    assert.strictEqual(applies, 1);
    assert.strictEqual(gets, 1);
  });

  it("delivers the follow-up before an applied reply is lost, then retries its held IDs", async () => {
    const row = inp("follow_up", "delivered once");
    let gets = 0;
    let applies = 0;
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: [row] }; },
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => {
        if (++applies === 1) { await gate; throw Error("lost applied reply"); }
        return { inputs: [row], active: true };
      },
    } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "message", text: "delivered once" });
      assert.strictEqual(applies, 0);
      const stopped = ch.stop();
      release();
      await stopped;
      assert.strictEqual(applies, 2);
      assert.strictEqual(gets, 1);
    } finally {
      release();
      await ch.stop();
    }
  });

  it("retries a lost applied reply without GET or rerouting, even after cancel and stop", async () => {
    const rows = [inp("follow_up", "first"), inp("cancel")];
    const cancel = new AbortController();
    let gets = 0;
    let applies = 0;
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: rows }; },
      ackInputs: async () => ({ inputs: rows, active: true }),
      applyInputs: async () => { if (++applies === 1) throw Error("lost applied reply"); return { inputs: rows, active: true }; },
    } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), cancel);
    ch.start();
    assert.deepStrictEqual(await ch.awaitFollowUp(100000), { kind: "ended" });
    assert.strictEqual(cancel.signal.aborted, true);
    await ch.stop();
    assert.strictEqual(applies, 2);
    assert.strictEqual(gets, 1);
  });

  it("keeps idle parked while a known follow-up ACK is uncertain", async () => {
    let clock = 0;
    const row = inp("follow_up", "raced");
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    let ackStarted = false;
    const client = {
      getInputs: async () => { clock = 100; return { receipts: true, inputs: [row] }; },
      ackInputs: async () => { ackStarted = true; await gate; return { inputs: [row], active: true }; },
      applyInputs: async () => ({ inputs: [row], active: true }),
    } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController(), { now: () => clock });
    const outcome = ch.awaitFollowUp(50);
    ch.start();
    try {
      while (!ackStarted) await tick(1);
      let settled = false;
      void outcome.then(() => { settled = true; });
      await tick(2);
      assert.strictEqual(settled, false);
      release();
      assert.deepStrictEqual(noId(await outcome), { kind: "message", text: "raced" });
    } finally {
      release();
      await ch.stop();
    }
  });

  it("fails the chat visibly when stop gives up a routed follow-up's APPLIED, so it does not complete", async () => {
    const row = inp("follow_up", "unapplied");
    let applies = 0;
    const client = {
      getInputs: async () => ({ receipts: true, inputs: [row] }),
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => { applies++; throw new RequestError("POST", "/inputs/applied", 503, "unavailable"); },
    } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "message", text: "unapplied" });
      await ch.stop();
      assert.ok(applies >= 1);
      assert.strictEqual(ch.unconfirmedInput(), "could not confirm your message was applied; please resend it");
      assert.strictEqual(ch.claimLost(), false, "nothing requeues a chat, so the loss must be visible, not silent");
    } finally {
      await ch.stop();
    }
  });

  it("fails the chat visibly when a routed follow-up's APPLIED fails 30 times on the active claim", async () => {
    const row = inp("follow_up", "never confirmed");
    let applies = 0;
    const client = {
      getInputs: async () => ({ receipts: true, inputs: [row] }),
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => { applies++; throw new RequestError("POST", "/inputs/applied", 503, "unavailable"); },
    } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "message", text: "never confirmed" });
      for (let i = 0; i < 500 && !ch.unconfirmedInput(); i++) await tick(2);
      assert.strictEqual(ch.unconfirmedInput(), "could not confirm your message was applied; please resend it");
      assert.strictEqual(ch.claimLost(), false);
      assert.strictEqual(applies, 30);
    } finally {
      await ch.stop();
    }
  });

  it("marks the claim lost when an APPLIED retry reports the claim inactive", async () => {
    const row = inp("follow_up", "applied then released");
    let applies = 0;
    const client = {
      getInputs: async () => ({ receipts: true, inputs: [row] }),
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => {
        // The first reply is lost after the commit; the retry sees the claim already released.
        if (++applies === 1) throw Error("lost applied reply");
        return { inputs: [row], active: false, reason: "released" };
      },
    } as unknown as WorkerClient;
    const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "message", text: "applied then released" });
      for (let i = 0; i < 200 && applies < 2; i++) await tick(2);
      await ch.stop();
      assert.strictEqual(ch.claimLost(), true);
    } finally {
      await ch.stop();
    }
  });

  it("ends an inactive ACK and a definitive applied 409 without another GET", async () => {
    for (const staleAt of ["ack", "applied"]) {
      const row = inp("follow_up", "stale");
      let gets = 0;
      let applies = 0;
      const client = {
        getInputs: async () => { gets++; return { receipts: true, inputs: [row] }; },
        ackInputs: async () => ({ inputs: [row], active: staleAt !== "ack" }),
        applyInputs: async () => { applies++; throw new RequestError("POST", "/inputs/applied", 409, JSON.stringify({ error: "fenced", reason: "stale" })); },
      } as unknown as WorkerClient;
      const ch = new ChatSteering(client, "chat-1", 1, nullLogger(), new AbortController());
      ch.start();
      await ch.stop();
      assert.strictEqual(ch.claimLost(), true);
      assert.strictEqual(gets, 1);
      assert.strictEqual(applies, staleAt === "ack" ? 0 : 1);
    }
  });
});

// Issue #1660: an operator follow-up is also a persistent RUN CONSTRAINT. The channel records it
// on receipt (it is already consumed server-side by then), independently of the lead's FIFO
// delivery, and the Agent guard attaches every recorded constraint to each later dispatch.
describe("SteeringChannel operator constraints (issue #1660)", () => {
  it("records follow-ups on receipt, in order, and keeps them after the lead's pull", async () => {
    const { ch } = makeChannel([[inp("follow_up", "  first  "), inp("follow_up", "   "), inp("revise_plan", "not a constraint")], [inp("follow_up", "second")]]);
    assert.deepStrictEqual(ch.operatorConstraints(), [], "nothing before any input is routed");
    ch.start();
    try {
      // Issue #2810: both poll batches must route first; a fixed 10 ms tick raced them under load.
      const routed = (): number => ch.operatorConstraints()?.length ?? 0;
      for (const deadline = Date.now() + 10_000; routed() < 2 && Date.now() < deadline; ) await tick(2);
      assert.ok(routed() >= 2, `both poll batches routed within 10 s; saw ${JSON.stringify(ch.operatorConstraints())}`);
      assert.deepStrictEqual(ch.operatorConstraints(), ["first", "second"], "trimmed, blanks and other kinds skipped");
      // The lead's delivery is unchanged and does not consume the constraint record.
      assert.strictEqual(ch.pullFollowUp()?.body, "first");
      assert.strictEqual(ch.pullFollowUp()?.body, "second");
      assert.deepStrictEqual(ch.operatorConstraints(), ["first", "second"]);
    } finally {
      await ch.stop();
    }
  });

  it("returns a copy: a caller cannot rewrite the run's constraints", async () => {
    const { ch } = makeChannel([[inp("follow_up", "keep")]]);
    ch.start();
    try {
      await tick();
      (ch.operatorConstraints() as string[]).push("injected");
      assert.deepStrictEqual(ch.operatorConstraints(), ["keep"]);
    } finally {
      await ch.stop();
    }
  });

  it("acceptance: a follow-up received after run start reaches a later dispatch and no earlier one", async () => {
    const queue: UserInput[][] = [];
    const client = { getInputs: async () => ({ inputs: queue.shift() ?? [] }) } as unknown as WorkerClient;
    const ch = new SteeringChannel(withReceipts(client), "run-1", 1, nullLogger(), new AbortController());
    const hook = buildAgentGuardHook(["reviewer", "auditor"], nullLogger(), () => ch.operatorConstraints());
    const dispatch = async (subagent_type: string): Promise<string> => {
      const out = (await hook({
        session_id: "s",
        transcript_path: "/t",
        cwd: "/w",
        hook_event_name: "PreToolUse",
        tool_name: NESTED_AGENT_TOOL,
        tool_input: { subagent_type, prompt: `${subagent_type} task` },
        tool_use_id: "tu",
      } as HookInput)) as { hookSpecificOutput?: { updatedInput?: { prompt?: string } } };
      return out.hookSpecificOutput?.updatedInput?.prompt ?? "";
    };
    const rule = "never execute a string containing kill; screen strings only";

    ch.start();
    try {
      await tick();
      const early = await dispatch("reviewer");
      assert.strictEqual(early, "reviewer task", "dispatch before the follow-up is unchanged");

      queue.push([inp("follow_up", rule)]);
      await tick();
      const late = await dispatch("auditor");
      assert.ok(late.startsWith("auditor task\n\n"));
      assert.ok(late.includes(rule), "dispatch after the follow-up carries it");
      // A later dispatch still carries it after the lead consumed its own copy.
      assert.strictEqual(ch.pullFollowUp()?.body, rule);
      assert.ok((await dispatch("reviewer")).includes(rule), "persistent for the rest of the run");
    } finally {
      await ch.stop();
    }
  });
});

// Issue #1660: a re-claim starts a fresh channel, so the worker seeds it with the follow-ups
// earlier claims consumed (GET /follow-ups) before the first dispatch.
describe("SteeringChannel.seedOperatorConstraints (issue #1660)", () => {
  const withId = (id: number, kind: UserInput["kind"], body: string | null): UserInput => ({ id, kind, body });

  it("seeds consumed follow-ups ahead of live ones, follow_up only, blanks skipped, in server (id) order", async () => {
    const { ch } = makeChannel([[withId(20, "follow_up", "live")]]);
    ch.seedOperatorConstraints([
      withId(4, "follow_up", "earlier"),
      withId(9, "follow_up", " later "),
      withId(6, "revise_plan", "not a constraint"),
      withId(7, "follow_up", "   "),
      withId(8, "follow_up", null),
    ]);
    assert.deepStrictEqual(ch.operatorConstraints(), ["earlier", "later"]);
    ch.start();
    try {
      await tick();
      assert.deepStrictEqual(ch.operatorConstraints(), ["earlier", "later", "live"]);
      // Seeded constraints are NOT re-delivered to the lead: its FIFO holds only the live one.
      assert.strictEqual(ch.pullFollowUp()?.body, "live");
      assert.strictEqual(ch.pullFollowUp()?.body, undefined);
    } finally {
      await ch.stop();
    }
  });

  it("de-duplicates by input id between the seed and the live drain", async () => {
    const { ch } = makeChannel([[withId(5, "follow_up", "same row")]]);
    ch.seedOperatorConstraints([withId(5, "follow_up", "same row"), withId(5, "follow_up", "same row")]);
    ch.start();
    try {
      await tick();
      assert.deepStrictEqual(ch.operatorConstraints(), ["same row"]);
      assert.strictEqual(ch.pullFollowUp()?.body, "same row", "the lead still gets the live delivery");
    } finally {
      await ch.stop();
    }
  });
});

// Issue #1660: a claim whose earlier constraints could not be reloaded must not dispatch
// subagents without them: the channel reports them unavailable (null) until the run is retried.
describe("SteeringChannel.markOperatorConstraintsUnavailable (issue #1660)", () => {
  it("reports null, even after follow-ups arrive live", async () => {
    const { ch } = makeChannel([[inp("follow_up", "live")]]);
    ch.markOperatorConstraintsUnavailable();
    assert.strictEqual(ch.operatorConstraints(), null);
    ch.start();
    try {
      await tick();
      assert.strictEqual(ch.operatorConstraints(), null);
      assert.strictEqual(ch.pullFollowUp()?.body, "live", "the lead's delivery is unaffected");
    } finally {
      await ch.stop();
    }
  });
});

describe("input receipts", () => {
  const until = async (ready: () => boolean): Promise<void> => {
    for (let i = 0; i < 100 && !ready(); i++) await tick(2);
    assert.ok(ready(), "receipt operation reached");
  };
  it("retries one ACK batch before a newer GET and routes IDs in order", async () => {
    const rows: UserInput[] = [
      { id: 8, kind: "follow_up", body: "eight" },
      { id: 7, kind: "follow_up", body: "seven" },
    ];
    let gets = 0;
    let acks = 0;
    let applied = 0;
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: rows }; },
      ackInputs: async (_run: string, ids: number[]) => {
        acks++;
        assert.deepStrictEqual(ids, [8, 7]);
        if (acks === 1) throw Error("lost ACK reply");
        return { inputs: rows, active: true };
      },
      applyInputs: async () => { applied++; return { inputs: rows, active: true }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      await until(() => applied > 0);
      assert.strictEqual(ch.pullFollowUp()?.body, "seven");
      assert.strictEqual(ch.pullFollowUp()?.body, "eight");
      assert.strictEqual(ch.pullFollowUp()?.body, undefined);
      assert.ok(acks >= 2);
      assert.ok(applied >= 1);
      assert.ok(gets >= 1);
    } finally {
      await ch.stop();
    }
  });

  it("retries an uncertain applied receipt through stop", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "one" };
    let attempts = 0;
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const client = {
      getInputs: async () => ({ receipts: true, inputs: [row] }),
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => {
        attempts++;
        if (attempts === 1) { await gate; throw Error("lost apply reply"); }
        return { inputs: [row], active: true };
      },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    const stopped = ch.stop();
    release();
    await stopped;
    assert.ok(attempts >= 2);
  });

  it("routes the full ACK in ID order and services a waiter before apply", async () => {
    const rows: UserInput[] = [
      { id: 8, kind: "follow_up", body: "eight" },
      { id: 7, kind: "follow_up", body: "seven" },
    ];
    let applyCalls = 0;
    let releaseApply!: () => void;
    const applyGate = new Promise<void>((resolve) => { releaseApply = resolve; });
    const client = {
      getInputs: async () => ({ receipts: true, inputs: rows }),
      ackInputs: async () => ({ inputs: rows, active: true }),
      applyInputs: async () => { applyCalls++; await applyGate; return { inputs: rows, active: true }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "followup", body: "seven" });
      assert.strictEqual(applyCalls, 0, "the waiter is serviced before apply begins");
      assert.strictEqual(ch.pullFollowUp()?.body, "eight");
      assert.strictEqual(ch.pullFollowUp()?.body, undefined);
    } finally {
      releaseApply();
      await ch.stop();
    }
  });

  it("retries a lost apply reply with the same IDs and never routes twice", async () => {
    const rows: UserInput[] = [{ id: 7, kind: "follow_up", body: "seven" }];
    let gets = 0;
    let acks = 0;
    const appliedIds: number[][] = [];
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: gets === 1 ? rows : [] }; },
      ackInputs: async () => { acks++; return { inputs: rows, active: true }; },
      applyInputs: async (_run: string, ids: number[]) => {
        appliedIds.push([...ids]);
        if (appliedIds.length === 1) throw Error("lost apply reply");
        return { inputs: rows, active: true };
      },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      await until(() => appliedIds.length >= 1);
      await ch.awaitReceiptSettlement();
      assert.deepStrictEqual(appliedIds, [[7], [7]]);
      assert.strictEqual(acks, 1);
      assert.strictEqual(gets, 1, "no GET precedes settlement");
      assert.strictEqual(ch.pullFollowUp()?.body, "seven");
      assert.strictEqual(ch.pullFollowUp()?.body, undefined);
    } finally {
      await ch.stop();
    }
  });

  it("keeps idle parked when GET holds a follow-up and ACK is uncertain", async () => {
    let clock = 0;
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    let ackCalls = 0;
    let releaseAck!: () => void;
    const ackGate = new Promise<void>((resolve) => { releaseAck = resolve; });
    const client = {
      getInputs: async () => { clock = 100; return { receipts: true, inputs: [row] }; },
      ackInputs: async () => {
        ackCalls++;
        if (ackCalls === 1) { await ackGate; throw Error("lost ACK reply"); }
        return { inputs: [row], active: true };
      },
      applyInputs: async () => ({ inputs: [row], active: true }),
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { now: () => clock });
    const outcome = ch.awaitFollowUp(50);
    ch.start();
    try {
      await tick();
      let settled = false;
      void outcome.then(() => { settled = true; });
      assert.strictEqual(settled, false);
      releaseAck();
      assert.deepStrictEqual(noId(await outcome), { kind: "followup", body: "seven" });
    } finally {
      releaseAck();
      await ch.stop();
    }
  });

  it("routes nothing from a switch_pending ACK, keeps polling and does not cancel the flight", async () => {
    // A pending credential switch: the rows belong to the next claim, and the switch signal on a
    // later GET releases this one. A local cancel would report the run cancelled mid-switch.
    const row: UserInput = { id: 7, kind: "cancel", body: null };
    let gets = 0;
    let applied = 0;
    let acked = 0;
    const cancel = new AbortController();
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: gets === 1 ? [row] : [] }; },
      ackInputs: async () => { acked++; return { inputs: [row], active: false, reason: "switch_pending" }; },
      applyInputs: async () => { applied++; return { inputs: [row], active: true }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel);
    ch.start();
    try {
      await until(() => gets >= 3);
      await ch.awaitReceiptSettlement();
      assert.strictEqual(acked, 1);
      assert.strictEqual(applied, 0);
      assert.strictEqual(cancel.signal.aborted, false, "the inactive batch's cancel was not routed");
      assert.strictEqual(ch.isCancelled(), false);
    } finally {
      await ch.stop();
    }
  });

  it("rejects a malformed ACK row and retries the held IDs without routing it", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    let acks = 0;
    let gets = 0;
    let getsAtRetry = -1;
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: gets === 1 ? [row] : [] }; },
      ackInputs: async (_run: string, ids: number[]) => {
        assert.deepStrictEqual(ids, [7]);
        acks++;
        if (acks === 1) return { inputs: [{ id: 7, kind: "follow_up", body: 42 }], active: true };
        getsAtRetry = gets;
        return { inputs: [row], active: true };
      },
      applyInputs: async () => ({ inputs: [row], active: true }),
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      await until(() => acks === 2);
      assert.strictEqual(getsAtRetry, 1, "the retry reused the held ids without a newer GET");
      await tick();
      assert.strictEqual(ch.pullFollowUp()?.body, "seven", "routed once, from the well-formed receipt");
      assert.strictEqual(ch.pullFollowUp()?.body, undefined);
    } finally {
      await ch.stop();
    }
  });

  it("drops the batch on a switch_pending applied 409 and never routes a replay of it again", async () => {
    // A `now` pause fires the interrupt on every route, so a second route of the replayed row is
    // observable (follow-ups are also de-duplicated by the lead queue, so they would not show it).
    const row: UserInput = { id: 7, kind: "pause", body: "now" };
    let attempts = 0;
    let gets = 0;
    let interrupts = 0;
    const client = {
      // The claim is fenced and then reinstated (a failed credential switch): the same unapplied
      // row comes back on a later GET of this claim.
      getInputs: async () => { gets++; return { receipts: true, inputs: gets === 1 || gets === 3 ? [row] : [] }; },
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => {
        attempts++;
        // A switch is pending, then fails: the batch is dropped and later replayed on this claim.
        if (attempts === 1) throw new RequestError("POST", "/inputs/applied", 409, JSON.stringify({ error: "conflict", reason: "switch_pending" }));
        return { inputs: [row], active: true };
      },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.onPauseNow(() => { interrupts++; });
    ch.start();
    try {
      await until(() => attempts >= 2);
      await ch.awaitReceiptSettlement();
      assert.strictEqual(interrupts, 1, "the replayed row was applied, not rerouted");
    } finally {
      await ch.stop();
    }
  });

  it("#2493 ends the flight on a released or stale claim, from a 200 or a 409 receipt", async () => {
    for (const reason of ["released", "stale"]) {
      for (const via of ["200", "409"]) {
        const row: UserInput = { id: 7, kind: "approve_plan", body: null };
        let gets = 0;
        const cancel = new AbortController();
        const client = {
          getInputs: async () => { gets++; return { receipts: true, inputs: [row] }; },
          ackInputs: async () => {
            if (via === "409") throw new RequestError("POST", "/inputs/ack", 409, JSON.stringify({ error: "fenced", reason }));
            return { inputs: [row], active: false, reason };
          },
          applyInputs: async () => { throw Error("a fenced batch must not apply"); },
        } as unknown as WorkerClient;
        const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel);
        ch.abortLifecycle(new PauseNowSignal(), false);
        ch.rearmLifecycle();
        const terminal = ch.terminalLifecycleSignal();
        const gate = ch.awaitVerdict();
        ch.start();
        try {
          await assert.rejects(gate, (err: Error) => err.name === "ClaimFencedSignal", `${reason} via ${via}`);
          assert.equal(terminal.aborted, true);
          assert.equal((terminal.reason as Error).name, "ClaimFencedSignal");
          ch.rearmLifecycle();
          assert.equal(ch.terminalLifecycleSignal(), terminal);
          assert.strictEqual((cancel.signal.reason as Error).name, "ClaimFencedSignal");
          assert.strictEqual(ch.isCancelled(), false, "the fenced batch's inputs were not routed");
          await assert.rejects(ch.awaitFollowUp(100_000), (err: Error) => err.name === "ClaimFencedSignal", "a later park fails at once");
          const settled = gets;
          await tick(20);
          assert.strictEqual(gets, settled, "the old flight stopped polling");
        } finally {
          await ch.stop();
        }
      }
    }
  });

  it("keeps a switch_pending flight parked and delivers the batch once the claim is active again", async () => {
    const row: UserInput = { id: 7, kind: "approve_plan", body: null };
    let acks = 0;
    const cancel = new AbortController();
    const client = {
      getInputs: async () => ({ receipts: true, inputs: [row] }),
      ackInputs: async () => {
        acks++;
        // The first two ACKs race a pending credential switch, which then fails: the claim is active again.
        if (acks <= 2) throw new RequestError("POST", "/inputs/ack", 409, JSON.stringify({ error: "fenced", reason: "switch_pending" }));
        return { inputs: [row], active: true };
      },
      applyInputs: async () => ({ inputs: [row], active: true }),
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel);
    ch.start();
    try {
      assert.deepStrictEqual(await ch.awaitVerdict(), { kind: "approve", selection: { status: "absent" } });
      assert.ok(acks >= 3);
      assert.strictEqual(cancel.signal.aborted, false);
    } finally {
      await ch.stop();
    }
  });

  it("#2493 refuses a waiting report and later gate waits when APPLIED keeps failing on the active claim", async () => {
    for (const kind of ["approve_plan", "follow_up"] as const) {
      const row: UserInput = { id: 7, kind, body: kind === "follow_up" ? "seven" : null };
      let applies = 0;
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [row] }),
        ackInputs: async () => ({ inputs: [row], active: true }),
        applyInputs: async () => { applies++; throw new RequestError("POST", "/inputs/applied", 503, "unavailable"); },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
      ch.abortLifecycle(new PauseNowSignal(), false);
      ch.rearmLifecycle();
      const terminal = ch.terminalLifecycleSignal();
      ch.start();
      try {
        // The routed input reaches the executor, which then reports the resume.
        if (kind === "approve_plan") assert.strictEqual((await ch.awaitVerdict()).kind, "approve");
        else assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
        await assert.rejects(ch.awaitReceiptSettlement(), (err: Error) => err.name === "InputReceiptError",
          "the guarded report never goes out as if the input were applied");
        assert.strictEqual(applies, 30, "bounded on the active claim");
        assert.equal(terminal.aborted, true);
        assert.equal((terminal.reason as Error).name, "InputReceiptError");
        assert.equal(ch.claimFence(), undefined, "an unconfirmed receipt does not prove loss of the claim");
        const reason = terminal.reason;
        ch.rearmLifecycle();
        assert.equal(ch.terminalLifecycleSignal(), terminal);
        assert.equal(terminal.reason, reason);
        await assert.rejects(ch.awaitReceiptSettlement(), (err: Error) => err.name === "InputReceiptError");
        await assert.rejects(ch.awaitAnswer("q1"), (err: Error) => err.name === "InputReceiptError");
      } finally {
        await ch.stop();
      }
    }
  });

  it("retries an untyped 404 on ACK or APPLIED (an api pod without the route) instead of ending the flight", async () => {
    for (const at of ["ack", "applied"] as const) {
      const row: UserInput = { id: 7, kind: "approve_plan", body: null };
      let acks = 0;
      let applies = 0;
      const notFound = (path: string): RequestError => new RequestError("POST", path, 404, "404 page not found");
      const cancel = new AbortController();
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [row] }),
        ackInputs: async () => {
          if (at === "ack" && ++acks <= 2) throw notFound("/inputs/ack");
          return { inputs: [row], active: true };
        },
        applyInputs: async () => {
          if (at === "applied" && ++applies <= 2) throw notFound("/inputs/applied");
          return { inputs: [row], active: true };
        },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel);
      ch.start();
      try {
        assert.deepStrictEqual(await ch.awaitVerdict(), { kind: "approve", selection: { status: "absent" } }, at);
        await until(() => (at === "ack" ? acks : applies) >= 3);
        await ch.awaitReceiptSettlement();
        assert.strictEqual(ch.claimFence(), undefined, `${at}: an untyped 404 is not a fence`);
        assert.strictEqual(cancel.signal.aborted, false);
      } finally {
        await ch.stop();
      }
    }
  });

  it("gives up an applied receipt by elapsed time when the request hangs or is slow", async () => {
    for (const mode of ["hung", "slow"] as const) {
      const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
      let applies = 0;
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [row] }),
        ackInputs: async () => ({ inputs: [row], active: true }),
        applyInputs: async () => {
          applies++;
          // A hung request answers only at the client's HTTP timeout (here 500 ms, past the
          // 100 ms deadline); a slow one fails after 20 ms each time.
          await tick(mode === "hung" ? 500 : 20);
          throw new RequestError("POST", "/inputs/applied", 504, "timeout");
        },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { receiptDeadlineMs: 100 });
      ch.start();
      try {
        assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
        const started = Date.now();
        await assert.rejects(ch.awaitReceiptSettlement(), (err: Error) => err.name === "InputReceiptError", mode);
        assert.ok(Date.now() - started < 2_000, `${mode}: bounded by the deadline, not the attempt count`);
        assert.ok(applies < 30, `${mode}: gave up after ${applies} attempts`);
      } finally {
        await ch.stop();
      }
    }
  });

  it("rejects a settlement wait on a cancel or the report's own abort, so the report is not sent", async () => {
    for (const via of ["cancel", "report"] as const) {
      const row: UserInput = { id: 7, kind: "approve_plan", body: null };
      const cancel = new AbortController();
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [row] }),
        ackInputs: async () => ({ inputs: [row], active: true }),
        // Slow enough that only the abort can end the wait first.
        applyInputs: async () => { await tick(300); return { inputs: [row], active: true }; },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel);
      ch.start();
      try {
        await ch.awaitVerdict();
        await tick();
        const report = new AbortController();
        const waiting = ch.awaitReceiptSettlement(report.signal);
        const started = Date.now();
        (via === "cancel" ? cancel : report).abort();
        await assert.rejects(waiting, (err: Error) => err.name === "ReceiptWaitInterrupted", via);
        assert.ok(Date.now() - started < 200, `${via}: the abort ended the wait before the applied reply`);
        if (via === "report") {
          // The report's own signal, already aborted: refused at once while the receipt is uncertain.
          await assert.rejects(ch.awaitReceiptSettlement(report.signal), (err: Error) => err.name === "ReceiptWaitInterrupted");
        } else {
          // The shared controller aborts once and stays aborted; that stale abort says nothing
          // about a later report, which waits for the applied receipt and then goes out.
          await ch.awaitReceiptSettlement();
        }
      } finally {
        await ch.stop();
      }
    }
  });

  it("ends the flight on a typed 404 (reason stale) from ACK or APPLIED", async () => {
    for (const at of ["ack", "applied"] as const) {
      const row: UserInput = { id: 7, kind: at === "ack" ? "approve_plan" : "follow_up", body: at === "ack" ? null : "seven" };
      const typed = (path: string): RequestError =>
        new RequestError("POST", path, 404, JSON.stringify({ error: "run not found", reason: "stale" }));
      const cancel = new AbortController();
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [row] }),
        ackInputs: async () => {
          if (at === "ack") throw typed("/inputs/ack");
          return { inputs: [row], active: true };
        },
        applyInputs: async () => { throw typed("/inputs/applied"); },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel);
      ch.start();
      try {
        await until(() => ch.claimFence() !== undefined);
        assert.strictEqual(ch.claimFence(), "stale", at);
        assert.strictEqual((cancel.signal.reason as Error).name, "ClaimFencedSignal");
      } finally {
        await ch.stop();
      }
    }
  });

  it("gives up an ACK-phase batch at its attempt or time bound, so newer GETs flow", async () => {
    for (const bound of ["attempts", "deadline"] as const) {
      const row: UserInput = { id: 7, kind: "approve_plan", body: null };
      let gets = 0;
      let acks = 0;
      const client = {
        getInputs: async () => { gets++; return { receipts: true, inputs: [row] }; },
        ackInputs: async () => {
          acks++;
          // Attempts: fail fast. Deadline: each attempt takes 20 ms, past a 50 ms deadline.
          if (bound === "deadline") await tick(20);
          throw new RequestError("POST", "/inputs/ack", 503, "unavailable");
        },
        applyInputs: async () => { throw Error("an unACKed batch must not apply"); },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), {
        receiptDeadlineMs: bound === "deadline" ? 50 : 600_000,
      });
      ch.start();
      try {
        await until(() => gets >= 2);
        assert.ok(bound === "attempts" ? acks >= 30 : acks < 30, `${bound}: ${acks} ACK attempts before the next GET`);
        assert.strictEqual(ch.claimFence(), undefined, "an ACK bound drops the batch, it does not fence");
      } finally {
        await ch.stop();
      }
    }
  });

  it("after a declined `now` park, a later follow-up's report still waits for its APPLIED", async () => {
    // A `now` pause aborts the shared controller once; the park is declined and the turn restarts
    // with the controller still aborted. A follow-up routed afterwards must still hold its report.
    const pause: UserInput = { id: 7, kind: "pause", body: "now" };
    const followUp: UserInput = { id: 8, kind: "follow_up", body: "eight" };
    let gets = 0;
    let appliedFollowUp = false;
    const cancel = new AbortController();
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: gets === 1 ? [pause] : gets === 2 ? [followUp] : [] }; },
      ackInputs: async (_run: string, ids: number[]) => ({ inputs: ids[0] === 7 ? [pause] : [followUp], active: true }),
      applyInputs: async (_run: string, ids: number[]) => {
        if (ids[0] === 8) { await tick(150); appliedFollowUp = true; }
        return { inputs: ids[0] === 7 ? [pause] : [followUp], active: true };
      },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel);
    ch.start();
    try {
      await until(() => cancel.signal.aborted);
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "eight" });
      await ch.awaitReceiptSettlement();
      assert.strictEqual(appliedFollowUp, true, "the running report waited for the follow-up's APPLIED");
    } finally {
      await ch.stop();
    }
  });

  it("after a given-up credential switch, a later follow-up's report still waits for its APPLIED", async () => {
    // The switch trips the shared controller once; the give-up is confirmed and the flight continues
    // in place with the controller still aborted. A follow-up routed afterwards must hold its report.
    const followUp: UserInput = { id: 8, kind: "follow_up", body: "eight" };
    let gets = 0;
    let appliedFollowUp = false;
    const cancel = new AbortController();
    const client = {
      getInputs: async () => {
        gets++;
        if (gets === 1) return { receipts: true, inputs: [], credentialSwitch: { generation: 3 } };
        return { receipts: true, inputs: gets === 3 ? [followUp] : [] };
      },
      ackInputs: async () => ({ inputs: [followUp], active: true }),
      applyInputs: async () => { await tick(150); appliedFollowUp = true; return { inputs: [followUp], active: true }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: 3 });
    ch.start();
    try {
      await until(() => cancel.signal.aborted);
      assert.strictEqual((cancel.signal.reason as Error).name, "CredentialSwitchSignal");
      ch.rearmCredentialSwitch(); // the give-up's stamp-clear was confirmed; the flight continues
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "eight" });
      await ch.awaitReceiptSettlement();
      assert.strictEqual(appliedFollowUp, true, "the running report waited for the follow-up's APPLIED");
    } finally {
      await ch.stop();
    }
  });

  it("rejects a waiting report when APPLIED is refused with a definitive 4xx after routing", async () => {
    for (const refusal of [
      new RequestError("POST", "/inputs/applied", 409, JSON.stringify({ error: "conflict", reason: "" })),
      new RequestError("POST", "/inputs/applied", 400, "invalid input ids"),
    ]) {
      const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
      let release!: () => void;
      const gate = new Promise<void>((resolve) => { release = resolve; });
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [row] }),
        ackInputs: async () => ({ inputs: [row], active: true }),
        applyInputs: async () => { await gate; throw refusal; },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
      ch.start();
      try {
        assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
        await tick();
        const waiting = ch.awaitReceiptSettlement();
        release();
        await assert.rejects(waiting, (err: Error) => err.name === "InputReceiptError", `status ${refusal.status}`);
      } finally {
        release();
        await ch.stop();
      }
    }
  });

  it("routes a GET reply without the receipts marker at once, with no ACK or APPLIED (an older api pod)", async () => {
    const rows: UserInput[] = [{ id: 7, kind: "approve_plan", body: null }, { id: 8, kind: "follow_up", body: "eight" }];
    let gets = 0;
    const client = {
      getInputs: async () => { gets++; return { inputs: gets === 1 ? rows : [] }; },
      ackInputs: async () => { throw Error("a consume-on-read reply must not be ACKed"); },
      applyInputs: async () => { throw Error("a consume-on-read reply must not be applied"); },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.deepStrictEqual(await ch.awaitVerdict(), { kind: "approve", selection: { status: "absent" } });
      assert.strictEqual(ch.pullFollowUp()?.body, "eight");
      await ch.awaitReceiptSettlement();
    } finally {
      await ch.stop();
    }
  });

  it("takes the credential-switch path on a switch_pending APPLIED: the waiting report rejects with the switch signal", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    let gets = 0;
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: gets === 1 ? [row] : [] }; },
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => {
        await gate;
        throw new RequestError("POST", "/inputs/applied", 409, JSON.stringify({ error: "conflict", reason: "switch_pending" }));
      },
    } as unknown as WorkerClient;
    const cancel = new AbortController();
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: 4 });
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
      await tick();
      const waiting = ch.awaitReceiptSettlement();
      release();
      await assert.rejects(waiting, (err: Error) => err.name === "CredentialSwitchSignal",
        "the resume report must not go out unapplied, and must enter the switch path, not a failure");
      assert.strictEqual(ch.pendingCredentialSwitch(), 4, "the switch is tripped for this claim");
      assert.strictEqual((cancel.signal.reason as Error).name, "CredentialSwitchSignal");
      await ch.awaitReceiptSettlement(); // not sticky: the switch's own release report still goes out
      const seen = gets;
      await until(() => gets > seen);
      assert.strictEqual(ch.claimFence(), undefined);
    } finally {
      release();
      await ch.stop();
    }
  });

  it("gives up a routed receipt after a bounded number of applied attempts at stop", async () => {
    // A follow_up: since issue #1604 an approve_plan is applied only once a gate takes it.
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    let attempts = 0;
    const client = {
      getInputs: async () => ({ receipts: true, inputs: [row] }),
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => { attempts++; throw Error("api down"); },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    await until(() => attempts >= 1);
    await ch.stop();
    const atStop = attempts;
    await ch.awaitReceiptSettlement();
    await tick();
    assert.ok(atStop <= 1 + 3 + 1, `bounded applied attempts, got ${atStop}`);
    assert.strictEqual(attempts, atStop, "no attempt after stop returned");
  });

  it("holds a state report behind a routed batch until its applied receipt lands", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    let appliedDone = false;
    const client = {
      getInputs: async () => ({ receipts: true, inputs: [row] }),
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => { await gate; appliedDone = true; return { inputs: [row], active: true }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100000)), { kind: "followup", body: "seven" });
      let reported = false;
      const report = ch.awaitReceiptSettlement().then(() => { reported = true; });
      await tick();
      assert.strictEqual(reported, false, "the wake report waits for the applied receipt");
      release();
      await report;
      assert.strictEqual(appliedDone, true);
    } finally {
      release();
      await ch.stop();
    }
  });
});

describe("SteeringChannel — plan-gate receipts, round 3 (issue #1604)", () => {
  const settled = async (ready: () => boolean, ms = 1_000): Promise<boolean> => {
    const end = Date.now() + ms;
    while (!ready()) {
      if (Date.now() > end) return false;
      await tick(2);
    }
    return true;
  };
  const switchPending = (): RequestError =>
    new RequestError("POST", "/inputs/applied", 409, JSON.stringify({ error: "conflict", reason: "switch_pending" }));

  /** A receipt client over `rows`: the first GET returns them, later GETs return whatever is still
   *  unapplied (like the server), every ACK is active, and APPLIED answers through `apply`. */
  function receiptClient(rows: UserInput[], apply: (ids: number[]) => Promise<void> | void) {
    const applied = new Set<number>();
    const appliedCalls: number[][] = [];
    const acked: number[][] = [];
    const pick = (ids: number[]) => rows.filter((r) => ids.includes(r.id));
    const client = {
      getInputs: async () => ({ receipts: true, inputs: rows.filter((r) => !applied.has(r.id)) }),
      ackInputs: async (_run: string, ids: number[]) => { acked.push([...ids]); return { inputs: pick(ids), active: true }; },
      applyInputs: async (_run: string, ids: number[]) => {
        appliedCalls.push([...ids]);
        await apply(ids);
        for (const id of ids) applied.add(id);
        return { inputs: pick(ids), active: true };
      },
    } as unknown as WorkerClient;
    return { client, applied, appliedCalls, acked };
  }

  it("B1: an approve disposed of as stale is never applied, and a later GET neither re-ACKs nor re-notices it", async () => {
    const approve: UserInput = { id: 5, kind: "approve_plan", body: null };
    const { client, applied, appliedCalls, acked } = receiptClient([approve], () => undefined);
    const notices: string[] = [];
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { notify: (t) => notices.push(t) });
    ch.start();
    assert.ok(await settled(() => acked.length === 1), "the approve was read");
    await tick(20);
    const epoch = ch.bumpEpoch(); // a re-gate: the approve was sent against the previous plan version
    const verdict = ch.awaitGateEvent(epoch);
    let resolved = false;
    void verdict.then(() => { resolved = true; }, () => { resolved = true; });
    await tick(40);
    assert.equal(resolved, false, "the stale approve does not settle the new gate");
    assert.equal(notices.filter((n) => n.startsWith("Approval ignored")).length, 1, notices.join(" | "));
    assert.equal(acked.length, 1, "later GETs return the unapplied row but it is not ACKed again");
    await ch.stop();
    assert.equal(applied.has(5), false, "never applied, not even at stop");
    assert.ok(!appliedCalls.some((ids) => ids.includes(5)), "no APPLIED ever carried it");
  });

  it("B1: only an approve a gate TOOK is applied, and the report after it waits for that", async () => {
    const approve: UserInput = { id: 5, kind: "approve_plan", body: null };
    let release!: () => void;
    const gate = new Promise<void>((r) => { release = r; });
    const { client, applied } = receiptClient([approve], () => gate);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    try {
      assert.equal((await ch.awaitGateEvent(0)).kind, "approve");
      let reported = false;
      const report = ch.awaitReceiptSettlement().then(() => { reported = true; });
      await tick(20);
      assert.equal(reported, false, "the running report waits for the taken approve's APPLIED");
      release();
      await report;
      assert.ok(applied.has(5));
    } finally {
      release();
    }
  });

  it("B2: without a judgeable resume_plan_at every replayed approve/reject before the first gate is stale; a fresh one after it acts", async () => {
    const replayed: UserInput[] = [
      { id: 5, kind: "approve_plan", body: null },
      { id: 6, kind: "reject_plan", body: "no" },
    ];
    const rows = [...replayed];
    const { client, applied, acked } = receiptClient(rows, () => undefined);
    const notices: string[] = [];
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { notify: (t) => notices.push(t) });
    assert.equal(ch.setReplayCutoff("not-a-timestamp"), false, "an unparseable value is not a cutoff");
    ch.start();
    assert.ok(await settled(() => acked.length >= 1));
    assert.ok(await settled(() => applied.has(6)), "the stale reject is final and applied on its own");
    assert.equal(ch.takeResumedGateEvent(), undefined, "nothing replayed settles the resumed gate");
    // Issue #1604 round 4 (finding 6): the unjudged mode's own notice; "sent before this plan was
    // shown" could be false when the claim cannot say when its plan was shown.
    assert.equal(notices.filter((n) => n.startsWith("Could not confirm which plan this verdict was for")).length, 2, notices.join(" | "));
    // Round 4 (finding 1): the fail-closed window ends only once the replayed backlog is drained AND
    // the first gate is shown, so the runner's gate waits for delivery before it bumps.
    await ch.awaitInitialDelivery();
    const epoch = ch.bumpEpoch(); // the runner bumps this claim's first gate
    rows.push({ id: 7, kind: "approve_plan", body: null });
    const v = await ch.awaitGateEvent(epoch);
    assert.equal(v.kind, "approve", "an approve read after the first gate is shown settles it");
    assert.ok(await settled(() => applied.has(7)), "the taken approve is applied");
    await ch.stop();
    assert.equal(applied.has(5), false, "the replayed approve is never applied");
  });

  it("B2: an absent resume_plan_at still lets a replayed revise act (at-least-once)", async () => {
    const { client } = receiptClient([{ id: 5, kind: "revise_plan", body: "split it" }], () => undefined);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    assert.equal(ch.setReplayCutoff(undefined), false);
    ch.start();
    await ch.awaitInitialDelivery();
    assert.deepEqual(ch.takeResumedGateEvent(), { kind: "revise", feedback: "split it", inputId: 5 });
  });

  it("N3: a non-revise ready batch refused by a pending switch is parked and applied once the switch gives up", async () => {
    let refuse = true;
    const { client, applied, appliedCalls, acked } = receiptClient([{ id: 5, kind: "reject_plan", body: "late" }], () => {
      if (refuse) throw switchPending();
    });
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: 3 });
    ch.closeGate("approve"); // the reject arrives after the approve: final at once
    ch.start();
    assert.ok(await settled(() => appliedCalls.length >= 1), "the ready lane tried the reject");
    await ch.awaitReceiptSettlement(); // parked, not holding reports (the switch's release goes out)
    await tick(30);
    assert.equal(appliedCalls.length, 1, "parked: no retry while the switch is pending");
    refuse = false;
    ch.rearmCredentialSwitch(); // the switch gave up and the claim stays active
    assert.ok(await settled(() => applied.has(5)), "the parked reject is applied after the give-up");
    assert.deepEqual(appliedCalls.at(-1), [5], "by the ready lane, on its own");
    assert.equal(acked.length, 1, "parked rows are neither re-read nor re-ACKed while the switch is pending or after");
  });

  it("N3: every revise_plan id (empty, or disposed of on arrival) rides a revise-only APPLIED batch", async () => {
    let first = true;
    const rows: UserInput[] = [
      { id: 5, kind: "reject_plan", body: "late" },
      { id: 6, kind: "revise_plan", body: "  " },
      { id: 7, kind: "revise_plan", body: "too late" },
    ];
    const { client, applied, appliedCalls } = receiptClient(rows, () => {
      if (first) {
        first = false;
        throw new Error("api down"); // the lane retries after the poll interval, with all three ready
      }
    });
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.closeGate("approve");
    ch.start();
    assert.ok(await settled(() => [5, 6, 7].every((id) => applied.has(id))), JSON.stringify(appliedCalls));
    const revises = new Set([6, 7]);
    for (const ids of appliedCalls)
      assert.ok(ids.every((id) => revises.has(id)) || ids.every((id) => !revises.has(id)), `a mixed batch: ${JSON.stringify(appliedCalls)}`);
  });
});


describe("iteration capture pending-cancellation observation", () => {
  it("routes a consumed legacy batch FIFO and preserves cancel without ACK or APPLIED", async t => {
    const first = { ...inp("follow_up", "first"), created_at: "2026-11-01T00:00:00Z" };
    const cancelRow = inp("cancel");
    let unread = [first, cancelRow];
    let cancellations = 0;
    const legacy = {
      getInputs: async () => { const inputs = unread; unread = []; return { inputs }; },
      ackInputs: async () => assert.fail("legacy observation must not ACK"),
      applyInputs: async () => assert.fail("legacy observation must not mark APPLIED"),
      getRunOwnership: async () => assert.fail("legacy routing uses its existing consume-on-read contract"),
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(legacy, "run-1", 1, nullLogger(), new AbortController(), {
      claimGeneration: 3, onCancel: () => { cancellations++; },
    });
    const route = t.mock.method(ch as unknown as { route(...args: unknown[]): void }, "route");
    await ch.observePendingCancellation(new AbortController().signal);
    assert.equal(unread.length, 0, "the server already consumed this batch");
    assert.deepEqual(ch.pullFollowUp(), { id: first.id, body: "first" });
    assert.equal(ch.pullFollowUp(), undefined);
    assert.equal(ch.isCancelled(), true);
    assert.equal(cancellations, 1);
    assert.deepEqual(route.mock.calls.map(c => c.arguments.slice(0, 4)), [
      ["follow_up", "first", first.id, false], ["cancel", undefined, cancelRow.id, false],
    ]);
    assert.equal(route.mock.calls[0]!.arguments[4], first.created_at);
  });

  it("deduplicates repeated legacy rows and keeps follow-up order", async () => {
    const first = inp("follow_up", "first"), second = inp("follow_up", "second");
    let gets = 0;
    const legacy = {
      getInputs: async () => ({ inputs: ++gets === 1 ? [first] : [first, second] }),
      ackInputs: async () => assert.fail("legacy observation must not ACK"),
      applyInputs: async () => assert.fail("legacy observation must not mark APPLIED"),
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(legacy, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: 3 });
    const signal = new AbortController().signal;
    await ch.observePendingCancellation(signal);
    await ch.observePendingCancellation(signal);
    assert.equal(gets, 2);
    assert.deepEqual(ch.pullFollowUp(), { id: first.id, body: "first" });
    assert.deepEqual(ch.pullFollowUp(), { id: second.id, body: "second" });
    assert.equal(ch.pullFollowUp(), undefined);
  });

  for (const owner of ["current", "new_generation", "released"] as const) {
    it(`keeps receipt-mode ownership verification for ${owner}`, async () => {
      let ownershipReads = 0, cancellations = 0;
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [inp("cancel")] }),
        getRunOwnership: async () => { ownershipReads++; return {
          status: "running", claim_generation: owner === "new_generation" ? 4 : 3,
          claim_released: owner === "released",
        }; },
        ackInputs: async () => assert.fail("read-only receipt observation must not ACK"),
        applyInputs: async () => assert.fail("read-only receipt observation must not mark APPLIED"),
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), {
        claimGeneration: 3, onCancel: () => { cancellations++; },
      });
      await ch.observePendingCancellation(new AbortController().signal);
      assert.equal(ownershipReads, 1);
      assert.equal(ch.isCancelled(), owner === "current");
      assert.equal(cancellations, 0, "receipt observation leaves reporting/abort ownership with the capture join");
    });
  }

  for (const kind of ["stale", "invalid", "ended", "fenced"] as const) {
    it(`does not route a ${kind} observation`, async () => {
      const row = inp("cancel");
      const client = {
        getInputs: async () => ({ inputs: kind === "invalid" ? [{ ...row, id: -1 }] : [row], staleObservation: kind === "stale" }),
        getRunOwnership: async () => assert.fail("invalid observation must not read ownership"),
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: 3 });
      if (kind === "ended") ch.abortLifecycle(new Error("fixture lifecycle ended"));
      if (kind === "fenced") {
        (ch as unknown as { endFencedFlight(reason: string): void }).endFencedFlight("terminal_cancelled");
        assert.equal(ch.claimFence(), "terminal_cancelled");
      }
      await ch.observePendingCancellation(new AbortController().signal);
      assert.equal(ch.isCancelled(), false);
    });
  }
});

// issue #3780: the read-only authority the runner's tracking-repair admission predicate reads.
describe("issue #3780 ownershipRepairAuthority", () => {
  const fresh = (): SteeringChannel => new SteeringChannel(fakeClient([]), "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: 7 });
  type Private = { failReceipts(err: Error): void; endFencedFlight(reason: string): void };

  it("is true on a fresh channel and after a cooperative PauseNow (terminal=false)", () => {
    const ch = fresh();
    assert.equal(ch.ownershipRepairAuthority(), true);
    ch.abortLifecycle(new PauseNowSignal(), false);
    assert.equal(ch.ownershipRepairAuthority(), true);
    ch.rearmLifecycle();
    assert.equal(ch.ownershipRepairAuthority(), true);
  });

  it("is false after a credential-switch delivery and after its give-up", () => {
    const ch = fresh();
    ch.tripCredentialSwitch(7);
    assert.equal(ch.ownershipRepairAuthority(), false);
    ch.rearmCredentialSwitch();
    assert.equal(ch.ownershipRepairAuthority(), false, "a give-up leaves the shutdown stop aborted");
  });

  it("is false for a credential switch deferred in a defer window, which aborts only the shutdown stop", () => {
    const ch = fresh();
    ch.beginCredentialSwitchDefer();
    ch.tripCredentialSwitch(7);
    // Every other condition still holds, so only the shutdown stop revokes the authority.
    assert.equal(ch.pendingCredentialSwitch(), undefined, "the switch is deferred, not pending");
    assert.equal(ch.lifecycleSignal().aborted, false, "the lifecycle was not aborted");
    assert.equal(ch.isCancelled(), false);
    assert.equal(ch.ownershipRepairAuthority(), false);
  });

  it("is false after a terminal abort, also when it follows a cooperative pause", () => {
    const direct = fresh();
    direct.abortLifecycle(new Error("x"));
    assert.equal(direct.ownershipRepairAuthority(), false);
    const afterPause = fresh();
    afterPause.abortLifecycle(new PauseNowSignal(), false);
    assert.equal(afterPause.ownershipRepairAuthority(), true);
    afterPause.abortLifecycle();
    assert.equal(afterPause.ownershipRepairAuthority(), false);
  });

  it("is false after receipt failure, a claim fence, cancel, a disk stop and a worker shutdown", () => {
    const failed = fresh();
    (failed as unknown as Private).failReceipts(new Error("receipt"));
    assert.equal(failed.ownershipRepairAuthority(), false);
    const fenced = fresh();
    (fenced as unknown as Private).endFencedFlight("stale");
    assert.equal(fenced.ownershipRepairAuthority(), false);
    const cancelled = fresh();
    cancelled.markCancelled();
    assert.equal(cancelled.ownershipRepairAuthority(), false);
    const disk = fresh();
    disk.requestDiskStop();
    assert.equal(disk.ownershipRepairAuthority(), false);
    const shutdown = fresh();
    shutdown.workerShutdown(Date.now() + 1000);
    assert.equal(shutdown.ownershipRepairAuthority(), false);
  });
});

// #3953: a counted hold latches a credential switch instead of tripping it; the last close with
// service=true trips it synchronously.
describe("SteeringChannel — credential switch hold (#3953)", { timeout: 10_000 }, () => {
  const GEN = 7;
  const fresh = (): SteeringChannel => new SteeringChannel(fakeClient([]), "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
  type Private = { failReceipts(err: Error): void; endFencedFlight(reason: string): void };
  const settled = async (ready: () => boolean, ms = 1_000): Promise<boolean> => {
    const end = Date.now() + ms;
    while (!ready()) {
      if (Date.now() > end) return false;
      await tick(2);
    }
    return true;
  };
  const switchPending = (): RequestError =>
    new RequestError("POST", "/inputs/applied", 409, JSON.stringify({ error: "conflict", reason: "switch_pending" }));
  /** Receipt client over `rows`; APPLIED throws switch_pending while `state.refuse`. */
  function refusingClient(rows: UserInput[], gate?: Promise<void>) {
    const state = { refuse: true };
    const applied = new Set<number>();
    const appliedCalls: number[][] = [];
    const acked: number[][] = [];
    const pick = (ids: number[]) => rows.filter((r) => ids.includes(r.id));
    const client = {
      getInputs: async () => ({ receipts: true, inputs: rows.filter((r) => !applied.has(r.id)) }),
      ackInputs: async (_run: string, ids: number[]) => { acked.push([...ids]); return { inputs: pick(ids), active: true }; },
      applyInputs: async (_run: string, ids: number[]) => {
        appliedCalls.push([...ids]);
        if (state.refuse && gate) await gate;
        if (state.refuse) throw switchPending();
        for (const id of ids) applied.add(id);
        return { inputs: pick(ids), active: true };
      },
    } as unknown as WorkerClient;
    return { client, state, applied, appliedCalls, acked };
  }

  it("a latch aborts nothing and leaves the flight looking un-observed", () => {
    const cancel = new AbortController();
    const ch = new SteeringChannel(fakeClient([]), "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    let interrupts = 0;
    ch.onCredentialSwitch(() => { interrupts++; });
    const hold = ch.holdCredentialSwitch();
    assert.equal(ch.credentialSwitchHoldOpen(), true);
    assert.equal(hold.latched(), false);
    ch.tripCredentialSwitch(GEN);
    assert.equal(hold.latched(), true);
    assert.equal(ch.lifecycleSignal().aborted, false);
    assert.equal(cancel.signal.aborted, false);
    assert.equal(ch.checkpointAuthoritySignal().aborted, false);
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(ch.ownershipRepairAuthority(), true);
    assert.equal(interrupts, 0);
    ch.tripCredentialSwitch(GEN + 1); // a stale generation does not change the latch
    assert.equal(hold.latched(), true);
    hold.close({ service: false });
    assert.equal(ch.credentialSwitchHoldOpen(), false);
  });

  it("a stale generation does not latch", () => {
    const ch = fresh();
    const hold = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN + 1);
    assert.equal(hold.latched(), false);
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), undefined);
  });

  it("close({ service: true }) trips synchronously with every effect", async () => {
    const cancel = new AbortController();
    const ch = new SteeringChannel(fakeClient([]), "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    let interrupts = 0;
    ch.onCredentialSwitch(() => { interrupts++; });
    const parked = ch.awaitVerdict();
    const rejected = assert.rejects(parked, (e) => e instanceof CredentialSwitchSignal);
    const hold = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN);
    hold.close({ service: true });
    // Everything below is observed in the same tick as the close, before any await.
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    assert.ok(ch.lifecycleSignal().reason instanceof CredentialSwitchSignal);
    assert.ok(cancel.signal.reason instanceof CredentialSwitchSignal);
    assert.equal(ch.checkpointAuthoritySignal().aborted, true);
    assert.equal(interrupts, 1);
    assert.equal(hold.latched(), false, "the latch was cleared by the service");
    assert.equal(ch.credentialSwitchHoldOpen(), false);
    await rejected;
  });

  it("close without a latched generation services nothing", () => {
    const ch = fresh();
    const hold = ch.holdCredentialSwitch();
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(ch.checkpointAuthoritySignal().aborted, false);
  });

  it("nested holds: only the outermost close services, and a second close of a handle is a no-op", () => {
    const ch = fresh();
    const outer = ch.holdCredentialSwitch();
    const inner = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN);
    inner.close({ service: true });
    assert.equal(ch.credentialSwitchHoldOpen(), true);
    assert.equal(ch.pendingCredentialSwitch(), undefined, "the inner close does not service");
    inner.close({ service: true }); // idempotent: must not decrement the outer hold
    assert.equal(ch.credentialSwitchHoldOpen(), true);
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    outer.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    outer.close({ service: true });
    assert.equal(ch.credentialSwitchHoldOpen(), false);
  });

  it("close({ service: false }) discards the latch; the next trip is normal", () => {
    const ch = fresh();
    const hold = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN);
    hold.close({ service: false });
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(ch.checkpointAuthoritySignal().aborted, false);
    ch.tripCredentialSwitch(GEN);
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    assert.equal(ch.checkpointAuthoritySignal().aborted, true);
  });

  it("servicing inside a revision defer window aborts only shutdownStop and defers the switch", () => {
    const ch = fresh();
    ch.beginCredentialSwitchDefer();
    const hold = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN);
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(ch.lifecycleSignal().aborted, false);
    assert.equal(ch.checkpointAuthoritySignal().aborted, true);
    ch.endCredentialSwitchDefer();
    ch.tripCredentialSwitch(GEN); // a later poll
    assert.equal(ch.pendingCredentialSwitch(), GEN);
  });

  it("cancel, fence, receipt failure, workerShutdown and disk stop behave as without a hold", () => {
    const run = (act: (ch: SteeringChannel) => void) => {
      const plain = fresh();
      act(plain);
      const held = fresh();
      const hold = held.holdCredentialSwitch();
      held.tripCredentialSwitch(GEN);
      act(held);
      assert.equal(held.ownershipRepairAuthority(), plain.ownershipRepairAuthority());
      assert.equal(held.checkpointAuthoritySignal().aborted, plain.checkpointAuthoritySignal().aborted);
      assert.equal(held.lifecycleSignal().aborted, plain.lifecycleSignal().aborted);
      assert.equal(held.isCancelled(), plain.isCancelled());
      assert.equal(held.pendingCredentialSwitch(), undefined);
      hold.close({ service: false });
      return held;
    };
    assert.equal(run((c) => c.markCancelled()).isCancelled(), true);
    assert.equal(run((c) => (c as unknown as Private).endFencedFlight("stale")).claimFence(), "stale");
    run((c) => (c as unknown as Private).failReceipts(new Error("receipt")));
    run((c) => c.requestDiskStop());
    const shut = run((c) => { c.workerShutdown(Date.now() + 1000); });
    assert.equal(shut.workerShutdownCheckpoint()?.stopSignal.aborted, false, "workerShutdown acts as before observation");
  });

  const deferred = () => {
    let release!: () => void;
    const promise = new Promise<void>((r) => { release = r; });
    return { promise, release };
  };
  /** Registers the receipt waiter while the APPLIED is still in flight, so a wrongly rejecting
   *  hold branch is observed; resolves to "resolved" or the rejection. */
  const waiterOutcome = (ch: SteeringChannel): Promise<"resolved" | Error> =>
    ch.awaitReceiptSettlement().then(() => "resolved" as const, (e: Error) => e);

  it("a ready-lane switch_pending refusal under a hold latches, parks, settles and rejects nobody", async () => {
    const g = deferred();
    const { client, state, applied, appliedCalls } = refusingClient([{ id: 5, kind: "reject_plan", body: "late" }], g.promise);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.closeGate("approve");
    ch.start();
    assert.ok(await settled(() => appliedCalls.length >= 1));
    const outcome = waiterOutcome(ch); // registered BEFORE the refusal lands
    g.release();
    assert.equal(await outcome, "resolved");
    assert.equal(hold.latched(), true);
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(ch.approveRefusedBySwitchPending(), false);
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    await tick(20);
    assert.equal(appliedCalls.length, 1, "parked: not retried while the switch is pending");
    state.refuse = false;
    ch.rearmCredentialSwitch(); // give-up
    assert.ok(await settled(() => applied.has(5)), "the ids are back in the ready lane");
    await ch.stop();
  });

  it("the reviseBatch switch_pending branch under a hold latches, keeps its ids and rejects nobody", async () => {
    const g = deferred();
    const { client, state, applied, appliedCalls } = refusingClient([{ id: 6, kind: "revise_plan", body: "  " }], g.promise);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.closeGate("approve");
    ch.start();
    assert.ok(await settled(() => appliedCalls.length >= 1));
    const outcome = waiterOutcome(ch);
    g.release();
    assert.equal(await outcome, "resolved");
    assert.equal(hold.latched(), true);
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    state.refuse = false;
    ch.rearmCredentialSwitch();
    assert.ok(await settled(() => applied.has(6)));
    await ch.stop();
  });

  it("a taken approve refused under a hold rejects nobody and becomes urgent only once the switch is pending", async () => {
    const g = deferred();
    const { client, state, applied, appliedCalls } = refusingClient([{ id: 5, kind: "approve_plan", body: null }], g.promise);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.start();
    assert.equal((await ch.awaitGateEvent(0)).kind, "approve");
    assert.ok(await settled(() => appliedCalls.length >= 1));
    const outcome = waiterOutcome(ch);
    g.release();
    assert.equal(await outcome, "resolved");
    assert.equal(hold.latched(), true);
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(ch.approveRefusedBySwitchPending(), false, "not urgent while merely latched");
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    assert.equal(ch.approveRefusedBySwitchPending(), true, "urgent as today once the switch is pending");
    state.refuse = false;
    ch.rearmCredentialSwitch();
    assert.equal(ch.approveRefusedBySwitchPending(), false);
    assert.ok(await settled(() => applied.has(5)));
    await ch.stop();
  });

  it("a taken approve parked under a hold is urgent at a later normal trip after close({ service: false })", async () => {
    const g = deferred();
    const { client, appliedCalls } = refusingClient([{ id: 5, kind: "approve_plan", body: null }], g.promise);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.start();
    assert.equal((await ch.awaitGateEvent(0)).kind, "approve");
    assert.ok(await settled(() => appliedCalls.length >= 1));
    g.release();
    await ch.awaitReceiptSettlement();
    hold.close({ service: false });
    assert.equal(ch.approveRefusedBySwitchPending(), false, "not urgent before any trip");
    ch.tripCredentialSwitch(GEN); // a later normal trip
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    assert.equal(ch.approveRefusedBySwitchPending(), true, "the approve is still parked and unapplied, so it is urgent");
    await ch.stop();
  });

  it("a hold opened while a switch is already pending leaves a taken approve's refusal urgent, as without a hold", async () => {
    const probe = async (withHold: boolean) => {
      const g1 = deferred();
      const g2 = deferred();
      let calls = 0;
      const row: UserInput = { id: 5, kind: "approve_plan", body: null };
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [row] }),
        ackInputs: async () => ({ inputs: [row], active: true }),
        applyInputs: async () => {
          calls++;
          if (calls === 1) { await g1.promise; throw new Error("api down"); } // transient: the lane retries
          await g2.promise;
          throw switchPending();
        },
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
      ch.start();
      assert.equal((await ch.awaitGateEvent(0)).kind, "approve");
      assert.ok(await settled(() => calls >= 1));
      g1.release();
      ch.tripCredentialSwitch(GEN); // the switch is pending before the retry
      assert.equal(ch.pendingCredentialSwitch(), GEN);
      const hold = withHold ? ch.holdCredentialSwitch() : undefined;
      assert.ok(await settled(() => calls >= 2));
      g2.release();
      assert.ok(await settled(() => ch.approveRefusedBySwitchPending()), `urgent (hold=${withHold})`);
      hold?.close({ service: true }); // harmless: nothing is latched
      assert.equal(ch.pendingCredentialSwitch(), GEN);
      assert.equal(ch.approveRefusedBySwitchPending(), true);
      await ch.stop();
    };
    await probe(false);
    await probe(true);
  });

  it("rearmCredentialSwitch clears the urgency a service set", async () => {
    const g = deferred();
    const { client, state, applied, appliedCalls } = refusingClient([{ id: 5, kind: "approve_plan", body: null }], g.promise);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.start();
    assert.equal((await ch.awaitGateEvent(0)).kind, "approve");
    assert.ok(await settled(() => appliedCalls.length >= 1));
    g.release();
    await ch.awaitReceiptSettlement();
    hold.close({ service: true });
    assert.equal(ch.approveRefusedBySwitchPending(), true);
    state.refuse = false;
    ch.rearmCredentialSwitch();
    assert.equal(ch.approveRefusedBySwitchPending(), false);
    assert.ok(await settled(() => applied.has(5)));
    await ch.stop();
  });

  it("a held batch whose APPLIED is refused under a hold latches and settles; a give-up re-applies it", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    const g = deferred();
    const { client, state, applied, appliedCalls } = refusingClient([row], g.promise);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.start();
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
    assert.ok(await settled(() => appliedCalls.length >= 1));
    const outcome = waiterOutcome(ch); // registered while the APPLIED is in flight
    g.release();
    assert.equal(await outcome, "resolved");
    assert.equal(hold.latched(), true);
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(applied.size, 0, "settling did not mark the input applied");
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    const calls = appliedCalls.length;
    await tick(30);
    assert.equal(appliedCalls.length, calls, "not re-applied while the switch is pending");
    state.refuse = false;
    ch.rearmCredentialSwitch();
    assert.ok(await settled(() => applied.has(7)), "back in the ready lane after the give-up");
    await ch.stop();
  });

  it("the GET poll's credentialSwitch latches during a hold and trips on service", async () => {
    const cancel = new AbortController();
    let gets = 0;
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: [], credentialSwitch: { generation: GEN } }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    const parked = ch.awaitVerdict();
    let outcome = "pending" as unknown;
    void parked.then(() => { outcome = "resolved"; }, (e) => { outcome = e; });
    ch.start();
    assert.ok(await settled(() => hold.latched()));
    const seen = gets;
    assert.ok(await settled(() => gets > seen + 1), "polling continues");
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    assert.equal(cancel.signal.aborted, false);
    assert.equal(ch.checkpointAuthoritySignal().aborted, false);
    assert.equal(outcome, "pending", "the parked gate waiter is untouched");
    hold.close({ service: true });
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    await tick(0);
    assert.ok((outcome as unknown) instanceof CredentialSwitchSignal);
    await ch.stop();
  });

  it("held-batch ids stay unapplied after a release-like end (service, no rearm, stop)", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    const { client, applied, appliedCalls } = refusingClient([row]);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.start();
    await ch.awaitFollowUp(100_000);
    assert.ok(await settled(() => hold.latched()));
    hold.close({ service: true });
    await ch.stop();
    assert.equal(applied.size, 0, "left unapplied for the next claim to replay");
    assert.equal(appliedCalls.length, 1, "no re-apply attempt after the service");
  });

  it("close({ service: false }) leaves parked ids; a poll trip then a give-up rearm re-applies them", async () => {
    const rows: UserInput[] = [{ id: 5, kind: "reject_plan", body: "late" }];
    const state = { refuse: true, switchStamp: false };
    const applied = new Set<number>();
    const appliedCalls: number[][] = [];
    const client = {
      getInputs: async () => ({ receipts: true, inputs: rows.filter((r) => !applied.has(r.id)), credentialSwitch: state.switchStamp ? { generation: GEN } : undefined }),
      ackInputs: async (_run: string, ids: number[]) => ({ inputs: rows.filter((r) => ids.includes(r.id)), active: true }),
      applyInputs: async (_run: string, ids: number[]) => {
        appliedCalls.push([...ids]);
        if (state.refuse) throw switchPending();
        for (const id of ids) applied.add(id);
        return { inputs: rows.filter((r) => ids.includes(r.id)), active: true };
      },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    const hold = ch.holdCredentialSwitch();
    ch.closeGate("approve");
    ch.start();
    assert.ok(await settled(() => hold.latched()));
    hold.close({ service: false });
    assert.equal(ch.pendingCredentialSwitch(), undefined);
    await tick(20);
    assert.equal(appliedCalls.length, 1, "still parked after the discard");
    state.switchStamp = true; // the stamp rides the next poll
    assert.ok(await settled(() => ch.pendingCredentialSwitch() === GEN), "a normal poll trip");
    state.refuse = false;
    ch.rearmCredentialSwitch();
    assert.ok(await settled(() => applied.has(5)), "the parked id is re-applied");
    await ch.stop();
  });

  it("without a hold the receipt switch_pending paths are unchanged", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    const { client } = refusingClient([row]);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    ch.start();
    assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
    await assert.rejects(ch.awaitReceiptSettlement(), (e: Error) => e.name === "CredentialSwitchSignal");
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    await ch.stop();
    const rc = refusingClient([{ id: 5, kind: "reject_plan", body: "late" }]);
    const ready = new SteeringChannel(rc.client, "run-1", 1, nullLogger(), new AbortController(), { claimGeneration: GEN });
    ready.closeGate("approve");
    ready.start();
    assert.ok(await settled(() => rc.appliedCalls.length >= 1));
    await ready.awaitReceiptSettlement();
    assert.equal(ready.pendingCredentialSwitch(), undefined, "a non-urgent parked reject does not trip, as before");
    await ready.stop();
  });
});

// Issue #4201 / #4095: the switch signal is de-duplicated by op id, and an applied in-place switch
// re-arms the checkpoint authority only when the switch was its sole revoker.
describe("SteeringChannel — in-place credential switch ops (#4201)", { timeout: 10_000 }, () => {
  const GEN = 7;
  type Private = { endFencedFlight(reason: string): void };
  function make(): { ch: SteeringChannel; cancel: AbortController; interrupts: () => number } {
    const cancel = new AbortController();
    const ch = new SteeringChannel(fakeClient([]), "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    let interrupts = 0;
    ch.onCredentialSwitch(() => { interrupts++; });
    return { ch, cancel, interrupts: () => interrupts };
  }

  it("a poll carrying op_id records the pair; a repeated poll for the same op trips once", async () => {
    const cancel = new AbortController();
    const client = withReceipts({
      getInputs: async () => ({ inputs: [], credentialSwitch: { generation: GEN, op_id: "op-poll", target_secret_id: "poll-target" } }),
    } as unknown as WorkerClient);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    let interrupts = 0;
    ch.onCredentialSwitch(() => { interrupts++; });
    ch.start();
    for (let n = 0; n < 300 && ch.pendingCredentialSwitchOp() === undefined; n++) await tick();
    await tick(30);
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-poll", targetSecretId: "poll-target" });
    assert.equal(ch.pendingCredentialSwitch(), GEN);
    assert.equal(interrupts, 1);
    await ch.stop();
  });

  it("a signal without an op id keeps the generation-only behaviour", () => {
    const { ch, interrupts } = make();
    ch.tripCredentialSwitch(GEN);
    ch.tripCredentialSwitch(GEN);
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN });
    assert.equal(interrupts(), 1);
  });

  it("de-dupes by op id: the same op trips once", () => {
    const { ch, interrupts } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    ch.tripCredentialSwitch(GEN, "op-1");
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-1" });
    assert.equal(interrupts(), 1);
  });

  it("fills a missing same-op target from a later signal without changing a known target", () => {
    const { ch, interrupts } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    ch.tripCredentialSwitch(GEN, "op-1", "target-1");
    ch.tripCredentialSwitch(GEN, "op-1", "other-target");
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-1", targetSecretId: "target-1" });
    assert.equal(interrupts(), 1);
  });

  it("a newer op replaces a pending one without aborting again", () => {
    const { ch, interrupts } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    const authority = ch.checkpointAuthoritySignal();
    ch.tripCredentialSwitch(GEN, "op-2");
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-2" });
    assert.equal(interrupts(), 1, "replacement does not re-abort");
    assert.equal(ch.checkpointAuthoritySignal(), authority);
  });

  it("keeps targets bound to their op and ignores delayed settlement of a replaced op", () => {
    const { ch, interrupts } = make();
    ch.tripCredentialSwitch(GEN, "op-1", "target-1");
    const stale = ch.pendingCredentialSwitchOp()!;
    ch.tripCredentialSwitch(GEN, "op-2", "target-2");
    ch.tripCredentialSwitch(GEN, "op-2", "stale-target");
    ch.tripCredentialSwitch(GEN - 1, "op-1", "target-1");
    for (const outcome of ["applied", "gave_up", "cleared"] as const) {
      ch.settleCredentialSwitch(stale.opId!, outcome);
      assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-2", targetSecretId: "target-2" });
    }
    ch.tripCredentialSwitch(GEN, stale.opId, stale.targetSecretId);
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-2", targetSecretId: "target-2" });
    ch.settleCredentialSwitch("op-2", "applied");
    assert.equal(ch.pendingCredentialSwitchOp(), undefined);
    ch.tripCredentialSwitch(GEN, "op-3");
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-3" });
    assert.equal(interrupts(), 2);
  });

  it("preserves known held targets and fills missing held targets for the same op", () => {
    for (const first of [undefined, "target-1"]) {
      const { ch } = make();
      const hold = ch.holdCredentialSwitch();
      ch.tripCredentialSwitch(GEN, "op-held", first);
      ch.tripCredentialSwitch(GEN, "op-held", "target-1");
      ch.tripCredentialSwitch(GEN, "op-held");
      ch.tripCredentialSwitch(GEN, "op-held", "other-target");
      hold.close({ service: true });
      assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-held", targetSecretId: "target-1" });
    }
  });

  it("carries a held target through service and discards it on non-service close", () => {
    const { ch } = make();
    const discarded = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN, "op-discard", "discarded-target");
    discarded.close({ service: false });
    const held = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN, "op-held", "held-target");
    held.close({ service: true });
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-held", targetSecretId: "held-target" });
  });

  // An applied-phase switch_pending refusal belongs to the in-place switch when the pending op has an op id or the flight
  // already settled one at this generation: it rejects nobody and trips nothing (v1, with neither, is the test at
  // "takes the credential-switch path on a switch_pending APPLIED").
  const until = async (ready: () => boolean): Promise<void> => {
    for (let n = 0; n < 300 && !ready(); n++) await tick();
    assert.ok(ready(), "condition reached");
  };
  function appliedRefusalClient(row: UserInput) {
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    const calls = { applied: 0, gets: 0 };
    const client = {
      getInputs: async () => { calls.gets++; return { receipts: true, inputs: calls.gets === 1 ? [row] : [] }; },
      ackInputs: async () => ({ inputs: [row], active: true }),
      applyInputs: async () => {
        if (++calls.applied === 1) {
          await gate;
          throw new RequestError("POST", "/inputs/applied", 409, JSON.stringify({ error: "conflict", reason: "switch_pending" }));
        }
        return { inputs: [row], active: true };
      },
    } as unknown as WorkerClient;
    return { client, calls, release };
  }

  it("an applied 409 switch_pending under an in-place pending op parks the batch, resolves the waiting report and does not trip again", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    const { client, calls, release } = appliedRefusalClient(row);
    const cancel = new AbortController();
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    let interrupts = 0;
    ch.onCredentialSwitch(() => { interrupts++; });
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
      await tick();
      ch.tripCredentialSwitch(GEN, "op-1");
      assert.equal(interrupts, 1);
      const waiting = ch.awaitReceiptSettlement(undefined, { switchOutcome: true });
      release();
      await waiting; // resolves: the in-place give-up's own report must not be rejected into a retained stop
      assert.equal(interrupts, 1, "the receipt refusal does not trip again");
      assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-1" });
      assert.equal(calls.applied, 1, "parked: no APPLIED retry while the switch is pending");
      ch.settleCredentialSwitch("op-1", "gave_up");
      await until(() => calls.applied >= 2);
      assert.equal(ch.claimFence(), undefined);
    } finally {
      release();
      await ch.stop();
    }
  });

  it("a late applied 409 switch_pending after settleCredentialSwitch('applied') starts no switch and returns the ids to ready", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    const { client, calls, release } = appliedRefusalClient(row);
    const cancel = new AbortController();
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    let interrupts = 0;
    ch.onCredentialSwitch(() => { interrupts++; });
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
      await tick();
      ch.tripCredentialSwitch(GEN, "op-1");
      ch.settleCredentialSwitch("op-1", "applied");
      const waiting = ch.awaitReceiptSettlement();
      release(); // the refusal raced the stamp clear
      await waiting;
      assert.equal(ch.pendingCredentialSwitchOp(), undefined, "no phantom op-less switch");
      assert.equal(ch.pendingCredentialSwitch(), undefined);
      assert.equal(interrupts, 1, "no second abort");
      assert.equal(cancel.signal.aborted, true, "only the original op's controller was ever aborted");
      assert.equal(ch.cancelSignal().aborted, false, "the fresh controller is not aborted by the late refusal");
      await until(() => calls.applied >= 2);
    } finally {
      release();
      await ch.stop();
    }
  });

  const settles = (p: Promise<void>, ms = 400): Promise<"resolved" | "rejected:CredentialSwitchSignal" | string> =>
    Promise.race([
      p.then(() => "resolved", (err: Error) => `rejected:${err.name}`),
      new Promise<string>((r) => setTimeout(() => r("still waiting"), ms)),
    ]);

  it("a second switch deferred by a plan-revision window after an applied settle: an applied 409 rejects the waiter into the switch path, not the settled branch", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    const { client, release } = appliedRefusalClient(row);
    const cancel = new AbortController();
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
      await tick();
      ch.tripCredentialSwitch(GEN, "op-1");
      ch.settleCredentialSwitch("op-1", "applied");
      ch.beginCredentialSwitchDefer();
      ch.tripCredentialSwitch(GEN, "op-2"); // deferred: pendingSwitch stays unset
      assert.equal(ch.pendingCredentialSwitchOp(), undefined);
      const waiting = ch.awaitReceiptSettlement();
      release();
      assert.equal(await settles(waiting), "rejected:CredentialSwitchSignal");
    } finally {
      release();
      await ch.stop();
    }
  });

  it("after a give-up (spent controller) a second switch's applied 409 rejects a non-switch waiter and lets the switch's own report go", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    const { client, release } = appliedRefusalClient(row);
    const cancel = new AbortController();
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), cancel, { claimGeneration: GEN });
    ch.start();
    try {
      assert.deepStrictEqual(noId(await ch.awaitFollowUp(100_000)), { kind: "followup", body: "seven" });
      await tick();
      ch.tripCredentialSwitch(GEN, "op-1");
      ch.settleCredentialSwitch("op-1", "gave_up");
      ch.tripCredentialSwitch(GEN, "op-2"); // pending again; the give-up left the controller spent, so nothing aborts the waiters
      assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-2" });
      const other = ch.awaitReceiptSettlement(); // e.g. a `running` report that needs its answer applied
      const own = ch.awaitReceiptSettlement(undefined, { switchOutcome: true }); // the switch's own credential_switch_failed
      release();
      assert.equal(await settles(other), "rejected:CredentialSwitchSignal", "the input is only parked: this report must not go out");
      assert.equal(await settles(own), "resolved", "the switch's own outcome report is not held behind the refusal");
    } finally {
      release();
      await ch.stop();
    }
  });

  it("a settled op is ignored on a late poll, a new op after it trips normally", () => {
    const { ch, interrupts } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    ch.settleCredentialSwitch("op-1", "applied");
    assert.equal(ch.pendingCredentialSwitchOp(), undefined);
    ch.tripCredentialSwitch(GEN, "op-1"); // the poll that raced the apply commit
    assert.equal(ch.pendingCredentialSwitchOp(), undefined);
    assert.equal(interrupts(), 1);
    ch.tripCredentialSwitch(GEN, "op-2");
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-2" });
    assert.equal(interrupts(), 2);
  });

  it("a signal latched by a hold keeps its op id through the service", () => {
    const { ch } = make();
    const hold = ch.holdCredentialSwitch();
    ch.tripCredentialSwitch(GEN, "op-held");
    hold.close({ service: true });
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-held" });
  });

  it("remembers only the last 16 settled ops", () => {
    const { ch } = make();
    for (let i = 0; i < 17; i++) ch.settleCredentialSwitch(`op-${i}`, "gave_up");
    ch.tripCredentialSwitch(GEN, "op-0"); // evicted: trips again
    assert.deepEqual(ch.pendingCredentialSwitchOp(), { generation: GEN, opId: "op-0" });
    ch.settleCredentialSwitch("op-0", "gave_up");
    ch.tripCredentialSwitch(GEN, "op-16"); // still remembered
    assert.equal(ch.pendingCredentialSwitchOp(), undefined);
  });

  it("an applied switch that was the sole revoker re-arms the checkpoint authority", () => {
    const { ch, cancel } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    const spent = ch.checkpointAuthoritySignal();
    assert.equal(spent.aborted, true);
    assert.ok(spent.reason instanceof CredentialSwitchSignal);
    assert.ok(!ch.isSettledSwitchSignal(cancel.signal.reason), "not settled yet");
    ch.settleCredentialSwitch("op-1", "applied");
    assert.equal(spent.aborted, true, "the spent signal stays spent");
    assert.notEqual(ch.checkpointAuthoritySignal(), spent);
    assert.equal(ch.checkpointAuthoritySignal().aborted, false);
    assert.ok(ch.isSettledSwitchSignal(cancel.signal.reason), "the spent cancel reason is recorded as settled");
    assert.equal(ch.isSettledSwitchSignal(new CredentialSwitchSignal()), false);
    // A later revoker still revokes the replacement.
    ch.markCancelled();
    assert.equal(ch.checkpointAuthoritySignal().aborted, true);
  });

  it("a gave-up or cleared switch does not re-arm", () => {
    for (const outcome of ["gave_up", "cleared"] as const) {
      const { ch } = make();
      ch.tripCredentialSwitch(GEN, "op-1");
      const spent = ch.checkpointAuthoritySignal();
      ch.settleCredentialSwitch("op-1", outcome);
      assert.equal(ch.checkpointAuthoritySignal(), spent);
      assert.equal(ch.pendingCredentialSwitchOp(), undefined, "the pending switch is cleared either way");
    }
  });

  const otherRevokers: Array<[string, (ch: SteeringChannel) => void]> = [
    ["fence", (ch) => (ch as unknown as Private).endFencedFlight("stale")],
    ["shutdown", (ch) => { ch.workerShutdown(Date.now() + 1000); }],
    ["disk stop", (ch) => ch.requestDiskStop()],
    ["cancel", (ch) => ch.markCancelled()],
  ];
  for (const [name, revoke] of otherRevokers) {
    it(`an applied switch does not re-arm after a ${name} also revoked the authority`, () => {
      const { ch } = make();
      ch.tripCredentialSwitch(GEN, "op-1");
      const spent = ch.checkpointAuthoritySignal();
      revoke(ch);
      ch.settleCredentialSwitch("op-1", "applied");
      assert.equal(ch.checkpointAuthoritySignal(), spent);
      assert.equal(ch.checkpointAuthoritySignal().aborted, true);
    });

    it(`an applied switch does not re-arm when a ${name} revoked the authority first`, () => {
      const { ch } = make();
      revoke(ch);
      ch.tripCredentialSwitch(GEN, "op-1");
      const spent = ch.checkpointAuthoritySignal();
      ch.settleCredentialSwitch("op-1", "applied");
      assert.equal(ch.checkpointAuthoritySignal(), spent);
      assert.equal(ch.checkpointAuthoritySignal().aborted, true);
    });
  }

  it("cancel-vs-apply race: a cancel landing before the apply settles keeps the authority revoked", () => {
    const { ch } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    ch.markCancelled(); // the owner cancel committed while the apply was in flight
    ch.settleCredentialSwitch("op-1", "applied");
    assert.equal(ch.isCancelled(), true);
    assert.equal(ch.checkpointAuthoritySignal().aborted, true);
  });

  it("cancel-vs-apply race: a cancel landing after the apply revokes the re-armed authority", () => {
    const { ch } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    ch.settleCredentialSwitch("op-1", "applied");
    const rearmed = ch.checkpointAuthoritySignal();
    assert.equal(rearmed.aborted, false);
    ch.markCancelled();
    assert.equal(rearmed.aborted, true, "the cancel reaches the signal a reader fetched after the apply");
    assert.equal(ch.checkpointAuthoritySignal(), rearmed);
  });

  it("workerShutdown after a settled applied switch leaves the checkpoint stop un-revoked", () => {
    const { ch } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    ch.settleCredentialSwitch("op-1", "applied");
    ch.rearmLifecycle();
    const cp = ch.workerShutdown(Date.now() + 1000);
    assert.equal(cp.stopSignal.aborted, false);
  });

  it("after a settled applied switch a cancel, a fence and a disk stop each reach the exposed lifecycle signal", () => {
    const cases: Array<[string, (ch: SteeringChannel) => void, (r: unknown) => boolean]> = [
      ["cancel", (ch) => (ch as unknown as { commitCancel(): void }).commitCancel(), (r) => r instanceof Error && r.name === "AbortError"],
      ["fence", (ch) => (ch as unknown as Private).endFencedFlight("stale"), (r) => r instanceof Error && r.name === "ClaimFencedSignal"],
      ["disk stop", (ch) => ch.requestDiskStop(), (r) => r instanceof PauseNowSignal],
      ["second switch", (ch) => ch.tripCredentialSwitch(GEN, "op-2"), (r) => r instanceof CredentialSwitchSignal],
    ];
    for (const [name, act, matches] of cases) {
      const { ch, cancel } = make();
      ch.tripCredentialSwitch(GEN, "op-1");
      const spent = cancel.signal;
      const seen: AbortSignal[] = [];
      ch.onCancelSignalReplaced((s) => seen.push(s));
      ch.settleCredentialSwitch("op-1", "applied");
      assert.equal(seen.length, 1, `${name}: listeners are told about the replacement`);
      assert.equal(ch.cancelSignal(), seen[0]);
      assert.notEqual(ch.cancelSignal(), spent);
      assert.equal(ch.cancelSignal().aborted, false, `${name}: fresh signal`);
      act(ch);
      assert.equal(ch.cancelSignal().aborted, true, `${name}: reason delivered on the fresh signal`);
      assert.ok(matches(ch.cancelSignal().reason), `${name}: reason ${String(ch.cancelSignal().reason)}`);
    }
  });

  it("a stop that lands while the switch is pending survives the applied settle's controller replacement (review BN1)", () => {
    const cases: Array<[string, (ch: SteeringChannel) => void, (r: unknown) => boolean]> = [
      ["cancel", (ch) => (ch as unknown as { commitCancel(): void }).commitCancel(), (r) => r instanceof Error && r.name === "AbortError"],
      ["fence", (ch) => (ch as unknown as Private).endFencedFlight("stale"), (r) => r instanceof Error && r.name === "ClaimFencedSignal"],
      ["disk stop", (ch) => ch.requestDiskStop(), (r) => r instanceof PauseNowSignal],
      ["shutdown", (ch) => ch.workerShutdown(Date.now() + 1000), (r) => r instanceof Error && r.name === "AbortError"],
    ];
    for (const [name, act, matches] of cases) {
      const { ch } = make();
      ch.tripCredentialSwitch(GEN, "op-1");
      act(ch);
      ch.settleCredentialSwitch("op-1", "applied");
      assert.equal(ch.cancelSignal().aborted, true, `${name}: a stop deferred behind the pending switch must abort the fresh signal`);
      assert.ok(matches(ch.cancelSignal().reason), `${name}: reason ${String(ch.cancelSignal().reason)}`);
    }
  });

  it("a stop that lands during a SECOND switch, whose controller is still spent by the first op's signal, survives its applied settle (review B2)", () => {
    const cases: Array<[string, (ch: SteeringChannel) => void, (r: unknown) => boolean]> = [
      ["cancel", (ch) => (ch as unknown as { commitCancel(): void }).commitCancel(), (r) => r instanceof Error && r.name === "AbortError"],
      ["fence", (ch) => (ch as unknown as Private).endFencedFlight("stale"), (r) => r instanceof Error && r.name === "ClaimFencedSignal"],
      ["pause now", (ch) => (ch as unknown as { route(k: string, b: string, id: number, r: boolean, c?: string): void }).route("pause", "now", 1, false, undefined), (r) => r instanceof PauseNowSignal],
      ["pause wall", (ch) => (ch as unknown as { route(k: string, b: string, id: number, r: boolean, c?: string): void }).route("pause", "wall", 2, false, undefined), (r) => r instanceof PauseNowSignal],
      ["disk stop", (ch) => ch.requestDiskStop(), (r) => r instanceof PauseNowSignal],
    ];
    for (const [name, act, matches] of cases) {
      const { ch } = make();
      ch.tripCredentialSwitch(GEN, "op-1");
      ch.settleCredentialSwitch("op-1", "gave_up"); // the controller stays spent by op-1's signal
      assert.equal(ch.cancelSignal().aborted, true, `${name}: precondition, the controller is still spent`);
      ch.tripCredentialSwitch(GEN, "op-2"); // no new abort: it is already spent
      act(ch);
      ch.settleCredentialSwitch("op-2", "applied");
      assert.equal(ch.cancelSignal().aborted, true, `${name}: the stop must abort the fresh signal`);
      assert.ok(matches(ch.cancelSignal().reason), `${name}: reason ${String(ch.cancelSignal().reason)}`);
    }
  });

  it("a throwing replacement listener skips neither the re-arm nor later listeners", () => {
    const { ch } = make();
    ch.tripCredentialSwitch(GEN, "op-1");
    let later = 0;
    ch.onCancelSignalReplaced(() => { throw new Error("listener boom"); });
    ch.onCancelSignalReplaced(() => { later++; });
    ch.settleCredentialSwitch("op-1", "applied");
    assert.equal(later, 1);
    assert.equal(ch.checkpointAuthoritySignal().aborted, false);
  });
});

// Issue #5068: the reversible park the plan-approval expiry uses before it asks the server to cancel the run.
describe("SteeringChannel.quiesce / resume (issue #5068)", () => {
  const until = async (ready: () => boolean): Promise<void> => {
    for (let i = 0; i < 200 && !ready(); i++) await tick(2);
    assert.ok(ready(), "condition reached");
  };

  it("parks between ticks (no further GET) and resume rearms the loop", async () => {
    let gets = 0;
    const client = { getInputs: async () => { gets++; return { receipts: true, inputs: [] as UserInput[] }; } } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    await until(() => gets > 0);
    await ch.quiesce();
    const parkedAt = gets;
    await tick(40);
    assert.equal(gets, parkedAt, "no poll while parked");
    ch.resume();
    await until(() => gets > parkedAt);
    await ch.stop();
  });

  it("waits for a held batch to finish its ACK, route and applied receipt before it resolves", async () => {
    const row: UserInput = { id: 7, kind: "follow_up", body: "seven" };
    let gets = 0;
    let applied = 0;
    let releaseAck!: () => void;
    const ackGate = new Promise<void>((resolve) => { releaseAck = resolve; });
    const client = {
      getInputs: async () => { gets++; return { receipts: true, inputs: gets === 1 ? [row] : [] }; },
      ackInputs: async () => { await ackGate; return { inputs: [row], active: true }; },
      applyInputs: async () => { applied++; return { inputs: [row], active: true }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    await until(() => gets > 0);
    let quiesced = false;
    const parked = ch.quiesce().then(() => { quiesced = true; });
    await tick(30);
    assert.equal(quiesced, false, "the in-flight batch has not been ACKed yet");
    releaseAck();
    await parked;
    assert.equal(applied, 1, "the applied receipt went out before the park");
    assert.equal(ch.pullFollowUp()?.body, "seven", "the row was routed before the park");
    await ch.stop();
  });

  it("a verdict routed during the final cycle is buffered, and takeBufferedGateEvent returns it", async () => {
    const approve: UserInput = { id: 11, kind: "approve_plan", body: null };
    let gets = 0;
    let releaseGet!: () => void;
    const getGate = new Promise<void>((resolve) => { releaseGet = resolve; });
    const client = withReceipts({
      getInputs: async () => { gets++; if (gets === 1) await getGate; return { inputs: gets === 1 ? [approve] : [] }; },
    } as unknown as WorkerClient);
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    await until(() => gets > 0);
    const parked = ch.quiesce(); // requested while the GET that carries the approve is still in flight
    releaseGet();
    await parked;
    const verdict = ch.takeBufferedGateEvent(ch.currentEpoch());
    assert.equal(verdict?.kind, "approve");
    ch.resume();
    await ch.stop();
  });

  it("a quiesce after the poll loop exited on a terminal lifecycle abort resolves at once (PR #5079 review)", async () => {
    let gets = 0;
    let releaseGet!: () => void;
    const getGate = new Promise<void>((resolve) => { releaseGet = resolve; });
    const client = {
      getInputs: async () => { gets++; await getGate; return { receipts: true, inputs: [] as UserInput[] }; },
    } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    await until(() => gets > 0);
    // A permanent message-transport failure aborts the terminal lifecycle without stop(): the in-flight GET then
    // breaks the loop, which exits for good while the channel is neither stopped nor flight-ended.
    ch.abortLifecycle();
    releaseGet();
    await (ch as unknown as { loop: Promise<void> }).loop;
    const outcome = await Promise.race([ch.quiesce().then(() => "resolved"), tick(200).then(() => "hung")]);
    assert.equal(outcome, "resolved", "quiesce on an exited loop must not wait for a park that never comes");
    await ch.stop();
  });

  it("stop() ends a quiesced loop, and a quiesce on a stopped channel resolves at once", async () => {
    const client = { getInputs: async () => ({ receipts: true, inputs: [] as UserInput[] }) } as unknown as WorkerClient;
    const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController());
    ch.start();
    await ch.quiesce();
    await ch.stop();
    await ch.quiesce();
  });

  it("terminal_cancelled with terminal_outcome plan_expiry fences the flight without an owner-cancel observation", async () => {
    for (const [outcome, expectCancel] of [["plan_expiry", false], ["owner_cancel", true], [undefined, true]] as const) {
      let cancels = 0;
      let expiries = 0;
      const client = {
        getInputs: async () => ({ receipts: true, inputs: [] as UserInput[],
          terminalCancelled: { run_id: "run-1", generation: 5 }, ...(outcome === undefined ? {} : { terminalOutcome: outcome }) }),
      } as unknown as WorkerClient;
      const ch = new SteeringChannel(client, "run-1", 1, nullLogger(), new AbortController(), {
        claimGeneration: 5, onCancel: () => { cancels++; }, onPlanExpiry: () => { expiries++; },
      });
      ch.start();
      await until(() => ch.claimFence() !== undefined);
      assert.equal(ch.claimFence(), "terminal_cancelled");
      assert.equal(ch.isCancelled(), false, "a fence never marks the channel cancelled by itself");
      assert.equal(cancels, expectCancel ? 1 : 0, `${String(outcome)}: owner-cancel observation`);
      assert.equal(expiries, expectCancel ? 0 : 1, `${String(outcome)}: plan-expiry observation`);
      await ch.stop();
    }
  });
});
