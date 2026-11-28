// Issue #4806 (m2): the deferral window of a human revision, the typed routing of a receipt-refusal switch signal
// raised inside it, renewal precedence and the memory guards, driven through the real runner, a real SdkExecutor over a
// scripted provider, a real WorkerMemoryRuntime and the in-place apply route of the api fake.
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import fs from "node:fs";
import type { SDKMessage } from "@anthropic-ai/claude-agent-sdk";
import { api, client, fakeGitlab, git, installHarness, runnerWith } from "./runner-harness.js";
import { getEventListeners } from "node:events";
import { RunRunner } from "../src/runner.js";
import { PlanRevisionRecovery } from "../src/plan-revision-retry.js";
import { SteeringChannel } from "../src/steering.js";
import { feed, row, send } from "./gate-revision-harness.js";
import {
  NEW_TOKEN, OLD_TOKEN, PLAN_V2, SESSION, askFrames, assertNoAdmissionAndRetired, gateDrive, planFrames, type GateRun, type GateX,
} from "./gate-switch-harness.js";

installHarness();

const isV2Gate = (b: { status?: string; plan_md?: string }): boolean => b.status === "awaiting_approval" && b.plan_md === PLAN_V2;
const indexOf = (r: GateRun, event: string): number => r.events.indexOf(event);
const tokenScan = (r: GateRun): void => {
  const text = JSON.stringify([r.logs, api.messages(r.runId), r.states, r.acks.map(a => a.body)]);
  for (const token of [OLD_TOKEN, NEW_TOKEN]) assert.equal(text.includes(token), false, "no token value in logs, messages or reports");
};

/** The switch is requested DURING the bound human revision turn, with polls forced through checkpoint preparation and the
 *  in-flight awaiting_approval report (whose ACK also carries the stamp). */
function windowDrive(x: GateX, after: () => Promise<void>): Promise<void> {
  return (async () => {
    assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
    x.sendRevise();
    assert.ok(await x.waitFor(() => api.applyRequests.length >= 1), "the switch applied");
    assert.ok(await x.waitFor(() => x.acks.some(a => isV2Gate(a.body))), "the revised gate was acknowledged");
    await after();
  })();
}

for (const lane of ["checked", "ordinary"] as const) {
  describe(`issue #4806 m2 (1a): the window holds through the revised gate's applied ACK (${lane})`, { timeout: 90_000 }, () => {
    it("trips nothing before the applied ACK, applies after it, and leaves a usable gate", async () => {
      const r = await gateDrive({
        lane, control: true,
        duringRevisionTurn: async x => {
          x.requestSwitch("op-1", NEW_TOKEN, { onNextGateAck: true });
          await x.afterInputGets(3);
        },
        duringPrepare: async (x, call) => { if (call >= 1) await x.afterInputGets(3); },
        install: x => {
          // Hold the revised gate's ACK until inputs polls (carrying the stamp) went by while it was in flight.
          const held = (async () => { await x.stateSeen(isV2Gate); await x.afterInputGets(3); })();
          api.afterPersistState(x.runId, isV2Gate, held);
          return [];
        },
        drive: x => windowDrive(x, async () => {
          assert.ok(api.isApplied(x.runId, api.inputRows(x.runId).find(r => r.kind === "revise_plan")!.id), "the revise settled");
          send(x.runId, row("approve_plan"));
        }),
      });
      const ackV2 = r.events.findIndex((e, i) => e === "ack:awaiting_approval:applied" && r.events.slice(0, i).filter(v => v === "report:awaiting_approval").length >= 2);
      const apply = indexOf(r, "apply");
      assert.ok(ackV2 >= 0 && apply > ackV2, `the apply follows the revised gate's applied ACK: ${r.events.join(",")}`);
      assert.equal(r.events.filter(e => e === "apply").length, 1);
      const trip = indexOf(r, "trip");
      assert.ok(trip > ackV2, `nothing tripped before the applied ACK: ${r.events.join(",")}`);
      assert.equal(r.states.filter(s => s.status === "awaiting_approval" && s.plan_md === PLAN_V2).length, 1, "exactly one revised gate");
      assert.equal(r.defer.begins, r.defer.ends, "every window opened was closed");
      // Every turn before the apply used the old token, none after it.
      for (const t of r.turns) assert.equal(t.token, r.events.indexOf(`turn:${t.index}`) < apply ? OLD_TOKEN : NEW_TOKEN, `turn ${t.index}`);
      assert.deepEqual(r.captureErrors, []);
      assert.equal(r.entries.length, 1, "one executor entry: the same worker, generation and worktree throughout");
      assert.equal(r.reservations.length, 0, "no memory intervention");
      assert.equal(r.states.some(s => s.status === "recovery_wait"), false, "no memory-authority hold, release or reclaim");
      assert.equal(r.states.some(s => s.status === "completed"), true, "the approve after the apply was accepted");
      assert.equal(r.states.some(s => s.status === "credential_switch" || s.status === "failed"), false);
      tokenScan(r);
    });
  });
}

const RETAINED_LINE = "credential switch unconfirmed; retaining work and leaving the run non-terminal for requeue";
const logCount = (r: GateRun, msg: string): number => r.logs.filter(l => (l as { msg?: string }).msg === msg).length;

describe("issue #4806 m2 (1b): a switch requested while the revision's clarification is parked", { timeout: 90_000 }, () => {
  it("fails closed through the retained-stop arm with custody kept and nothing applied or released", async () => {
    let captures = 0, publications = 0;
    const r = await gateDrive({ lane: "checked", clarify: true, switchAtQuestion: true, approve: false, install: x => {
      x.spy(git, "commitWipMarker", (orig, _s, args) => { captures++; return orig(...args); });
      x.spy(client, "publishCheckpoint", (orig, _s, args) => { publications++; return orig(...args); });
      return [];
    } });
    assert.deepEqual(r.stops, [{ error: "CredentialSwitchRetainedStop", failClosed: true, early: false }], "the outer arm classified it");
    assert.equal(api.applyRequests.length, 0, "no apply request");
    assert.equal(r.states.some(s => s.status.startsWith("credential_switch")), false, "no credential_switch* report while parked or after");
    for (const t of r.turns) assert.equal(t.token, OLD_TOKEN, `turn ${t.index} kept the old credential`);
    assert.equal(logCount(r, RETAINED_LINE), 1, "the flight ended in the CredentialSwitchRetainedStop arm");
    const flight = r.flights[0]!;
    for (const flag of ["preserveRecoveryClone", "preserveSession", "keepGuardedInventoryOpen", "retainedLocalCustody"])
      assert.equal(flight[flag], true, `${flag} is kept`);
    assert.ok(fs.existsSync(r.entries[0]!.worktree), "the worktree is kept");
    assert.equal(r.states.some(s => ["completed", "failed", "cancelled"].includes(s.status) && s.failure_reason !== "run cancelled"), false, "no terminal report");
    assert.equal(await r.ledger.stateOf(r.runId, "op-1"), undefined, "no ledger entry");
    assert.deepEqual({ captures, publications }, { captures: 0, publications: 0 }, "no capture");
    assert.deepEqual({ begins: r.defer.begins, ends: r.defer.ends }, { begins: 1, ends: 1 }, "the window was released exactly once");
    assertNoAdmissionAndRetired(r);
    tokenScan(r);
  });
});

describe("issue #4806 m2 (1c): an automatic checker revise followed by a switch", { timeout: 90_000 }, () => {
  it("releases the turn-only window and trips at the next wait", async () => {
    const r = await gateDrive({ lane: "checked", autoRevise: true, control: true,
      duringRevisionTurn: async x => { x.requestSwitch("op-1", NEW_TOKEN); await x.afterInputGets(2); },
      drive: async x => {
        assert.ok(await x.waitFor(() => api.applyRequests.length >= 1), "the switch tripped and applied after the automatic revision");
      } });
    assert.equal(r.defer.begins, r.defer.ends, "the automatic revision's window was closed");
    assert.ok(indexOf(r, "trip") >= 0 && indexOf(r, "apply") > indexOf(r, "trip"), r.events.join(","));
    // The window closed with the turn: the switch tripped at the checker's wait, before any human gate existed.
    assert.ok(indexOf(r, "apply") < indexOf(r, "report:awaiting_approval"), r.events.join(","));
    assert.equal(r.states.some(s => s.status === "completed"), true, r.states.map(s => s.status).join(","));
    tokenScan(r);
  });
});

type Site = "turn" | "prep" | "report";
/** A bound human revision whose switch is requested at the turn, with `exit` fired at `site` of the revised gate. */
function exitAt(site: Site, exit: (x: GateX) => Promise<void> | void) {
  const opts = {
    lane: "checked" as const, control: true, approve: false,
    install: (x: GateX) => {
      if (site === "report") api.afterPersistState(x.runId, isV2Gate, (async () => {
        await x.stateSeen(isV2Gate);
        await exit(x);
        await x.afterInputGets(2);
      })());
      return [];
    },
    duringRevisionTurn: async (x: GateX) => {
      x.requestSwitch("op-1", NEW_TOKEN);
      if (site === "turn") { await exit(x); await x.afterInputGets(2); }
    },
    duringPrepare: async (x: GateX, call: number) => {
      if (site === "prep" && call >= 1) { await exit(x); await x.afterInputGets(2); }
    },
  };
  return opts;
}

describe("issue #4806 m2 (1d): every exit of the revision releases the window exactly once", { timeout: 90_000 }, () => {
  for (const site of ["turn", "prep", "report"] as const) {
    it(`a cancel during the ${site} ends the run cancelled and releases the window once`, async () => {
      const r = await gateDrive(exitAt(site, x => { x.cancel(); }));
      assert.deepEqual({ begins: r.defer.begins, ends: r.defer.ends }, { begins: 1, ends: 1 }, r.events.join(","));
      assert.equal(r.states.some(s => s.status === "failed" && s.failure_reason === "run cancelled"), true, r.states.map(s => `${s.status}:${s.failure_reason ?? ""}`).join(","));
      assert.equal(api.applyRequests.length, 0, "the stamp never applied on a cancelled run");
      // The cancel really landed at the named site.
      const reportsV2 = r.events.filter(e => e === "report:awaiting_approval").length;
      if (site === "turn") assert.equal(r.events.includes("prepare:begin:1"), false, "cancelled before the revised gate was prepared");
      if (site === "prep") assert.equal(r.events.includes("prepare:begin:1"), true, "cancelled inside the revised gate's checkpoint preparation");
      if (site === "report") assert.equal(reportsV2 >= 2, true, "cancelled while the revised gate's report was in flight");
    });
  }

  it("a ctx.gatePlan early exit (checkpoint preparation fails) releases the window once", async () => {
    const r = await gateDrive(exitAt("prep", () => { throw new Error("prepare failed"); }));
    assert.deepEqual({ begins: r.defer.begins, ends: r.defer.ends }, { begins: 1, ends: 1 });
    assert.equal(r.states.some(s => s.status === "failed" && /prepare failed/.test(s.failure_reason ?? "")), true,
      r.states.map(s => `${s.status}:${s.failure_reason ?? ""}`).join(","));
  });

  for (const lane of ["checked", "ordinary"] as const) {
    it(`a definitively refused presentation releases the window once (${lane})`, async () => {
      const r = await gateDrive({ ...exitAt("turn", () => undefined), lane,
        install: x => {
          api.answerStateOnce(x.runId, isV2Gate, { httpStatus: 409, runStatus: "awaiting_approval", gateRevision: 1, reason: "gate_presentation_conflict" });
          return [];
        } });
      assert.deepEqual({ begins: r.defer.begins, ends: r.defer.ends }, { begins: 1, ends: 1 }, r.events.join(","));
      assert.ok(r.events.indexOf("defer:end") < r.events.indexOf("trip") || !r.events.includes("trip"), "the window closed before any trip");
      const failure = r.states.map(s => s.failure_reason ?? s.recovery_cause ?? "").join("|");
      if (lane === "checked") assert.match(failure, /human-presentation ACK unrecoverable/);
      else assert.equal(r.logs.some(l => /api refused the gate presentation/.test((l as { msg?: string }).msg ?? "")), true, `the refusal path ran: ${failure}`);
    });
  }
});

describe("issue #4806 m2 (1e): a stamp polled during checkpoint preparation and publication breaks neither", { timeout: 90_000 }, () => {
  it("a witnessed revised gate is prepared, published and settled with the stamp pending", async () => {
    const r = await gateDrive({
      lane: "ordinary", control: true, witnessed: true, witnessAll: true, approve: false,
      duringRevisionTurn: async x => { x.requestSwitch("op-1", NEW_TOKEN, { onNextGateAck: true }); await x.afterInputGets(2); },
      duringPrepare: async (x, call) => { if (call >= 1) await x.afterInputGets(3); },
      install: x => {
        api.afterPersistState(x.runId, isV2Gate, (async () => { await x.stateSeen(isV2Gate); await x.afterInputGets(3); })());
        return [];
      },
      drive: async x => {
        assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1));
        x.sendRevise();
        assert.ok(await x.waitFor(() => api.applyRequests.length >= 1), "the switch applied");
        x.cancel();
      } });
    const v2 = r.acks.find(a => isV2Gate(a.body))!;
    assert.ok(v2.body.gate_checkpoint_witness, "the revised gate carried its checkpoint witness");
    assert.equal(v2.ack.applied, true);
    const ackV2 = r.events.lastIndexOf("ack:awaiting_approval:applied", indexOf(r, "apply"));
    assert.ok(ackV2 >= 0 && indexOf(r, "prepare:end:1") < ackV2 && indexOf(r, "trip") > ackV2, r.events.join(","));
    assert.equal(r.states.some(s => s.status === "failed" && s.failure_reason !== "run cancelled"), false);
  });
});

// ---------------------------------------------------------------------------------------------
// (2) Tagged routing. A switch signal a RECEIPT failure raised inside the deferred window reaches the runner by one of
// two routes: (H) the executor's hook (runThroughSwitch -> ctx.attemptCredentialSwitch) or (O) executeClaim's outer arm
// (an unwrapped report). Each control is committed through the real input or entry point between the raise and the
// classification (the seam in the harness runs with the real tagged signal in hand).
// ---------------------------------------------------------------------------------------------
type Control = "cancel" | "pause" | "wall" | "disk" | "fence" | "shutdown" | "receipt";

async function setControl(x: GateX, control: Control): Promise<void> {
  const st = x.steering();
  switch (control) {
    case "cancel": x.cancel(); await x.waitFor(() => st.isCancelled()); break;
    case "pause": send(x.runId, row("pause", "now")); await x.waitFor(() => st.getPauseMode() === "now"); break;
    case "wall": send(x.runId, row("pause", "wall")); await x.waitFor(() => st.getPauseMode() === "wall"); break;
    case "disk": st.requestDiskStop(); break;
    case "fence":
      api.setInputClaimGeneration(x.runId, 99);
      send(x.runId, row("follow_up", "fence me"));
      await x.waitFor(() => st.claimFence() !== undefined);
      break;
    case "shutdown": x.runner.shutdown(); break;
    case "receipt":
      // The steering channel's own definitive receipt failure (no fake answer reaches it at this moment: the rows in
      // flight are parked, not applied).
      (st as unknown as { failReceipts(e: Error): void }).failReceipts(
        Object.assign(new Error("the applied receipt for 1 routed operator input(s) was refused: fixture"), { name: "InputReceiptError" }));
      break;
  }
}

/** Route H: the revised gate's receipt wait inside the window is refused with switch_pending. */
const hookRoute = (control: Control | undefined) => ({
  lane: "checked" as const, control: true,
  duringRevisionTurn: async (x: GateX) => {
    x.requestSwitch("op-1", NEW_TOKEN);
    api.failInputReceipts("applied", 409, "switch_pending");
    await x.afterInputGets(2);
  },
  ...(control ? { atHook: (x: GateX) => setControl(x, control) } : {}),
  drive: async (x: GateX) => {
    assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
    x.sendRevise();
    await x.waitFor(() => false, 15_000);
  },
});

const outerRoute = (control: Control | undefined) => ({
  lane: "checked" as const, clarify: true, switchAtQuestion: true,
  ...(control ? { atOuter: (x: GateX) => setControl(x, control) } : {}),
  drive: async (x: GateX) => {
    assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
    x.sendRevise();
    await x.waitFor(() => false, 15_000);
  },
});

interface Disposition {
  stop?: string;            // the classifier's typed error ("-" = the classifier was never reached)
  log?: string;             // the runLog line of the arm that took the control
  state?: string;           // a report that arm made
  failed?: RegExp;          // the visible failure
  noFailure?: boolean;
}
const dispositions: Record<Control, Disposition> = {
  cancel: { stop: "Error", state: "failed", failed: /^run cancelled$/ },
  pause: { stop: "PauseNowSignal", state: "pause_failed", log: "pause could not park this run outside the loop; leaving it for requeue", noFailure: true },
  wall: { stop: "PauseNowSignal" },
  disk: { stop: "DiskParkSignal", state: "recovery_wait", log: "run parked mid-run for its data volume; it resumes automatically", noFailure: true },
  fence: { stop: "StaleClaimError", log: "input receipt fenced this claim; stopping this flight", noFailure: true },
  shutdown: { stop: "Error", log: "run interrupted by worker shutdown; leaving it for requeue", noFailure: true },
  receipt: { stop: "Error", state: "failed", failed: /applied receipt for 1 routed operator input\(s\) was refused: fixture/ },
};

function assertDisposition(r: GateRun, control: Control, route: "H" | "O"): void {
  const want = dispositions[control];
  // The earlier arms of executeClaim own the fence and shutdown on the outer route: the classifier is never asked.
  const earlier = route === "O" && (control === "fence" || control === "shutdown");
  const early = route === "H";
  if (earlier) assert.deepEqual(r.stops, [], "the earlier arm took it before the classifier");
  else assert.deepEqual(r.stops, [{ error: want.stop, failClosed: false, early }], `the ${route} handler classified the ${control}: ${r.events.join(",")}`);
  assert.equal(api.applyRequests.length, 0, "never applied");
  assert.equal(r.events.includes("inplace"), false, "a tagged signal never enters inPlaceCredentialSwitch");
  assert.equal(r.states.some(s => s.status.startsWith("credential_switch")), false, "no switch report, no release");
  assert.equal(logCount(r, RETAINED_LINE), 0, "not the fail-closed stop");
  if (want.state) assert.equal(r.states.some(s => s.status === want.state), true, `${want.state} reported: ${r.states.map(s => s.status).join(",")}`);
  if (want.log) assert.equal(logCount(r, want.log), 1, `the arm logged "${want.log}"`);
  const failed = r.states.filter(s => s.status === "failed").map(s => s.failure_reason ?? "");
  if (want.failed) assert.match(failed.join("|"), want.failed);
  if (want.noFailure) assert.deepEqual(failed, [], "no failure report");
  assert.equal(failed.some(f => /plan cross-check:/.test(f)), false, "never a PlanCrossCheckFailure");
  assert.equal(r.defer.begins, r.defer.ends, "the window was released");
  tokenScan(r);
}

describe("issue #4806 m2 (2): tagged routing, hook route (H)", { timeout: 90_000 }, () => {
  it("fail closed: the typed retained stop, no apply, no release", async () => {
    const r = await gateDrive(hookRoute(undefined));
    assert.deepEqual(r.stops, [{ error: "CredentialSwitchRetainedStop", failClosed: true, early: true }], r.events.join(","));
    assert.equal(api.applyRequests.length, 0);
    assert.equal(r.events.includes("inplace"), false, "the hook never enters inPlaceCredentialSwitch for a tagged signal");
    assert.equal(r.states.some(s => s.status.startsWith("credential_switch")), false);
    assert.equal(logCount(r, RETAINED_LINE), 1);
    for (const flag of ["preserveRecoveryClone", "preserveSession", "keepGuardedInventoryOpen", "retainedLocalCustody"])
      assert.equal(r.flights[0]![flag], true, `${flag} is kept`);
    assertNoAdmissionAndRetired(r);
    tokenScan(r);
  });
  for (const control of ["cancel", "pause", "wall", "disk", "fence", "shutdown", "receipt"] as const) {
    it(`${control}: the committed control wins over the tagged switch signal`, async () => {
      assertDisposition(await gateDrive(hookRoute(control)), control, "H");
    });
  }
});

describe("issue #4806 m2 (2): tagged routing, outer arm (O)", { timeout: 90_000 }, () => {
  for (const control of ["cancel", "pause", "disk", "fence", "shutdown", "receipt"] as const) {
    it(`${control}: the committed control wins over the tagged switch signal`, async () => {
      const r = await gateDrive(outerRoute(control));
      assertDisposition(r, control, "O");
      // The outer arm hands the typed stop back through the dispatcher with the default denial restored: the
      // owner-pause arm can discharge it (it would stay denied had the restore been skipped).
      if (control === "pause") assert.equal(r.flights[0]!.sourceDispatchDenied, false, "sourceDispatchDenied restored before the recursion");
    });
  }
});


describe("issue #4806 m2 (3): untagged signals keep today's path", { timeout: 90_000 }, () => {
  it("an untagged in-place trip with a committed (not withheld) cancel enters inPlaceCredentialSwitch and ends as before", async () => {
    const r = await gateDrive({ lane: "ordinary", approve: false,
      beforeHook: async (x, tagged) => { if (!tagged) { x.cancel(); await x.waitFor(() => x.steering().isCancelled()); } },
      drive: async x => { await x.waitFor(() => false, 15_000); } });
    assert.deepEqual(r.stops, [], "the tagged classifier is not asked");
    assert.equal(r.events.includes("inplace"), true, `the hook entered inPlaceCredentialSwitch: ${r.events.join(",")}`);
    assert.equal(api.applyRequests.length, 0, "the committed cancel is honoured before any apply");
    assert.equal(r.states.some(s => s.status === "failed" && s.failure_reason === "run cancelled"), true, r.states.map(s => s.status).join(","));
    assert.equal(logCount(r, "retained recovery stopped; source and accounting kept"), 1, "today's retained-recovery cancel arm");
    assert.equal(logCount(r, RETAINED_LINE), 0);
  });

  it("an op-less v1 switch outside the window takes the v1 release path", async () => {
    const r = await gateDrive({ lane: "ordinary", opless: true, approve: false, drive: async x => { await x.waitFor(() => false, 15_000); } });
    assert.deepEqual(r.stops, []);
    assert.equal(r.events.includes("inplace"), true, "the hook entered inPlaceCredentialSwitch");
    assert.equal(api.applyRequests.length, 0, "no op id, so nothing to apply");
    assert.equal(r.states.some(s => s.status === "credential_switch"), true, `the v1 release report: ${r.states.map(s => s.status).join(",")}`);
    assert.equal(logCount(r, RETAINED_LINE), 0);
  });
});


// ---------------------------------------------------------------------------------------------
// (4) Renewal precedence: the control arrives while the apply is in flight (the server applied; the worker has not
// seen the answer yet), so it is committed when the applied arm decides whether to renew.
// ---------------------------------------------------------------------------------------------
const countContexts = (events: string[]): number => events.filter(e => e === "begin-context").length;
const contexts = (r: GateRun): number => countContexts(r.events);
const RETAINED_RECOVERY = "retained recovery stopped; source and accounting kept";

describe("issue #4806 m2 (4): renewal precedence at the applied switch", { timeout: 90_000 }, () => {
  const duringApplyFirst = (control: Control) => ({
    lane: "ordinary" as const,
    duringApply: (x: GateX) => setControl(x, control),
    // A pause or a stale claim leaves the flight at its gate: the end is the test's own cancel.
    drive: async (x: GateX) => {
      await x.waitFor(() => x.events.includes("apply:answered"));
      if (control === "pause" || control === "wall" || control === "receipt") { x.cancel(); }
      await x.waitFor(() => false, 15_000);
    },
  });
  const ends: Record<string, (r: GateRun) => void> = {
    cancel: r => assert.equal(r.states.some(s => s.status === "failed" && s.failure_reason === "run cancelled"), true),
    pause: r => assert.equal(r.events.includes("inplace"), true),
    wall: r => assert.equal(r.events.includes("inplace"), true),
    // The receipt failure ended the flight's lifecycle; the gate is left as it was and the end is the test's own cancel.
    receipt: r => assert.equal(r.states.some(s => s.status === "recovery_wait" || s.status.startsWith("credential_switch")), false, r.states.map(s => s.status).join(",")),
    disk: r => assert.equal(r.states.some(s => s.status === "recovery_wait"), true),
    fence: r => assert.equal(logCount(r, "input receipt fenced this claim; stopping this flight"), 1),
    shutdown: r => assert.equal(logCount(r, "run interrupted by worker shutdown; leaving it for requeue"), 1),
  };
  for (const control of ["cancel", "pause", "wall", "disk", "fence", "shutdown", "receipt"] as const) {
    it(`${control}: the applied arm keeps today's disposition, with no renewal and no retained recovery stop`, async () => {
      const r = await gateDrive({ ...duringApplyFirst(control), approve: false });
      assert.equal(r.events.includes("apply:answered"), true, "the switch applied");
      assert.equal(contexts(r), 1, `no renewal: ${r.events.join(",")}`);
      assert.equal(logCount(r, RETAINED_RECOVERY), 0, "no RetainedRecoveryStop");
      ends[control]!(r);
      assert.equal(r.reservations.length, 0);
      tokenScan(r);
    });
  }

  it("a milestone pause renews", async () => {
    const r = await gateDrive({ lane: "ordinary", approve: false,
      duringApply: async x => { send(x.runId, row("pause", "milestone")); await x.waitFor(() => x.steering().getPauseMode() === "milestone"); },
      drive: async x => { await x.waitFor(() => countContexts(x.events) >= 2); x.cancel(); await x.waitFor(() => false, 15_000); } });
    assert.equal(contexts(r), 2, r.events.join(","));
    assert.ok(r.events.indexOf("begin-context", r.events.indexOf("apply:answered")) > r.events.indexOf("apply:answered"), "renewed after the applied answer");
    assert.equal(logCount(r, RETAINED_RECOVERY), 0);
  });

  it("a newer pending op keeps the marker; the next applied arm renews", async () => {
    const r = await gateDrive({ lane: "ordinary", approve: false,
      duringApply: async x => {
        if (api.applyRequests.length !== 1) return;
        api.requestCredentialSwitch(x.runId, 7, "op-2");
        api.scriptApply(x.runId, { outcome: "applied", token: NEW_TOKEN });
        await x.waitFor(() => x.steering().pendingCredentialSwitchOp()?.opId === "op-2");
      },
      drive: async x => { await x.waitFor(() => countContexts(x.events) >= 2); x.cancel(); await x.waitFor(() => false, 15_000); } });
    const answered = r.events.map((e, i) => e === "apply:answered" ? i : -1).filter(i => i >= 0);
    assert.equal(answered.length, 2, "two applies: the first, then the newer op");
    const renewed = r.events.map((e, i) => e === "begin-context" ? i : -1).filter(i => i >= 0);
    assert.equal(renewed.length, 2, "the initial context and exactly one renewal");
    assert.ok(renewed[1]! > answered[1]!, `no renewal at the first applied arm (the newer op still pending); renewed after the second: ${r.events.join(",")}`);
    assert.deepEqual(api.applyRequests.map(a => a.body.op_id), ["op-1", "op-2"]);
    assert.equal(logCount(r, RETAINED_RECOVERY), 0);
  });
});

// ---------------------------------------------------------------------------------------------
// (5) Memory guards at the applied switch: each retires the parked context and ends through the retained recovery
// stop, with custody kept, no provider turn and no PlanCrossCheckFailure.
// ---------------------------------------------------------------------------------------------
type MemoryFlightLike = { incarnation?: unknown; held?: boolean; hold?: unknown; spent: number; ended?: boolean; context?: unknown };
const memoryOf = (x: GateX): MemoryFlightLike => (x.flight() as { workerMemory: MemoryFlightLike }).workerMemory;
/** `contexts`: how many memory contexts were begun in all (the initial one, plus the renewal when it got that far). */
const guards: Record<string, { set: (x: GateX) => Promise<void> | void; contexts: number }> = {
  // A re-registration also invalidates the memory authority, so a second case swaps only the incarnation the client
  // holds (the registration revision and listeners untouched), isolating the comparison the renewal guard makes.
  "an incarnation change by re-registration": { contexts: 1, set: async () => { api.memoryRegisterNonce = "m".repeat(43); await client.register("memory-gate-4806", "base"); } },
  "an incarnation change alone": { contexts: 1, set: () => {
    const holder = client as unknown as { memoryIncarnationValue: object };
    holder.memoryIncarnationValue = Object.freeze({ ...holder.memoryIncarnationValue, register_nonce: "z".repeat(43) });
  } },
  "memory held": { contexts: 1, set: x => { memoryOf(x).held = true; } },
  "a memory hold": { contexts: 1, set: x => { memoryOf(x).hold = Object.freeze({ context: undefined, deadline: Date.now() + 10_000, humanRevision: false, origin: undefined, interventionIds: Object.freeze([]) }); } },
  "a memory runtime invalidation": { contexts: 1, set: () => { client.revokeMemoryAuthority(); } },
  "an exhausted allowance at renewal": { contexts: 2, set: x => { memoryOf(x).spent = 2; } },
  "a holdPhase that returns no token": { contexts: 2, set: x => { x.spy(x.memory.commands, "holdPhase", () => undefined); } },
};

describe("issue #4806 m2 (5): memory guards at the applied switch", { timeout: 90_000 }, () => {
  for (const [name, guard] of Object.entries(guards)) {
    it(`${name}: retires the context and stops through the retained recovery arm`, async () => {
      const r = await gateDrive({ lane: "ordinary", approve: false, duringApply: x => Promise.resolve(guard.set(x)),
        drive: async x => { await x.waitFor(() => false, 15_000); } });
      assert.equal(r.events.includes("apply:answered"), true, "the switch applied");
      assert.equal(contexts(r), guard.contexts, r.events.join(","));
      assert.equal(logCount(r, RETAINED_RECOVERY), 1, "the retained recovery stop arm ended the flight");
      assert.equal(r.turns.length, 1, "no provider turn after the apply");
      assert.equal(r.states.some(s => s.status === "failed" && /plan cross-check/.test(s.failure_reason ?? "")), false, "no PlanCrossCheckFailure");
      assert.equal(r.states.some(s => s.status.startsWith("credential_switch")), false, "no release");
      assert.equal(r.states.some(s => s.status === "completed"), false);

      for (const flag of ["preserveRecoveryClone", "preserveSession", "keepGuardedInventoryOpen", "retainedLocalCustody"])
        assert.equal((r.x.flight() as Record<string, unknown>)[flag], true, `${flag} is kept`);
      assert.equal(memoryOf(r.x).context, undefined, "the context is retired");

      tokenScan(r);
    });
  }
});



// ---------------------------------------------------------------------------------------------
// (6) Controls
// ---------------------------------------------------------------------------------------------
const nextEvent = (r: GateRun, after: string): string | undefined => r.events[r.events.indexOf(after) + 1];

describe("issue #4806 m2 (6): controls", { timeout: 90_000 }, () => {
  for (const lane of ["checked", "ordinary"] as const) {
    it(`positive (${lane}): an ordinary human revise with no switch renews nothing and applies nothing`, async () => {
      const r = await gateDrive({ lane, control: true });
      assert.equal(api.applyRequests.length, 0);
      // The second context is the implementation turn's, begun only after the approved plan; nothing renews at the gate.
      assert.equal(contexts(r), 2);
      assert.ok(r.events.indexOf("begin-context", r.events.indexOf("begin-context") + 1) > r.events.indexOf("defer:end"), r.events.join(","));
      assert.deepEqual(r.defer, { begins: 1, ends: 1, depthSamples: [] });
      assert.equal(r.states.some(s => s.status === "completed"), true);
      assert.deepEqual(r.turns.map(t => t.token), [OLD_TOKEN, OLD_TOKEN, OLD_TOKEN]);
    });
  }

  for (const lane of ["checked", "ordinary"] as const) {
    it(`give-up (${lane}): no renewal, no new revision-recovery accept, the ordinary gate republishes as before`, async () => {
      const { PlanRevisionRecovery } = await import("../src/plan-revision-retry.js");
      let accepts = 0;
      const r = await gateDrive({ lane, retry: lane === "ordinary", approve: false, applyScript: [{ outcome: "not_applied" }],
        install: x => { x.spy(PlanRevisionRecovery.prototype, "accept", (orig, _s, args) => { accepts++; return orig(...args); }); return []; },
        drive: async x => {
          assert.ok(await x.waitFor(() => api.applyRequests.length >= 1), "the switch was attempted");
          assert.ok(await x.waitFor(() => x.waitTrace.filter(e => e === "enter").length >= 2), "the gate wait was re-entered");
          if (lane === "ordinary") send(x.runId, row("approve_plan"));
          else x.cancel();
          await x.waitFor(() => false, 15_000);
        } });
      const giveUp = r.events.indexOf("ack:credential_switch_failed:applied");
      assert.ok(giveUp > 0, "the give-up report");
      assert.equal(countContexts(r.events.slice(0, giveUp)), 1, `no renewal at a give-up: ${r.events.join(",")}`);
      assert.equal(countContexts(r.events.slice(giveUp, giveUp + 3)), 0, "and none right after it");
      if (lane === "ordinary") {
        assert.equal(accepts, 1, "only the approve verdict was accepted: the continuation added no accept");
        assert.equal(r.states.filter(s => s.status === "awaiting_approval").length, 2, "the ordinary gate was republished");
        assert.equal(r.events.includes("prepare:begin:1"), true);
      } else {
        assert.equal(accepts, 0, "the checked lane has no verdict to accept");
        assert.equal(r.states.filter(s => s.status === "awaiting_approval").length, 1, "the checked gate is re-joined, not republished");
      }
    });
  }

  it("an ask_user park at a non-gate site keeps base behaviour: the applied switch renews nothing and the next guarded turn stops", async () => {
    const r = await gateDrive({ lane: "ordinary", switchAtQuestion: true, approve: false, scriptOverride: { 0: askFrames, 1: planFrames(PLAN_V2) },
      drive: async x => { await x.waitFor(() => x.finished(), 15_000); } });
    assert.equal(r.events.includes("apply:answered"), true, "the switch applied at the question");
    assert.equal(contexts(r), 1, "no renewal at a non-gate site");
    assert.equal(logCount(r, RETAINED_RECOVERY), 1, "the parked context stays retired and the next guarded turn stops, as before the change");
    assert.equal(r.turns.length, 1);
  });
});

// ---------------------------------------------------------------------------------------------
// (7) Negatives
// ---------------------------------------------------------------------------------------------
describe("issue #4806 m2 (7): negatives", { timeout: 90_000 }, () => {
  it("an approve after an applied switch starts implementation only after the exact applied approve", async () => {
    let approveId = 0;
    const r = await gateDrive({ lane: "ordinary", approve: false,
      install: x => {
        x.spy(client, "applyInputs", async (orig, _s, args) => {
          const result = await orig(...args);
          if ((args[1] as number[]).includes(approveId)) x.events.push("approve:applied");
          return result;
        });
        return [];
      },
      drive: async x => {
        assert.ok(await x.waitFor(() => api.applyRequests.length >= 1), "applied");
        assert.ok(await x.waitFor(() => x.waitTrace.filter(e => e === "enter").length >= 2), "re-joined");
        approveId = send(x.runId, row("approve_plan"))[0]!.id;
        await x.waitFor(() => false, 15_000);
      } });
    // The second context is the renewal at the apply, the third the implementation turn's after the approve.
    assert.equal(contexts(r), 3, r.events.join(","));
    assert.ok(r.events.indexOf("begin-context", r.events.indexOf("apply:answered")) === r.events.indexOf("apply:answered") + 1, "renewed at the apply");
    assert.ok(api.isApplied(r.runId, approveId), "the approve applied");
    const applied = r.events.indexOf("approve:applied"), implement = r.events.indexOf("turn:1");
    assert.ok(applied >= 0 && implement > applied, `implementation starts after the approve applied: ${r.events.join(",")}`);
    assert.equal(r.turns[1]!.token, NEW_TOKEN);
    assert.equal(r.states.some(s => s.status === "completed"), true);
  });

  it("an automatic checker revise keeps no revision context; a bound human revise keeps one", async () => {
    const settled: Array<{ kind: string; automatic: boolean; inputId: boolean; kept: boolean }> = [];
    const install = (x: GateX) => {
      x.spy(RunRunner.prototype, "settleGateVerdict", (orig, _s, args) => {
        const out = orig(...args);
        const v = args[1] as { kind: string; automatic?: boolean; inputId?: number };
        const memory = (args[0] as { workerMemory?: { revisionContext?: unknown } }).workerMemory;
        settled.push({ kind: v.kind, automatic: v.automatic === true, inputId: v.inputId !== undefined, kept: memory?.revisionContext !== undefined });
        return out;
      });
      return [];
    };
    const auto = await gateDrive({ lane: "checked", autoRevise: true, control: true, install, drive: x => x.waitFor(() => x.finished()).then(() => undefined) });
    assert.equal(settled.some(v => v.kind === "revise" && v.kept), false, `an automatic revise records no revision context: ${JSON.stringify(settled)}`);
    assert.equal(auto.states.some(s => s.status === "completed"), true);
    settled.length = 0;
    await gateDrive({ lane: "checked", control: true, install });
    assert.deepEqual(settled.filter(v => v.kind === "revise"), [{ kind: "revise", automatic: false, inputId: true, kept: true }]);
  });
});

// ---------------------------------------------------------------------------------------------
// (8) After renewal; (9) renewal sends nothing
// ---------------------------------------------------------------------------------------------
describe("issue #4806 m2 (8, 9): the renewed context follows the replaced signals", { timeout: 90_000 }, () => {
  const afterRenewal = (control: Control | undefined, check: (x: GateX) => void | Promise<void>) => ({
    lane: "ordinary" as const, approve: false,
    drive: async (x: GateX) => {
      assert.ok(await x.waitFor(() => countContexts(x.events) >= 2), "the switch applied and the context was renewed");
      const cap = x.captured()!;
      assert.equal(cap.commands.isCurrent(cap.context, cap.flight, cap.lifecycleRevision), true, "the renewed context is current");
      assert.equal(cap.commands.admissionReason(cap.context), "phase-held", "it holds the gate's phase as the parked flight did");
      if (control) await setControl(x, control);
      await check(x);
      assert.equal(cap.commands.isCurrent(cap.context, cap.flight, cap.lifecycleRevision), false, "the renewed context is no longer current");
      assert.notEqual(cap.commands.admissionReason(cap.context), undefined, "and admits no guarded command");
      x.cancel();
      await x.waitFor(() => false, 15_000);
    },
  });
  for (const control of ["cancel", "pause", "disk"] as const) {
    it(`${control} on the replaced signals retires the renewed context and its command admission`, async () => {
      const r = await gateDrive(afterRenewal(control, async x => {
        assert.ok(await x.waitFor(() => memoryOf(x).context === undefined), `the renewed context was retired by the ${control}`);
      }));
      assert.equal(contexts(r), 2);
      assert.equal(nextEvent(r, "apply:answered"), "begin-context", "renewal sent no running report and no approval");
      tokenScan(r);
    });
  }

  it("repeated renewals leave no listener on any signal they watched", async () => {
    // Each watchMemoryContext call: the abort listeners it added, found by identity (present after, absent before).
    const calls: Array<Array<{ sig: AbortSignal; fn: unknown }>> = [];
    const live = (e: { sig: AbortSignal; fn: unknown }): boolean => getEventListeners(e.sig, "abort").includes(e.fn as never);
    const r = await gateDrive({ lane: "ordinary", approve: false,
      install: x => {
        x.spy(RunRunner.prototype, "watchMemoryContext", (orig, _s, args) => {
          const flight = args[0] as { cancel: AbortController; steering: { lifecycleSignal(): AbortSignal } };
          const signals = [flight.steering.lifecycleSignal(), flight.cancel.signal];
          const before = signals.map(sig => new Set(getEventListeners(sig, "abort")));
          const out = orig(...args);
          calls.push(signals.flatMap((sig, i) => getEventListeners(sig, "abort").filter(fn => !before[i]!.has(fn)).map(fn => ({ sig, fn }))));
          return out;
        });
        return [];
      },
      drive: async x => {
        assert.ok(await x.waitFor(() => countContexts(x.events) >= 2), "first renewal");
        x.requestSwitch("op-2", NEW_TOKEN);
        assert.ok(await x.waitFor(() => countContexts(x.events) >= 3), "second renewal");
        assert.equal(calls.length, 3, "initial watch plus two renewals");
        assert.deepEqual(calls.map(c => c.length), [2, 2, 2], "one lifecycle and one cancel listener per watch");
        assert.equal(calls[0]!.some(live), false, "the first context's listeners were removed");
        assert.equal(calls[1]!.some(live), false, "the first renewal's listeners were removed");
        assert.equal(calls[2]!.every(live), true, "only the latest watch is live");
        x.cancel();
        await x.waitFor(() => false, 15_000);
      } });
    assert.equal(contexts(r), 3);
    assert.equal(calls.flat().some(live), false, "no listener of any watch survives teardown");
  });
});

// ---------------------------------------------------------------------------------------------
// R1: the legacy lane's receipt wait of a revised gate runs once, on the confirming pass. A re-join of that gate after
// an applied switch (the window long closed) must not wait for receipts again. A cancel during such a wait could not
// be arranged: a cancel committed before the re-join is honoured by the apply hook itself, which never re-joins, and
// a cancel after it lands in the gate wait, so the repeated wait is pinned by counting its calls instead.
// ---------------------------------------------------------------------------------------------
describe("issue #4806 m2 (R1): the revised gate's receipt wait runs once", { timeout: 90_000 }, () => {
  it("an applied switch at the revised gate re-joins its wait without waiting for receipts again", async () => {
    let fromGate = 0;
    const r = await gateDrive({ lane: "ordinary", control: true, approve: false,
      install: x => {
        x.spy(SteeringChannel.prototype, "awaitReceiptSettlement", (orig, _s, args) => {
          // The gate's own wait is the argument-less call; the state reporter's waits (before a running report) pass a signal.
          if (args.length === 0 && (new Error().stack ?? "").includes("presentAndWait")) fromGate++;
          return orig(...args);
        });
        return [];
      },
      drive: async x => {
        assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate");
        x.sendRevise();
        assert.ok(await x.waitFor(() => x.acks.some(a => isV2Gate(a.body)) && x.waitTrace.filter(e => e === "enter").length >= 2), "revised gate waits");
        const before = fromGate;
        assert.equal(before, 1, "the confirming pass ran exactly one receipt wait (the count is not vacuous)");
        x.requestSwitch("op-1", NEW_TOKEN);
        assert.ok(await x.waitFor(() => x.waitTrace.filter(e => e === "enter").length >= 3), "the gate wait was re-joined after the apply");
        assert.equal(fromGate, 1, "the re-join added no receipt wait");
        send(x.runId, row("approve_plan"));
        await x.waitFor(() => x.finished());
      } });
    assert.equal(r.states.some(s => s.status === "failed"), false, r.states.map(s => `${s.status}:${s.failure_reason ?? ""}`).join(","));
  });
});

// N2: the legacy lane (no revision recovery) settles the revise through a plain APPLIED receipt, and the deferral window
// must stay open until that receipt settles. The receipt is held at the fake api; a switch stamp polled meanwhile must not
// trip, and trips only once the receipt is released.
describe("issue #4806 m2 (N2): the legacy lane's window stays open until the revise's APPLIED receipt settles", { timeout: 90_000 }, () => {
  it("a switch polled while the APPLIED is held does not trip before it settles", async () => {
    let release: (() => void) | undefined;
    let polled = false;
    const r = await gateDrive({ lane: "ordinary", control: true,
      duringRevisionTurn: async x => { x.requestSwitch("op-1", NEW_TOKEN, { onNextGateAck: true }); await x.afterInputGets(2); },
      drive: async x => {
        assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
        release = api.holdNextInputReceipt("applied");
        x.sendRevise();
        assert.ok(await x.waitFor(() => x.acks.some(a => isV2Gate(a.body)) && api.inputReceiptCalls.some(c => c.runId === x.runId && c.kind === "applied")),
          "the revised gate was acknowledged and its APPLIED is in flight (held)");
        // Inputs polls (the stamp is pending) go by while the receipt is held: a barrier with a real deadline.
        let timer: NodeJS.Timeout | undefined;
        polled = await Promise.race([x.afterInputGets(3).then(() => true),
          new Promise<boolean>(resolve => { timer = setTimeout(() => resolve(false), 10_000); })]);
        clearTimeout(timer);
        x.events.push("receipt:released");
        release();
        assert.ok(await x.waitFor(() => api.applyRequests.length >= 1), "the switch applied once the receipt settled");
        send(x.runId, row("approve_plan"));
        await x.waitFor(() => x.finished());
      } });
    release?.();
    assert.equal(polled, true, "inputs were polled while the receipt was held");
    const released = indexOf(r, "receipt:released");
    assert.ok(released >= 0 && indexOf(r, "trip") > released, `no trip before the APPLIED settled: ${r.events.join(",")}`);
    assert.ok(indexOf(r, "apply") > released, "no apply before the APPLIED settled");
    assert.equal(r.defer.begins, r.defer.ends, "the window was released");
    assert.equal(r.states.some(s => s.status === "failed"), false, r.states.map(s => `${s.status}:${s.failure_reason ?? ""}`).join(","));
  });
});

describe("issue #4806: a plain revision receipt on a recovery-negotiated claim", { timeout: 90_000 }, () => {
  it("defers the switch until the unbound revise's APPLIED receipt settles", async () => {
    let windowWhileHeld: { begins: number; ends: number } | undefined;
    let appliedWhileHeld: boolean | undefined;
    const r = await gateDrive({ lane: "ordinary", retry: true, control: true,
      duringRevisionTurn: async x => {
        x.requestSwitch("op-1", NEW_TOKEN, { onNextGateAck: true });
        await x.afterInputGets(2);
      },
      drive: async x => {
        assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.includes("enter")),
          "the first gate is waiting");
        const release = api.holdNextInputReceipt("applied");
        const revise = send(x.runId, row("revise_plan", "no binding", { gate_binding: "unbound" }))[0]!;
        try {
          assert.ok(await x.waitFor(() => x.acks.some(a => isV2Gate(a.body)) &&
            api.inputReceiptCalls.some(c => c.runId === x.runId && c.kind === "applied" && c.ids.includes(revise.id))),
          "the revised gate was acknowledged and the unbound revise's APPLIED is in flight");
          const gate = x.acks.find(a => isV2Gate(a.body))!;
          assert.equal(gate.body.revision_input_id, undefined, "this presentation has no atomic revision receipt");
          await x.afterInputGets(4);
          windowWhileHeld = { begins: x.defer.begins, ends: x.defer.ends };
          appliedWhileHeld = api.applyRequests.length > 0;
        } finally {
          release();
        }
        assert.ok(await x.waitFor(() => api.applyRequests.length > 0), "the switch applies after receipt settlement");
        send(x.runId, row("approve_plan"));
        await x.waitFor(() => x.finished());
      },
    });
    assert.deepEqual(windowWhileHeld, { begins: 1, ends: 0 }, "the revision window stays open while its APPLIED is held");
    assert.equal(appliedWhileHeld, false, `no switch apply before the unbound revise's APPLIED settles: ${r.events.join(", ")}`);
  });
});

// ---------------------------------------------------------------------------------------------
// (10) Bindings at a re-joined gate. After an applied switch at the revised gate (revision 2) the renewed context holds
// the gate's phase. A verdict the steering channel does not act on (a stale binding) must leave it held; an acted
// human revise releases it. The binding fields of a row are gate_binding and gate_revision (steering.ts
// parseGateBinding), stamped by the fake api unless the row carries them.
// ---------------------------------------------------------------------------------------------
const PLAN_V3 = "# PLAN v3\n- do it even better";
const isV3Gate = (b: { status?: string; plan_md?: string }): boolean => b.status === "awaiting_approval" && b.plan_md === PLAN_V3;
const slot = (x: GateX): { gate: symbol; wait: unknown } | undefined => (x.flight() as { ordinaryGateWait?: { gate: symbol; wait: unknown } }).ordinaryGateWait;

/** First gate, a human revise, the revised gate (revision 2), then the switch applied there and the wait re-joined. */
async function toRejoinedRevisedGate(x: GateX): Promise<void> {
  assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
  x.sendRevise();
  assert.ok(await x.waitFor(() => x.acks.some(a => isV2Gate(a.body)) && x.waitTrace.filter(e => e === "enter").length >= 2), "revised gate waits");
  x.requestSwitch("op-1", NEW_TOKEN);
  assert.ok(await x.waitFor(() => x.waitTrace.filter(e => e === "enter").length >= 3 && countContexts(x.events) >= 2), "applied, renewed and re-joined");
}
const held = (x: GateX): { admits: boolean; reason: unknown } => {
  const cap = x.captured()!;
  return { admits: cap.commands.phaseAdmits(cap.context), reason: cap.commands.admissionReason(cap.context) };
};
const tail = (x: GateX) => async (): Promise<void> => {
  // A correctly bound revise now acts, the revised (third) plan is presented, and its approve completes the run.
  const turns = x.turns.length;
  x.sendRevise("now the right one");
  assert.ok(await x.waitFor(() => x.acks.some(a => isV3Gate(a.body))), "a correctly bound revise produced the next gate");
  assert.equal(x.turns.length, turns + 1, "exactly one revision turn ran, for the bound revise");
  assert.equal(x.turns.at(-1)!.admits, true, "the revision turn was admitted by the phase");
  assert.equal(x.turns.at(-1)!.token, NEW_TOKEN);
  send(x.runId, row("approve_plan"));
  await x.waitFor(() => x.finished());
};

describe("issue #4806 m2 (10): a stale binding after an applied switch", { timeout: 90_000 }, () => {
  for (const lane of ["ordinary", "checked"] as const) {
    // A superseded presentation is expressed the same way: the row carries the revision of the presentation it saw.
    for (const [what, binding] of [["an older gate revision (the superseded first presentation)", { gate_binding: "bound", gate_revision: 1 }]] as const) {
      it(`${lane}: a revise bound to ${what} is disposed of, starts nothing, and the gate stays usable`, async () => {
        let accepts = 0;
        let stale: ReturnType<typeof send>[number] | undefined;
        let before: { turns: number; reports: number; contexts: number } | undefined;
        const r = await gateDrive({ lane, approve: false, control: true, retry: true, retryPolicy: { redrives: 3 },
          scriptOverride: { 2: planFrames(PLAN_V3) },
          install: x => {
            // The recovery lane exists on this run, so the stale revise would start a revision through accept().
            x.spy(PlanRevisionRecovery.prototype, "accept", (orig, _s, a) => { accepts++; return orig(...a); });
            return [];
          },
          drive: async x => {
            await toRejoinedRevisedGate(x);
            const acceptsBefore = accepts;
            assert.deepEqual(held(x), { admits: false, reason: "phase-held" }, "the renewed context holds the gate's phase");
            before = { turns: x.turns.length, reports: x.acks.filter(a => a.body.status === "awaiting_approval").length, contexts: countContexts(x.events) };
            stale = send(x.runId, row("revise_plan", "stale", binding))[0]!;
            assert.ok(await x.waitFor(() => api.isApplied(x.runId, stale!.id)), "the stale revise is final (disposed of), not left queued");
            assert.equal(x.turns.length, before.turns, "no revision turn ran");
            assert.deepEqual(held(x), { admits: false, reason: "phase-held" }, "the renewed context stays phase-held");
            assert.equal(accepts, acceptsBefore, "no revisionRecovery.accept side effect");
            assert.equal(x.acks.filter(a => a.body.status === "awaiting_approval").length, before.reports, "the gate was not republished");
            assert.equal(countContexts(x.events), before.contexts, "no further context");
            await tail(x)();
          } });
        assert.equal(stale !== undefined && before !== undefined, true);
        assert.deepEqual(r.captureErrors, []);
        assert.equal(r.states.some(s => s.status === "completed"), true, r.states.map(s => `${s.status}:${s.failure_reason ?? ""}`).join(","));
        assert.equal(r.defer.begins, r.defer.ends);
        tokenScan(r);
      });
    }
  }
});

describe("issue #4806 m2 (10): an unbound revise after an applied switch", { timeout: 90_000 }, () => {
  it("ordinary: acted on as a human revise (today's disposition), and only then the phase is released", async () => {
    let seen: { before: unknown; turns: number } | undefined;
    const r = await gateDrive({ lane: "ordinary", approve: false, control: true, scriptOverride: { 2: planFrames(PLAN_V3) },
      drive: async x => {
        await toRejoinedRevisedGate(x);
        assert.deepEqual(held(x), { admits: false, reason: "phase-held" }, "held before the revise is acted on");
        seen = { before: held(x), turns: x.turns.length };
        const unbound = send(x.runId, row("revise_plan", "no binding", { gate_binding: "unbound" }))[0]!;
        assert.equal(unbound.gate_binding, "unbound");
        assert.ok(await x.waitFor(() => x.acks.some(a => isV3Gate(a.body))), "the unbound revise was acted on: the next plan was presented");
        assert.equal(x.turns.length, seen.turns + 1, "one revision turn ran for it");
        assert.equal(x.turns.at(-1)!.admits, true, "a human revise that was acted on released the phase");
        assert.equal(x.turns.at(-1)!.token, NEW_TOKEN);
        send(x.runId, row("approve_plan"));
        await x.waitFor(() => x.finished());
      } });
    assert.ok(seen);
    assert.equal(r.states.some(s => s.status === "completed"), true, r.states.map(s => `${s.status}:${s.failure_reason ?? ""}`).join(","));
    tokenScan(r);
  });
});

// ---------------------------------------------------------------------------------------------
// (11) settleGateVerdict, called directly through the runner instance: which verdicts release the renewed context.
// ---------------------------------------------------------------------------------------------
describe("issue #4806 m2 (11): settleGateVerdict releases the phase only for a human revise with an input id", { timeout: 30_000 }, () => {
  type Settle = (flight: unknown, verdict: unknown, recovery: undefined, auto: boolean) => void;
  const make = () => {
    const runner = runnerWith(() => ({ executor: { run: async () => ({ branch: "b" }) } as never }), fakeGitlab().gitlab);
    const released: unknown[] = [];
    (runner as unknown as { memoryRuntime: unknown }).memoryRuntime = { commands: { releasePhase: (token: unknown) => { released.push(token); return true; } } };
    const settle = ((runner as unknown as { settleGateVerdict: Settle }).settleGateVerdict).bind(runner);
    const context = { id: "ctx" };
    const token = Symbol("phase");
    const flight = { workerMemory: { context, phaseToken: token, revisionContext: undefined as unknown } };
    return { settle, released, flight, context, token };
  };
  const cases: Array<[string, Record<string, unknown>, boolean]> = [
    ["a bound human revise", { kind: "revise", feedback: "f", inputId: 5, sourceGateRevision: 2 }, true],
    // ADR-4201 #4806 residual 6: an unbound human revise steering accepted releases the hold as it does today.
    ["an unbound human revise (input id, no source gate revision)", { kind: "revise", feedback: "f", inputId: 5 }, true],
    ["an automatic checker revise (with an input id)", { kind: "revise", feedback: "f", inputId: 5, automatic: true }, false],
    ["a revise with no input id", { kind: "revise", feedback: "f" }, false],
    ["an approve", { kind: "approve" }, false],
  ];
  for (const [name, verdict, releases] of cases) {
    it(`${name}: ${releases ? "releases the token and records the revision context" : "keeps the token and records no revision context"}`, () => {
      const { settle, released, flight, context, token } = make();
      settle(flight, verdict, undefined, false);
      if (releases) {
        assert.deepEqual(released, [token]);
        assert.equal(flight.workerMemory.phaseToken, undefined);
        assert.equal(flight.workerMemory.revisionContext, context);
      } else {
        assert.deepEqual(released, []);
        assert.equal(flight.workerMemory.phaseToken, token);
        assert.equal(flight.workerMemory.revisionContext, undefined);
      }
    });
  }
});

// ---------------------------------------------------------------------------------------------
// (11a) a known decline ends deferral without settling the revise; an unknown result cannot release the window
// ---------------------------------------------------------------------------------------------
describe("issue #4806 (11a): acknowledgement of a declined or unconfirmed revised gate", { timeout: 90_000 }, () => {
  for (const outcome of ["declined", "unknown"] as const) {
    it(`ordinary: ${outcome} does not settle the revise and only a known decline releases the window`, async () => {
      let atWait: { begins: number; ends: number } | undefined;
      const r = await gateDrive({ lane: "ordinary", control: true, approve: false,
        install: x => {
          if (outcome === "unknown") {
            x.spy(client, "reportState", async (orig, _client, args) => {
              const ack = await orig(...args) as Awaited<ReturnType<typeof client.reportState>>;
              return isV2Gate(args[1] as Parameters<typeof isV2Gate>[0]) ? { ...ack, applied: undefined } : ack;
            });
          }
          return [];
        },
        drive: async x => {
          assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
          api.answerStateOnce(x.runId, isV2Gate, { httpStatus: 409, runStatus: "running", gateRevision: 1 });
          const revise = x.sendRevise();
          assert.ok(await x.waitFor(() => x.acks.some(a => isV2Gate(a.body)) && x.waitTrace.filter(e => e === "enter").length >= 2),
            "the revised gate's verdict wait was entered");
          assert.equal(api.isApplied(x.runId, revise.id), false, "the revise is still replayable");
          atWait = { begins: x.defer.begins, ends: x.defer.ends };
          x.cancel();
          await x.waitFor(() => x.finished());
        } });
      assert.ok(atWait);
      assert.deepEqual(atWait, { begins: 1, ends: outcome === "declined" ? 1 : 0 });
      assert.equal(r.defer.begins, r.defer.ends, "the executor released the window when the gate exited");
    });
  }
});

describe("issue #4806: an unapplied ordinary gate after an in-place switch", { timeout: 90_000 }, () => {
  it("returns to presentation instead of rejoining an unpublished gate", async () => {
    let publishedAfterApply: boolean | undefined;
    await gateDrive({ lane: "ordinary", control: true, approve: false,
      install: x => {
        api.answerStateOnce(x.runId, body => body.status === "awaiting_approval", { httpStatus: 409, runStatus: "running", gateRevision: 0 });
        return [];
      },
      drive: async x => {
        assert.ok(await x.waitFor(() => x.waitTrace.includes("enter")), "the first gate wait was entered");
        const acks = x.acks.filter(a => a.body.status === "awaiting_approval");
        assert.equal(acks.length, 1);
        assert.notEqual(acks[0]!.ack.applied, true, "the API did not apply the first presentation");
        x.requestSwitch("op-1", NEW_TOKEN);
        assert.ok(await x.waitFor(() => api.applyRequests.length === 1), "the switch applied");
        assert.ok(await x.waitFor(() => x.waitTrace.filter(e => e === "enter").length >= 2), "the gate wait resumed after apply");
        publishedAfterApply = x.acks.some(a => a.body.status === "awaiting_approval" && a.ack.applied === true);
        x.cancel();
        await x.waitFor(() => x.finished());
      },
    });
    assert.equal(publishedAfterApply, true, "the post-apply wait must be backed by an applied gate ACK");
  });
});

// ---------------------------------------------------------------------------------------------
// (11b) renewParkedWorkerMemory, called directly: never renew onto an already-aborted replacement signal.
// ---------------------------------------------------------------------------------------------
describe("issue #4806 (11b): renewal skips an already-aborted replacement cancel or lifecycle signal", { timeout: 30_000 }, () => {
  const sentinel = new Error("renewal began");
  const make = (abort: "cancel" | "lifecycle" | "none") => {
    const runner = runnerWith(() => ({ executor: { run: async () => ({ branch: "b" }) } as never }), fakeGitlab().gitlab);
    const r = runner as unknown as { memoryRuntime: unknown; client: { memoryIncarnation: unknown };
      renewParkedWorkerMemory: (flight: unknown, site: string) => void };
    let begun = 0;
    r.memoryRuntime = { begin: () => { begun++; throw sentinel; }, commands: { holdPhase: () => Symbol("phase") } };
    const cancel = new AbortController();
    const lifecycle = new AbortController();
    if (abort === "cancel") cancel.abort(new Error("deferred now-pause abort"));
    if (abort === "lifecycle") lifecycle.abort(new Error("deferred abort"));
    const steering = {
      pendingCredentialSwitch: () => undefined, getPauseMode: () => undefined, isCancelled: () => false,
      claimFence: () => undefined, terminalLifecycleSignal: () => new AbortController().signal,
      lifecycleSignal: () => lifecycle.signal,
    };
    const incarnation = { worker_id: "w", register_nonce: "n" };
    Object.defineProperty(r, "client", { value: { memoryIncarnation: incarnation }, configurable: true });
    const memory = { parkedSwitchRetired: true as boolean | undefined, incarnation,
      held: false, hold: undefined, ended: false, spent: 0, lifecycleRevision: 0,
      claim: { claim_generation: 1, memory_episode: 1, memory_policy: {} } };
    const flight = { runId: "r", workerMemory: memory, steering, cancel };
    return { renew: () => r.renewParkedWorkerMemory(flight, "plan_gate"), memory, begun: () => begun };
  };
  for (const abort of ["cancel", "lifecycle"] as const) {
    it(`an aborted replacement ${abort} signal: no context begins and the marker is consumed`, () => {
      const m = make(abort);
      m.renew();
      assert.equal(m.begun(), 0, "no renewed context");
      assert.equal(m.memory.parkedSwitchRetired, undefined, "the marker was consumed");
    });
  }
  it("control: with live signals the renewal begins a context", () => {
    const m = make("none");
    assert.throws(() => m.renew(), (e: unknown) => e === sentinel);
    assert.equal(m.begun(), 1);
  });
});

// ---------------------------------------------------------------------------------------------
// (12) Ordinary record discards
// ---------------------------------------------------------------------------------------------
describe("issue #4806 m2 (12): the ordinary gate's published wait record", { timeout: 90_000 }, () => {
  it("a newer gate replaces the record: the continuation re-joins the revised gate's wait, republishing nothing", async () => {
    let first: ReturnType<typeof slot>, second: ReturnType<typeof slot>;
    let ids: string[] = [], reports = 0;
    const r = await gateDrive({ lane: "ordinary", control: true, approve: false,
      drive: async x => {
        assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
        first = slot(x);
        x.sendRevise();
        assert.ok(await x.waitFor(() => x.acks.some(a => isV2Gate(a.body)) && x.waitTrace.filter(e => e === "enter").length >= 2), "revised gate waits");
        second = slot(x);
        const gates = x.acks.filter(a => a.body.status === "awaiting_approval");
        ids = gates.map(a => String(a.body.presentation_id));
        reports = gates.length;
        assert.ok(first && second && first.gate !== second.gate && first.wait !== second.wait, "each gate published its own wait");
        x.requestSwitch("op-1", NEW_TOKEN);
        assert.ok(await x.waitFor(() => x.waitTrace.filter(e => e === "enter").length >= 3 && countContexts(x.events) >= 2), "re-joined");
        assert.equal(slot(x), second, "the record is still the revised gate's, not the first gate's");
        assert.equal(x.acks.filter(a => a.body.status === "awaiting_approval").length, reports, "nothing was republished");
        send(x.runId, row("approve_plan"));
        await x.waitFor(() => x.finished());
      } });
    assert.equal(ids.length, 2);
    assert.notEqual(ids[0], ids[1]);
    const applied = r.events.indexOf("apply:answered");
    assert.equal(r.events.slice(applied).includes("report:awaiting_approval"), false, "no gate report after the apply");
    assert.equal(r.states.filter(s => s.status === "awaiting_approval" && s.presentation_id !== undefined).length, 2, "exactly the two presentations");
    assert.equal(r.states.some(s => s.status === "completed"), true);
    // The approve acted on the revised gate (revision 2).
    assert.equal(r.acks.filter(a => isV2Gate(a.body)).length, 1);
  });

  it("a terminal failure of the wait discards the record at once, before teardown", async () => {
    const outcomes: Array<{ failed: boolean; record: unknown }> = [];
    let parked: unknown;
    const rejected = await gateDrive({ lane: "ordinary", control: true, approve: false,
      install: x => {
        api.answerStateOnce(x.runId, b => b.status === "awaiting_approval", { httpStatus: 409, runStatus: "awaiting_approval", gateRevision: 1, reason: "gate_presentation_conflict" });
        return [];
      },
      afterGatePlan: (x, o) => { outcomes.push({ failed: "error" in o, record: slot(x) }); },
      drive: async x => { assert.ok(await x.waitFor(() => outcomes.length >= 1), "the gate wait ended"); } });
    assert.equal(outcomes[0]!.failed, true, "the first gate's wait was rejected (a refused presentation)");
    assert.equal(outcomes[0]!.record, undefined, "the record is gone right after the rejection");
    assert.equal(rejected.logs.some(l => /api refused the gate presentation/.test((l as { msg?: string }).msg ?? "")), true);
    // Control: the same observation point sees the record while the gate waits, and none after a verdict.
    const seen: Array<{ failed: boolean; record: unknown }> = [];
    await gateDrive({ lane: "ordinary", control: true, approve: false,
      afterGatePlan: (x, o) => { seen.push({ failed: "error" in o, record: slot(x) }); },
      drive: async x => {
        assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1));
        parked = slot(x);
        send(x.runId, row("approve_plan"));
        await x.waitFor(() => x.finished());
      } });
    assert.notEqual(parked, undefined, "the record exists while the gate waits");
    assert.deepEqual(seen[0], { failed: false, record: undefined }, "and is discarded when a verdict is taken");
  });
});

// ---------------------------------------------------------------------------------------------
// (13) PlanRevisionReplacedError (the plan-revision-retry lane) reopens the defer window.
// ---------------------------------------------------------------------------------------------
const failFrames = async function* (): AsyncIterable<SDKMessage> {
  yield { type: "result", subtype: "success", is_error: true, api_error_status: 429, terminal_reason: "api_error",
    result: "API Error: 429", session_id: SESSION } as unknown as SDKMessage;
};

describe("issue #4806 m2 (13): a replacement revise reopens the window", { timeout: 90_000 }, () => {
  for (const lane of ["ordinary", "checked"] as const) {
    it(`${lane}: the replacement opens a second balanced window and the switch trips only after the revised gate's applied ACK`, async () => {
      let xr!: GateX;
      const r = await gateDrive({ lane, control: true, approve: false, retry: true, retryPolicy: { redrives: 0 },
        install: x => { xr = x; return []; },
        scriptOverride: { 1: failFrames, 2: failFrames, 3: () => { xr.requestSwitch("op-1", NEW_TOKEN); return planFrames(PLAN_V2)(); } },
        drive: async x => {
          assert.ok(await x.waitFor(() => x.acks.some(a => a.body.status === "awaiting_approval") && x.waitTrace.length >= 1), "first gate waits");
          const source = api.gateOf(x.runId).revision;
          x.sendRevise("I");
          assert.ok(await x.waitFor(() => feed(x.runId).some(t => t.includes("retry allowance exhausted"))), "I's turn failed and the allowance was exhausted");
          assert.equal(x.defer.begins, 1);
          assert.equal(x.defer.ends, 0, "I's window is still open while the replacement is awaited");
          send(x.runId, row("revise_plan", "J", { gate_binding: "bound", gate_revision: source }));
          assert.ok(await x.waitFor(() => api.applyRequests.length >= 1), "the switch applied");
          assert.ok(await x.waitFor(() => x.waitTrace.filter(e => e === "enter").length >= 2 && countContexts(x.events) >= 2), "re-joined and renewed");
          send(x.runId, row("approve_plan"));
          await x.waitFor(() => x.finished());
        } });
      const defers = r.events.filter(e => e.startsWith("defer:"));
      assert.deepEqual(defers, ["defer:begin", "defer:end", "defer:begin", "defer:end"], r.events.join(","));
      assert.deepEqual({ begins: r.defer.begins, ends: r.defer.ends }, { begins: 2, ends: 2 });
      const at = (e: string, from = 0): number => r.events.indexOf(e, from);
      const firstEnd = at("defer:end"), secondBegin = at("defer:begin", firstEnd);
      assert.ok(firstEnd < secondBegin && secondBegin < at("turn:3"), "the replacement's window opened before its turn");
      const acked = at("gate:v2-acked");
      assert.ok(acked > secondBegin, "the revised gate was acknowledged inside the second window");
      assert.ok(at("trip") > acked, `no trip before the revised gate's applied ACK: ${r.events.join(",")}`);
      assert.ok(at("apply") > at("trip"));
      assert.equal(r.events.filter(e => e === "apply").length, 1);
      assert.equal(r.turns.length >= 4, true, `turns: ${r.turns.length}`);
      for (const t of r.turns.slice(0, 4)) assert.equal(t.token, OLD_TOKEN, `turn ${t.index} ran before the apply`);
      assert.equal(r.states.some(s => s.status === "completed"), true, r.states.map(s => `${s.status}:${s.failure_reason ?? ""}`).join(","));
      tokenScan(r);
    });
  }
});

// ---------------------------------------------------------------------------------------------
// (14) memory.ended alone; (15) the renewed context's own lifecycle listener
// ---------------------------------------------------------------------------------------------
describe("issue #4806 m2 (14): memory.ended alone", { timeout: 90_000 }, () => {
  it("an invalidation callback that leaves the incarnation unchanged ends through the retained recovery arm", async () => {
    let invalidate: (() => void) | undefined;
    let before: unknown;
    const r = await gateDrive({ lane: "ordinary", approve: false,
      install: x => {
        x.spy(x.memory, "subscribeInvalidation", (orig, _s, a) => { invalidate ??= a[0] as () => void; return orig(...a); });
        return [];
      },
      duringApply: x => {
        before = (x.runner as unknown as { client: { memoryIncarnation: unknown } }).client.memoryIncarnation;
        // The runner's own subscription callback, called directly: ended is set, the incarnation is not touched.
        invalidate!();
        assert.equal(memoryOf(x).ended, true);
        assert.equal(memoryOf(x).held, false);
        assert.equal(memoryOf(x).hold, undefined);
        assert.equal((x.runner as unknown as { client: { memoryIncarnation: unknown } }).client.memoryIncarnation, before, "incarnation unchanged");
        return Promise.resolve();
      },
      drive: async x => { await x.waitFor(() => false, 15_000); } });
    assert.equal(r.events.includes("apply:answered"), true, "the switch applied");
    assert.equal(contexts(r), 1, `no renewal: ${r.events.join(",")}`);
    assert.equal(logCount(r, RETAINED_RECOVERY), 1, "ended the flight through the retained recovery arm");
    assert.equal(r.turns.length, 1);
    assert.equal(r.states.some(s => s.status.startsWith("credential_switch")), false);
    assert.equal(r.states.some(s => s.status === "completed"), false);
  });
});

describe("issue #4806 m2 (15): the renewed context's own lifecycle listener", { timeout: 90_000 }, () => {
  it("retires the renewed context when only the current lifecycle signal aborts", async () => {
    const watched: AbortSignal[] = [];
    let retiredAtOnce = false;
    const r = await gateDrive({ lane: "ordinary", approve: false,
      install: x => {
        x.spy(RunRunner.prototype, "watchMemoryContext", (orig, _s, a) => {
          watched.push((a[0] as { steering: SteeringChannel }).steering.lifecycleSignal());
          return orig(...a);
        });
        return [];
      },
      drive: async x => {
        assert.ok(await x.waitFor(() => watched.length >= 2), "renewed and watched");
        const st = x.steering();
        const flight = x.flight() as { cancel: AbortController };
        assert.equal(watched.length, 2, "initial watch and the renewal's");
        assert.notEqual(watched[1], watched[0], "the renewal watches the fresh lifecycle signal of the re-armed channel");
        assert.equal(watched[1], st.lifecycleSignal(), "and it is the current one");
        assert.ok(memoryOf(x).context !== undefined, "the renewed context is live");
        // Only the CURRENT lifecycle signal aborts: the flight-level signals (cancel, terminal lifecycle, shutdown) do not.
        st.abortLifecycle(new Error("probe: lifecycle only"), false);
        assert.equal(flight.cancel.signal.aborted, false);
        assert.equal(st.terminalLifecycleSignal().aborted, false);
        // The listener runs synchronously inside abort(); the flight's teardown (which retires the context too) is later.
        retiredAtOnce = memoryOf(x).context === undefined;
        x.cancel();
        await x.waitFor(() => false, 15_000);
      } });
    assert.equal(retiredAtOnce, true, "the renewed context was retired, synchronously, by its own lifecycle listener");
    assert.equal(contexts(r), 2);
  });
});
