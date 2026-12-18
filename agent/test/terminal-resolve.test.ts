import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import { existsSync } from "node:fs";
import os from "node:os";
import path from "node:path";

import { Outbox, canonicalizeTerminalBody, type ReportRetirementContext } from "../src/outbox.js";
import { ActiveRunRegistry } from "../src/active-run-registry.js";
import {
  journalAndResolveTerminal,
  installTerminalWriteAhead,
  resolvePendingTerminal,
  makeTerminalOutboxDeps,
  type TerminalOutboxDeps,
} from "../src/terminal-resolve.js";
import { RequestError, WorkerClient } from "../src/client.js";
import { FakeApi } from "./fake-api.js";
import type { MessageGapsResponse, OutgoingMessage, StateAck, StateRequest } from "../src/protocol.js";
import { nullLogger, recordingLogger } from "./helpers.js";
import { makeScratchRoot } from "./fixture-repo.js";

// PRD #1391 Run B M3b — the write-ahead terminal-report SEND path. Every test drives the real
// Outbox store (a fresh mkdtemp root) plus a fake client + a scripted `send`, so the classification,
// gap-fill, fence negotiation and first-writer arbitration are exercised end to end against the real
// journal on disk.

const tmpRoots: string[] = [];
afterEach(async () => {
  for (const r of tmpRoots.splice(0)) await fs.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

async function mkOutbox(): Promise<{ outbox: Outbox; root: string }> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), "term-resolve-"));
  tmpRoots.push(dir);
  const root = path.join(dir, "outbox");
  const outbox = new Outbox({
    root,
    log: nullLogger(),
    runMaxBytes: 64 * 1024 * 1024,
    maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000,
  });
  await outbox.init();
  return { outbox, root };
}

/** A fake of the deps.client surface (hasFeature / getMessageGaps / postMessages). Scriptable per
 *  test; records the tombstone posts and the gaps reads. */
class FakeClient {
  features = new Set<string>();
  gapsCalls: Array<{ generation: number; through: number; cursor: number }> = [];
  postCalls: Array<{ msgs: OutgoingMessage[]; generation: number | undefined }> = [];
  gapsResponder: (through: number, cursor: number) => MessageGapsResponse = () => ({ gaps: [] });
  postResponder: (msgs: OutgoingMessage[], generation: number | undefined) => void = () => undefined;

  hasFeature(f: string): boolean {
    return this.features.has(f);
  }
  async getMessageGaps(
    _runId: string,
    generation: number,
    through: number,
    _limit?: number,
    cursor?: number,
  ): Promise<MessageGapsResponse> {
    this.gapsCalls.push({ generation, through, cursor: cursor ?? 0 });
    return this.gapsResponder(through, cursor ?? 0);
  }
  async postMessages(_runId: string, msgs: OutgoingMessage[], generation?: number): Promise<void> {
    this.postCalls.push({ msgs, generation });
    this.postResponder(msgs, generation);
  }
}

/** A scripted `send`: records every terminal body it is asked to send and returns the next scripted
 *  ack (or throws the next scripted error). */
function scriptedSend(acks: Array<StateAck | Error>): {
  send: (body: StateRequest) => Promise<StateAck>;
  bodies: StateRequest[];
} {
  const bodies: StateRequest[] = [];
  let i = 0;
  const send = async (body: StateRequest): Promise<StateAck> => {
    bodies.push(structuredClone(body));
    const next = acks[Math.min(i, acks.length - 1)];
    i++;
    if (next instanceof Error) throw next;
    return next ?? { applied: true, status: "completed" };
  };
  return { send, bodies };
}

function depsFor(outbox: Outbox, client: FakeClient, over: Partial<{ gapFillMax: number }> = {}): TerminalOutboxDeps {
  const d = makeTerminalOutboxDeps(outbox, client, {
    gapFillMax: over.gapFillMax ?? 10_000,
    terminalMaxBytes: 1 << 20,
    log: nullLogger(),
  });
  assert.ok(d, "deps built (outbox enabled)");
  return d;
}

it("unit 1: absent selected file reinstalls and the real helper sends and retires", async () => {
  const { outbox, root } = await mkOutbox();
  await outbox.journalTerminal("r1", 7, "running", 1, { status: "failed" });
  await fs.unlink(path.join(root, "r1", "terminal-7.json"));
  const client = new FakeClient();
  client.features.add("terminal_fence");
  const { send, bodies } = scriptedSend([{ applied: true, status: "completed" }]);
  await journalAndResolveTerminal(depsFor(outbox, client), { runId: "r1", claimGeneration: 7, phase: "running", messagesThroughSeq: 42, body: { status: "completed" }, send });
  assert.deepEqual(bodies, [{ status: "completed", messages_through_seq: 42 }]);
  assert.equal(outbox.hasPendingTerminal("r1", 7), false);
});

for (const unavailable of ["unreadable", "key_unavailable"] as const) {
  it(`unit 1: ${unavailable} selected winner defers then resolves only the original body and fence`, async () => {
    const { outbox, root } = await mkOutbox();
    const original = { status: "completed" as const, branch: "agent/original" };
    await outbox.journalTerminal("r1", 7, "running", 42, original);
    const file = path.join(root, "r1", "terminal-7.json");
    const bytes = await fs.readFile(file);
    const keyed = outbox as unknown as { key: Buffer | undefined };
    const key = keyed.key;
    const client = new FakeClient();
    client.features.add("terminal_fence");
    const { logger, lines } = recordingLogger();
    const deps = { ...depsFor(outbox, client), log: logger };
    const { send, bodies } = scriptedSend([{ applied: true, status: "completed" }]);
    if (unavailable === "unreadable") { await fs.unlink(file); await fs.mkdir(file); }
    else keyed.key = undefined;
    try {
      assert.deepEqual(await installTerminalWriteAhead(deps, { runId: "r1", claimGeneration: 7, phase: "running", messagesThroughSeq: 99, body: { status: "failed", failure_reason: "competing private body" } }), { journaled: false, deferred: true });
      await journalAndResolveTerminal(deps, { runId: "r1", claimGeneration: 7, phase: "running", messagesThroughSeq: 99, body: { status: "failed" }, send });
      assert.deepEqual(bodies, []);
      assert.equal(outbox.hasPendingTerminal("r1", 7), true);
      assert.equal(JSON.stringify(lines).includes("competing private body"), false);
      assert.equal(JSON.stringify(lines).includes("terminal journaled write-ahead"), false);
      assert.equal(JSON.stringify(lines).includes("reserve exhausted"), false);
      assert.ok(lines.some((line: any) => line.msg === "outbox: selected terminal winner unavailable; deferring outcome"));
    } finally {
      keyed.key = key;
      if (unavailable === "unreadable") { await fs.rmdir(file); await fs.writeFile(file, bytes); }
    }
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: 7, send });
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: 7, send });
    assert.deepEqual(bodies, [{ ...original, messages_through_seq: 42 }]);
    assert.equal(outbox.hasPendingTerminal("r1", 7), false);
  });
}

it("unit 1: malformed selected winner defers unjournaled fallback and retains invalid bytes", async () => {
  const { outbox, root } = await mkOutbox();
  await outbox.journalTerminal("r1", 7, "running", 1, { status: "completed", branch: "agent/original" });
  const file = path.join(root, "r1", "terminal-7.json");
  await fs.writeFile(file, "{");
  const client = new FakeClient();
  client.features.add("terminal_fence");
  const { send, bodies } = scriptedSend([{ applied: true, status: "failed" }]);
  await journalAndResolveTerminal(depsFor(outbox, client), { runId: "r1", claimGeneration: 7, phase: "running", messagesThroughSeq: 42, body: { status: "failed" }, send });
  assert.deepEqual(bodies, []);
  assert.equal(outbox.hasPendingTerminal("r1", 7), false);
  assert.equal(await outbox.hasPendingPolicyOutcome("r1"), true);
  assert.equal(await fs.readFile(file, "utf8"), "{");
});

it("unit 1: no selected winner with unavailable key retains unjournaled fallback", async () => {
  const { outbox } = await mkOutbox();
  const deps = depsFor(outbox, new FakeClient());
  const keyed = outbox as unknown as { key: Buffer | undefined };
  const key = keyed.key;
  const { send, bodies } = scriptedSend([{ applied: true, status: "failed" }]);
  try {
    keyed.key = undefined;
    await journalAndResolveTerminal(deps, { runId: "r1", claimGeneration: 7, phase: "running", messagesThroughSeq: 42, body: { status: "failed" }, send });
  } finally { keyed.key = key; }
  assert.deepEqual(bodies, [{ status: "failed" }]);
});

const GEN = 7;
const FENCE = 42;

for (const [reply, ack] of [
  ["200", { applied: true, status: "completed" }],
  ["terminal 409", { applied: false, status: "cancelled" }],
] as const) {
  it(`${reply} still attempts retirement when the advisory settled marker rejects`, async t => {
    const { outbox, root } = await mkOutbox();
    await outbox.journalTerminal("r1", GEN, "running", FENCE, { status: "completed" });
    const bytes = await fs.readFile(path.join(root, "r1", `terminal-${GEN}.json`));
    const mark = t.mock.method(outbox, "markTerminalServerSettled", async () => {
      throw new Error("advisory marker failure");
    });
    // Model a custody guard refusing unlink, so the real journal remains and its
    // conservative advertising can be checked after the retirement attempt.
    const retire = t.mock.method(outbox, "retireTerminal", async (run: string, gen: number, context?: ReportRetirementContext) => {
      assert.equal(run, "r1");
      assert.equal(gen, GEN);
      assert.ok(context?.expectedIdentity, "retirement keeps the authenticated send identity");
      return false;
    });
    const { logger, lines } = recordingLogger();
    const deps = { ...depsFor(outbox, new FakeClient()), log: logger };
    const { send } = scriptedSend([ack]);
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send });
    assert.equal(mark.mock.calls.length, 1);
    assert.equal(retire.mock.calls.length, 1, "advisory failure must not skip retirement");
    assert.equal(outbox.hasPendingTerminal("r1", GEN), true);
    assert.equal(outbox.listPendingTerminals()[0]?.server_settled, undefined);
    assert.deepEqual(await fs.readFile(path.join(root, "r1", `terminal-${GEN}.json`)), bytes);
    const registry = new ActiveRunRegistry(() => outbox.listPendingTerminals(), () => 0);
    assert.equal(registry.claimsPausedByPendingOverflow(), true, "failed mark remains conservative");
    assert.ok(lines.some(line => {
      const item = line as Record<string, unknown>;
      return item.level === "debug" && item.run_id === "r1" && item.claim_generation === GEN;
    }));
  });
}

describe("resolvePendingTerminal / journalAndResolveTerminal (PRD #1391 Run B M3b)", () => {
  it("journals BEFORE the first POST; the fence is the durable emitted tail; sent only with terminal_fence", async () => {
    const { outbox, root } = await mkOutbox();
    const client = new FakeClient();
    client.features.add("terminal_fence");
    const deps = depsFor(outbox, client);

    let journalExistedAtSend = false;
    let sentFence: number | undefined = -1;
    const send = async (body: StateRequest): Promise<StateAck> => {
      journalExistedAtSend = existsSync(path.join(root, "r1", `terminal-${GEN}.json`));
      sentFence = body.messages_through_seq;
      return { applied: true, status: "completed" };
    };

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: FENCE,
      body: { status: "completed", branch: "agent/issue-9" },
      send,
    });

    assert.equal(journalExistedAtSend, true, "the journal was on disk before the first POST");
    assert.equal(sentFence, FENCE, "the sent fence is the durable emitted tail passed in, never a server value");
    // 200 applied ⇒ retired.
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0, "a 200 retires the journal");
    assert.equal(outbox.hasPendingTerminal("r1", GEN), false, "no pending terminal remains after a 200");
    assert.equal(existsSync(path.join(root, "r1", `terminal-${GEN}.json`)), false, "the journal file was unlinked");
  });

  it("emits the 'terminal journaled write-ahead' line BEFORE the first send (the e2e outbox phase gates its outage on it)", async () => {
    // The e2e phase 52 M6 cases (3/4/5) wait for this exact log line to know the run has REACHED and
    // JOURNALED its terminal while the api is down, instead of a fixed sleep the slow CI lane blew.
    // Renaming or dropping it, or moving it after the send, silently re-breaks that nightly gate — so
    // pin the string, the fields, and that it lands durable-before-first-send here.
    const { outbox, root } = await mkOutbox();
    const client = new FakeClient();
    const { logger, lines } = recordingLogger();
    const deps = makeTerminalOutboxDeps(outbox, client, { gapFillMax: 10_000, terminalMaxBytes: 1 << 20, log: logger });
    assert.ok(deps, "deps built (outbox enabled)");

    const journaledLine = () =>
      lines.find(
        (l): l is { msg: string; run_id: unknown; claim_generation: unknown; messages_through_seq: unknown } =>
          typeof l === "object" && l !== null && (l as { msg?: unknown }).msg === "outbox: terminal journaled write-ahead",
      );

    let lineExistedAtSend = false;
    const send = async (_body: StateRequest): Promise<StateAck> => {
      lineExistedAtSend = journaledLine() !== undefined;
      return { applied: true, status: "completed" };
    };

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: FENCE,
      body: { status: "completed" },
      send,
    });

    assert.equal(lineExistedAtSend, true, "the journaled-write-ahead line was emitted before the first send");
    const line = journaledLine();
    assert.ok(line, "the journaled-write-ahead line was emitted");
    assert.equal(line?.run_id, "r1", "the line carries the run id (the harness greps it per-run)");
    assert.equal(line?.claim_generation, GEN, "the line carries the claim generation");
    assert.equal(line?.messages_through_seq, FENCE, "the line carries the durable emitted tail (fence)");
    assert.equal(existsSync(path.join(root, "r1", `terminal-${GEN}.json`)), false, "a 200 still retired the journal");
  });

  it("does NOT send messages_through_seq to an api that never advertised terminal_fence (D9)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient(); // no terminal_fence feature
    const deps = depsFor(outbox, client);
    const { send, bodies } = scriptedSend([{ applied: true, status: "completed" }]);

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: FENCE,
      body: { status: "completed" },
      send,
    });

    assert.equal(bodies[0]?.messages_through_seq, undefined, "no fence on the wire without terminal_fence");
  });

  it("a 409 `running` KEEPS the journal; a later resolve retires it once the api commits (response-loss-after-commit)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);

    // First send: a benign 409 running (nothing changed server-side) → keep.
    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 0,
      body: { status: "failed", failure_reason: "x" },
      send: scriptedSend([{ applied: false, status: "running" }]).send,
    });
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1, "a 409 running keeps the journal");

    // A later resolve: the api had actually committed (the ack was lost) and now answers a 409 whose
    // returned status is terminal → retire.
    await resolvePendingTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      send: scriptedSend([{ applied: false, status: "completed" }]).send,
    });
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0, "a 409 terminal retires the journal");
    assert.equal(outbox.hasPendingTerminal("r1", GEN), false);
  });

  it("a stale_claim 409 stale-retires LOCALLY: increments stale_retired, no server write, never rebinds", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);
    const scripted = scriptedSend([{ applied: false, status: "running", staleClaim: true }]);

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 3,
      body: { status: "completed" },
      send: scripted.send,
    });

    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0, "the journal is retired locally");
    assert.equal(outbox.depthFor("r1")?.staleRetired, 1, "the D11 stale-retired counter advanced by one");
    assert.equal(scripted.bodies.length, 1, "exactly ONE send — no rebind, no re-report under a new generation");
    assert.equal(client.postCalls.length, 0, "no server write (no tombstones, no rebind)");
  });

  it("a stale_revision_source 409 retires an obsolete reject locally without successful settlement", async t => {
    const { outbox } = await mkOutbox();
    const api = new FakeApi("terminal-source-fixture");
    const url = await api.listen();
    api.planRevisionRetries = true;
    api.seedGate("r1", { revision: 2, presentationId: "current", payload: { plan_md: "# current" } });
    // The owner verdict sets stop_kind before the API checks the report's source revision.
    api.setInputs("r1", [{ id: 1, kind: "reject_plan", gate_binding: "bound", gate_revision: 1 }]);
    const client = new WorkerClient(url, "terminal-source-fixture", "test", nullLogger());
    client.protocolFeatures = ["claim_generation_fence", "plan_revision_retry_v1"];
    const deps = makeTerminalOutboxDeps(outbox, client, {
      gapFillMax: 10_000, terminalMaxBytes: 1 << 20, log: nullLogger(),
    })!;
    const settled = t.mock.method(outbox, "markTerminalServerSettled");
    const acks: StateAck[] = [];
    try {
      await journalAndResolveTerminal(deps, {
        runId: "r1", claimGeneration: GEN, phase: "awaiting_approval", messagesThroughSeq: 0,
        body: { status: "failed", fail_origin: "plan_rejected", expected_gate_revision: 1, claim_generation: GEN },
        send: async body => {
          const ack = await client.reportState("r1", body);
          acks.push(ack);
          return ack;
        },
      });
      assert.equal(acks.length, 1);
      assert.equal(acks[0]?.staleRevisionSource, true, "real HTTP 409 is classified by WorkerClient");
      assert.equal(acks[0]?.applied, false);
      assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0);
      assert.equal(outbox.depthFor("r1")?.staleRetired, 1);
      assert.equal(settled.mock.callCount(), 0, "local retirement does not mark server settlement");
      assert.equal(api.states.length, 0, "obsolete reject never changes server state");
      assert.equal(api.gateRefusals.length, 0, "source refusal never increments presentation refusal counters");
      await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: body => client.reportState("r1", body) });
      assert.equal(api.stateAttempts, 1, "retired journal is not resent");
    } finally {
      await api.close();
    }
  });

  it("a source-fenced rejection journal stays pending without negotiated support", async t => {
    const { outbox } = await mkOutbox();
    const api = new FakeApi("source-rollback-fixture");
    const url = await api.listen();
    api.planRevisionRetries = true;
    api.seedGate("r1", { revision: 2, presentationId: "current", payload: { plan_md: "# current" } });
    api.setInputs("r1", [{ id: 1, kind: "reject_plan", gate_binding: "bound", gate_revision: 1 }]);
    const client = new WorkerClient(url, "source-rollback-fixture", "test", nullLogger());
    const deps = makeTerminalOutboxDeps(outbox, client, {
      gapFillMax: 10_000, terminalMaxBytes: 1 << 20, log: nullLogger(),
    })!;
    const settled = t.mock.method(outbox, "markTerminalServerSettled");
    try {
      await journalAndResolveTerminal(deps, {
        runId: "r1", claimGeneration: GEN, phase: "awaiting_approval", messagesThroughSeq: 0,
        body: { status: "failed", fail_origin: "plan_rejected", expected_gate_revision: 1, claim_generation: GEN },
        send: body => client.reportState("r1", body),
      });
      assert.equal(api.stateAttempts, 0, "no unfenced terminal POST");
      assert.equal(outbox.hasPendingTerminal("r1", GEN), true);
      assert.equal((await outbox.readTerminalJournal("r1", GEN))?.body.expected_gate_revision, 1);
      assert.equal(settled.mock.callCount(), 0);
      client.protocolFeatures = ["claim_generation_fence", "plan_revision_retry_v1"];
      await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: body => client.reportState("r1", body) });
      assert.equal(api.stateAttempts, 1);
      assert.equal(outbox.hasPendingTerminal("r1", GEN), false);
      assert.equal(outbox.depthFor("r1")?.staleRetired, 1);
      assert.equal(settled.mock.callCount(), 0, "source-stale disposal is not successful terminal settlement");
      assert.equal(api.states.length, 0);
    } finally { await api.close(); }
  });

  it("messages_pending triggers the GAP-FILL loop: missing seqs get per-seq tombstones (carrying the gen), then the terminal applies", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    client.features.add("terminal_fence");
    const deps = depsFor(outbox, client);
    // The gaps read reports seqs 2 and 3 missing in [1..3]; after the fill it is empty.
    let filled = false;
    client.gapsResponder = (_through, _cursor) => (filled ? { gaps: [] } : { gaps: [{ first: 2, last: 3 }] });
    client.postResponder = () => {
      filled = true;
    };
    // First send: messages_pending. Second send (after the fill): applied.
    const scripted = scriptedSend([
      { applied: false, status: "running", reason: "messages_pending" },
      { applied: true, status: "completed" },
    ]);

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 3,
      body: { status: "completed" },
      send: scripted.send,
    });

    assert.equal(client.postCalls.length, 1, "one tombstone batch was posted for the gap");
    const seqs = client.postCalls[0]?.msgs.map((m) => m.seq);
    assert.deepEqual(seqs, [2, 3], "one per-seq tombstone for each missing seq");
    assert.equal(client.postCalls[0]?.generation, GEN, "the tombstones carry the journal's claim generation");
    const kind = client.postCalls[0]?.msgs[0]?.kind;
    assert.equal(kind, "status", "the tombstone matches Run A's status/message_dropped shape");
    assert.equal(scripted.bodies.length, 2, "the terminal was re-sent after the fill");
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0, "the terminal applied and the journal retired");
  });

  it("a stale_claim on a tombstone append STOPS the fill and stale-retires the journal (D11)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);
    client.gapsResponder = () => ({ gaps: [{ first: 2, last: 2 }] });
    client.postResponder = () => {
      // A newer flight owns the run: the fenced tombstone append is refused stale_claim.
      throw new RequestError("POST", "/messages", 409, '{"disposition":"stale_claim"}');
    };
    const scripted = scriptedSend([{ applied: false, status: "running", reason: "messages_pending" }]);

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 3,
      body: { status: "completed" },
      send: scripted.send,
    });

    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0, "the journal is stale-retired, not left pending");
    assert.equal(outbox.depthFor("r1")?.staleRetired, 1, "stale_retired advanced");
    assert.equal(scripted.bodies.length, 1, "the terminal was NOT re-sent after the stale-claim stop");
  });

  it("gap_unrecoverable on the first send marks the journal BLOCKED (D13)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 3,
      body: { status: "completed" },
      send: scriptedSend([{ applied: false, status: undefined, reason: "gap_unrecoverable" }]).send,
    });

    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1, "the journal stays (blocked, not retired)");
    assert.equal(outbox.depthFor("r1")?.blockedReason, "gap_unrecoverable", "it is marked blocked with the reason");
  });

  it("a gap wider than gapFillMax marks the journal BLOCKED (never spins)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client, { gapFillMax: 5 });
    // A single 100-wide gap, far above the bound of 5 → blocked before any fill.
    client.gapsResponder = () => ({ gaps: [{ first: 1, last: 100 }] });

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 100,
      body: { status: "completed" },
      send: scriptedSend([{ applied: false, status: "running", reason: "messages_pending" }]).send,
    });

    assert.equal(outbox.depthFor("r1")?.blockedReason, "gap_unrecoverable", "past the bound ⇒ blocked");
    assert.equal(client.postCalls.length, 0, "nothing was posted once the hole was declared unrecoverable");
  });

  it("a send TRANSPORT failure leaves the journal for a later resolve, and never throws (a run-lane catch sees no second-failed path)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);

    // The send exhausts its retries and throws — resolve must swallow it and keep the journal.
    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 0,
      body: { status: "failed", failure_reason: "x" },
      send: scriptedSend([new Error("network down")]).send,
    });
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1, "the durable journal is kept for a later resolve");
    assert.equal(outbox.hasPendingTerminal("r1", GEN), true, "the executor catch can observe the journaled outcome");
  });

  it("two outcomes for one generation keep the FIRST durable install (D4): a racing completion cannot reverse a journaled failed", async () => {
    const { outbox, root } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);

    // First writer: `failed` (the permanent-failure hook). Its send is a benign keep (409 running).
    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 0,
      body: { status: "failed", failure_reason: "message transport failed" },
      send: scriptedSend([{ applied: false, status: "running" }]).send,
    });

    // A racing completion journals the SAME generation: the no-replace install adopts the first
    // winner, and its send resolves the ALREADY-journalled `failed` body (never the completed one).
    // Its send is a benign keep (409 running) so the journal file survives for inspection.
    const completion = scriptedSend([{ applied: false, status: "running" }]);
    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 0,
      body: { status: "completed", branch: "agent/issue-9" },
      send: completion.send,
    });

    // The on-disk journal is still the FIRST `failed`, and what the completion path sent was the
    // journalled `failed` (read from disk by resolvePendingTerminal), never its own `completed`.
    const raw = JSON.parse(await fs.readFile(path.join(root, "r1", `terminal-${GEN}.json`), "utf8")) as {
      body: { status: string };
    };
    assert.equal(raw.body.status, "failed", "the first durable winner (failed) stands");
    assert.equal(completion.bodies.at(-1)?.status, "failed", "the racing completion re-sent the journalled failed, not completed");
  });

  it("the canonicaliser runs ONCE: the journalled body and the sent body are byte-identical", async () => {
    const { outbox, root } = await mkOutbox();
    const client = new FakeClient();
    client.features.add("terminal_fence");
    const deps = depsFor(outbox, client);
    const { send, bodies } = scriptedSend([{ applied: false, status: "running" }]); // keep, so we can read the file

    const body: StateRequest = { status: "completed", branch: "agent/issue-9", report_md: "done" };
    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: FENCE,
      body,
      send,
    });

    const raw = JSON.parse(await fs.readFile(path.join(root, "r1", `terminal-${GEN}.json`), "utf8")) as {
      body: Record<string, unknown>;
    };
    const expected = canonicalizeTerminalBody(body as unknown as Record<string, unknown>, 1 << 20);
    assert.deepEqual(raw.body, expected, "the journalled body is the canonical body");
    // The sent body is the canonical body + only the fence (added at send time).
    const sent = { ...bodies[0] };
    delete sent.messages_through_seq;
    assert.deepEqual(sent, expected, "the sent body is the SAME canonical bytes, plus only the negotiated fence");
  });

  // N3 (real data-loss race): gap-fill declares a seq UNRECOVERABLE, so it must run ONLY on a run
  // whose message outbox is fully drained. A run that spilled during the same outage still has
  // undrained segments covering those seqs; the drainer will replay them, so tombstoning here would
  // race the drainer and destroy recoverable messages.
  it("N3: does NOT tombstone a run with UNDRAINED local segments — keeps the journal for after the drain", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);
    // The run spilled messages [1..3] to the outbox (undrained: the drainer has not replayed them).
    await outbox.appendSegment("r1", GEN, [
      { seq: 1, kind: "text", agent: "lead", payload: { text: "a" } },
      { seq: 2, kind: "text", agent: "lead", payload: { text: "b" } },
      { seq: 3, kind: "text", agent: "lead", payload: { text: "c" } },
    ]);
    // The gaps read WOULD report [1..3] missing; on the unfixed code that becomes 3 tombstones.
    client.gapsResponder = () => ({ gaps: [{ first: 1, last: 3 }] });

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 3,
      body: { status: "completed" },
      send: scriptedSend([{ applied: false, status: "running", reason: "messages_pending" }]).send,
    });

    assert.equal(client.postCalls.length, 0, "no tombstones posted while the run has undrained segments");
    assert.equal(client.gapsCalls.length, 0, "the gaps read is not even attempted (the run is not fully drained)");
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1, "the journal is KEPT for a later resolve after the drain");
    assert.equal(outbox.depthFor("r1")?.blockedReason, undefined, "and it is NOT marked blocked");
  });

  it("N3: a FULLY-DRAINED run with a genuine hole IS tombstoned (gap-fill proceeds)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    client.features.add("terminal_fence");
    const deps = depsFor(outbox, client);
    // The run spilled [1..2] and the drainer has already replayed + retired them, so the message
    // outbox is fully drained (records empty). The api still reports seq 3 as a genuine hole.
    await outbox.appendSegment("r1", GEN, [
      { seq: 1, kind: "text", agent: "lead", payload: { text: "a" } },
      { seq: 2, kind: "text", agent: "lead", payload: { text: "b" } },
    ]);
    await outbox.drainRun("r1", async () => undefined); // replay + retire → fully drained
    assert.equal(outbox.hasUndrainedMessages("r1"), false, "sanity: the run is fully drained");
    let filled = false;
    client.gapsResponder = (_through, _cursor) => (filled ? { gaps: [] } : { gaps: [{ first: 3, last: 3 }] });
    client.postResponder = () => {
      filled = true;
    };

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 3,
      body: { status: "completed" },
      send: scriptedSend([
        { applied: false, status: "running", reason: "messages_pending" },
        { applied: true, status: "completed" },
      ]).send,
    });

    assert.deepEqual(
      client.gapsCalls[0],
      { generation: GEN, through: 3, cursor: 0 },
      "the gaps read is fenced on the terminal journal's claim generation",
    );
    assert.equal(client.postCalls.length, 1, "the genuine hole on a fully-drained run WAS tombstoned");
    assert.deepEqual(client.postCalls[0]?.msgs.map((m) => m.seq), [3], "one per-seq tombstone for the hole");
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0, "the terminal applied and the journal retired");
  });

  // Nit: the stale-claim detection parses the top-level `disposition`, never a substring match on the
  // raw body — a `"stale_claim"` literal in an unrelated field must NOT be read as a stale claim.
  it("Nit: a 409 whose body mentions stale_claim in a NON-disposition field is NOT a stale-claim (parsed, not substring-matched)", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);
    client.gapsResponder = () => ({ gaps: [{ first: 2, last: 2 }] });
    client.postResponder = () => {
      // The 409 body carries the QUOTED literal "stale_claim" inside an ERROR field, not the
      // disposition. A substring match on '"stale_claim"' would misread this as stale; the parsed
      // top-level `disposition` read (undefined here) does not.
      throw new RequestError("POST", "/messages", 409, '{"error":"stale_claim"}');
    };
    const scripted = scriptedSend([{ applied: false, status: "running", reason: "messages_pending" }]);

    await journalAndResolveTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      phase: "running",
      messagesThroughSeq: 2,
      body: { status: "completed" },
      send: scripted.send,
    });

    // Not treated as stale ⇒ NOT stale-retired: the tombstone append is an ordinary transient error,
    // so the journal is KEPT for a later resolve and stale_retired never advances.
    assert.equal(outbox.depthFor("r1")?.staleRetired ?? 0, 0, "a non-disposition stale_claim mention does not stale-retire");
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1, "the journal is kept (transient append error), not stale-retired");
    assert.equal(scripted.bodies.length, 1, "no re-send (the append errored transiently)");
  });
});

// Issue #1512: single-flight per journal.
describe("resolvePendingTerminal single-flight (issue #1512)", () => {
  it("a default ('wait') caller serialises behind the in-flight resolve, then no-ops once it retired the journal", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    await outbox.journalTerminal("r1", GEN, "running", 0, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    let concurrent = 0;
    let maxConcurrent = 0;
    let sends = 0;
    const send = async (): Promise<StateAck> => {
      sends += 1;
      concurrent += 1;
      maxConcurrent = Math.max(maxConcurrent, concurrent);
      await gate;
      concurrent -= 1;
      return { applied: true, status: "failed" };
    };
    const owner = resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send });
    const waiterA = resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send });
    const waiterB = resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send, ifBusy: "wait" });
    // Wait for the OBSERVED event (the owner is inside its gated send), not a fixed delay, then give
    // the waiters a few macrotasks in which an unserialised one would have sent.
    for (let i = 0; i < 400 && sends === 0; i++) await new Promise((r) => setTimeout(r, 5));
    for (let i = 0; i < 5; i++) await new Promise((r) => setImmediate(r));
    assert.equal(sends, 1, "the waiters have not sent while the owner is in flight");
    release();
    await Promise.all([owner, waiterA, waiterB]);
    assert.equal(sends, 1, "the waiters re-read the journal, found it retired, and did not send");
    assert.equal(maxConcurrent, 1);
  });

  it("a 'wait' caller still sends if the owner left the journal pending", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    await outbox.journalTerminal("r1", GEN, "running", 0, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    let concurrent = 0;
    let maxConcurrent = 0;
    const tracked = (acks: StateAck[]) => {
      const inner = scriptedSend(acks);
      return {
        bodies: inner.bodies,
        send: async (...args: Parameters<typeof inner.send>) => {
          concurrent += 1;
          maxConcurrent = Math.max(maxConcurrent, concurrent);
          await new Promise((r) => setTimeout(r, 15)); // a send long enough for an unserialised peer to overlap it
          concurrent -= 1;
          return inner.send(...args);
        },
      };
    };
    const s1 = tracked([{ applied: false, status: "running" }]);
    const s2 = tracked([{ applied: true, status: "failed" }]);
    await Promise.all([
      resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: s1.send }),
      resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: s2.send }),
    ]);
    assert.equal(s1.bodies.length, 1);
    assert.equal(s2.bodies.length, 1, "serialised: the second resolve ran after the first kept the journal");
    assert.equal(maxConcurrent, 1, "the two sends never overlapped");
    assert.equal(outbox.hasPendingTerminal("r1", GEN), false);
  });

  it("a 'skip' caller returns at once while one is in flight, and a different generation is independent", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    await outbox.journalTerminal("r1", GEN, "running", 0, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    await outbox.journalTerminal("r1", GEN + 1, "running", 0, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    const owner = resolvePendingTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      send: async () => {
        await gate;
        return { applied: true, status: "failed" };
      },
    });
    const skipped = scriptedSend([{ applied: true, status: "failed" }]);
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: skipped.send, ifBusy: "skip" });
    assert.equal(skipped.bodies.length, 0, "skip did not send");
    const other = scriptedSend([{ applied: true, status: "failed" }]);
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN + 1, send: other.send, ifBusy: "skip" });
    assert.equal(other.bodies.length, 1, "a different generation is not blocked");
    release();
    await owner;
    // The registry entry is cleared: a later skip caller is no longer skipped.
    const later = scriptedSend([{ applied: true, status: "failed" }]);
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: later.send, ifBusy: "skip" });
    assert.equal(later.bodies.length, 0, "the journal is retired, so nothing to send (not skipped-forever)");
  });
});

// Issue #2950: a structured not-owned 404 on the run's /state report is permanent for the claim
// generation, so the journal is BLOCKED (kept byte-intact, never resent), never retired.
describe("run_not_owned /state refusal (issue #2950)", () => {
  const NOT_OWNED_BODY = '{"error":"run not found for this worker","reason":"run_not_owned"}';
  const statePath = (run: string): string => `/api/worker/runs/${run}/state`;
  const complete = (body: string): { complete: boolean; bytes: number } => ({ complete: true, bytes: Buffer.byteLength(body) });
  const notOwned = (): RequestError => new RequestError("POST", statePath("r1"), 404, NOT_OWNED_BODY, undefined, complete(NOT_OWNED_BODY));

  it("first-send 404 blocks the journal with run_not_owned; a second resolve sends nothing; body bytes unchanged", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    await outbox.journalTerminal("r1", GEN, "running", 0, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    const before = await outbox.readTerminalJournal("r1", GEN);
    const scripted = scriptedSend([notOwned()]);
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: scripted.send });
    assert.equal(scripted.bodies.length, 1);
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1, "kept, not retired");
    assert.equal(outbox.depthFor("r1")?.blockedReason, "run_not_owned");
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: scripted.send });
    assert.equal(scripted.bodies.length, 1, "a blocked journal is never resent");
    const after = await outbox.readTerminalJournal("r1", GEN);
    assert.equal(after?.blocked, true);
    assert.equal(after?.blockedReason, "run_not_owned");
    assert.deepEqual(after?.body, before?.body);
    assert.equal(JSON.stringify(after?.body), JSON.stringify(before?.body));
    assert.equal(after?.messagesThroughSeq, before?.messagesThroughSeq);
  });

  it("a 404 on the gap-fill re-send also blocks the journal", async () => {
    const { outbox } = await mkOutbox();
    const client = new FakeClient();
    const deps = depsFor(outbox, client);
    client.gapsResponder = () => ({ gaps: [{ first: 2, last: 2 }] });
    await outbox.journalTerminal("r1", GEN, "running", 3, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    const scripted = scriptedSend([{ applied: false, status: "running", reason: "messages_pending" }, notOwned()]);
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: scripted.send });
    assert.equal(scripted.bodies.length, 2);
    assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1);
    assert.equal(outbox.depthFor("r1")?.blockedReason, "run_not_owned");
    await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: scripted.send });
    assert.equal(scripted.bodies.length, 2, "no further sends");
  });

  // All shape/route/status controls carry complete wire evidence, so their own predicate must
  // refuse them. Missing/incomplete evidence has separate controls below.
  const controlError = (method: string, path: string, status: number, body: string): RequestError =>
    new RequestError(method, path, status, body, undefined, complete(body));
  const controls: Array<[string, RequestError]> = [
    ["plain 404 without reason", controlError("POST", statePath("r1"), 404, '{"error":"run not found for this worker"}')],
    ["HTML 404", controlError("POST", statePath("r1"), 404, "<html><body>404 page not found</body></html>")],
    ["wrong key (code instead of reason)", controlError("POST", statePath("r1"), 404, '{"error":"run not found for this worker","code":"run_not_owned"}')],
    ["extra key", controlError("POST", statePath("r1"), 404, '{"error":"run not found for this worker","reason":"run_not_owned","x":1}')],
    ["another run's path", controlError("POST", statePath("r2"), 404, NOT_OWNED_BODY)],
    ["GET method", controlError("GET", statePath("r1"), 404, NOT_OWNED_BODY)],
    ["409 with the same body", controlError("POST", statePath("r1"), 409, NOT_OWNED_BODY)],
    ["array body", controlError("POST", statePath("r1"), 404, "[]")],
    ["wrong error text", controlError("POST", statePath("r1"), 404, '{"error":"nope","reason":"run_not_owned"}')],
  ];
  controls.push(["exact body but no completeness evidence", new RequestError("POST", statePath("r1"), 404, NOT_OWNED_BODY)]);
  controls.push(["exact body but evidence says incomplete", new RequestError("POST", statePath("r1"), 404, NOT_OWNED_BODY, undefined, { complete: false, bytes: 0 })]);
  for (const [name, err] of controls) {
    it(`control: ${name} stays unblocked and resendable`, async () => {
      const { outbox } = await mkOutbox();
      const deps = depsFor(outbox, new FakeClient());
      await outbox.journalTerminal("r1", GEN, "running", 0, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
      const scripted = scriptedSend([err, { applied: true, status: "failed" }]);
      await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: scripted.send });
      assert.equal(outbox.depthFor("r1")?.pendingTerminal, 1);
      assert.equal(outbox.depthFor("r1")?.blockedReason, undefined, "not blocked");
      await resolvePendingTerminal(deps, { runId: "r1", claimGeneration: GEN, send: scripted.send });
      assert.equal(scripted.bodies.length, 2, "resent");
      assert.equal(outbox.depthFor("r1")?.pendingTerminal, 0, "then retired on the 200");
    });
  }
});

// Issue #2950: through the REAL WorkerClient, so the completeness evidence comes from toError's
// actual read of the wire body, not from a constructed RequestError.
describe("run_not_owned via the real client (issue #2950)", () => {
  const TOKEN = "worker-join-token-0123456789";
  const JSON_BODY = '{"error":"run not found for this worker","reason":"run_not_owned"}';
  let api: FakeApi;
  let baseUrl: string;
  beforeEach(async () => {
    api = new FakeApi(TOKEN);
    baseUrl = await api.listen();
  });
  afterEach(async () => {
    await api.close();
  });

  async function blockedAfter(client: WorkerClient): Promise<string | undefined> {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    await outbox.journalTerminal("r1", GEN, "running", 0, canonicalizeTerminalBody({ status: "failed" }, 1 << 20));
    await resolvePendingTerminal(deps, {
      runId: "r1",
      claimGeneration: GEN,
      send: (b) => client.reportState("r1", b),
    });
    return outbox.depthFor("r1")?.blockedReason;
  }
  const newClient = (fetchImpl?: typeof fetch): WorkerClient =>
    new WorkerClient(baseUrl, TOKEN, "0.1.0-test", nullLogger(), {
      sleep: async () => {},
      terminalRetrySchedule: [1],
      ...(fetchImpl ? { fetch: fetchImpl } : {}),
    });

  it("the api's exact body (JSON plus trailing newline) blocks the journal", async () => {
    api.sendRawState("r1", 404, JSON_BODY + "\n");
    assert.equal(await blockedAfter(newClient()), "run_not_owned");
  });

  it("valid JSON padded with whitespace past 1024 raw bytes (under the read cap) does not block", async () => {
    api.sendRawState("r1", 404, JSON_BODY + " ".repeat(2000));
    assert.equal(await blockedAfter(newClient()), undefined);
  });

  it("valid JSON, whitespace to the read cap, then garbage does not block", async () => {
    api.sendRawState("r1", 404, JSON_BODY + " ".repeat(4096 - JSON_BODY.length) + "garbage");
    assert.equal(await blockedAfter(newClient()), undefined);
  });

  it("a body whose stream fails mid-read does not block", async () => {
    const failing: typeof fetch = async () => {
      const enc = new TextEncoder();
      const body = new ReadableStream<Uint8Array>({
        start(c) { c.enqueue(enc.encode(JSON_BODY)); },
        pull() { throw new Error("connection reset"); },
      });
      return new Response(body, { status: 404 });
    };
    assert.equal(await blockedAfter(newClient(failing)), undefined);
  });

  it("toError keeps body text unchanged for an oversized body: first 4096 chars, trimmed", async () => {
    const big = "  " + "x".repeat(6000);
    api.sendRawState("r1", 404, big);
    const err = await newClient().reportState("r1", { status: "failed" }).then(() => undefined, (e: unknown) => e);
    assert.ok(err instanceof RequestError);
    assert.equal(err.body, "x".repeat(4094));
    assert.equal(err.bodyEvidence?.complete, false);
  });
});

// ── issue #5162, 17e: the unjournaled selection through the install and the direct helper ─────────────────────
// A store whose key is unavailable answers every terminal install `reserve_exhausted`, the path that sends the
// outcome unjournaled. The selection an opted-in install records is released when the install defers (a pending
// policy outcome found after the lock, or a throwing probe), so a later outcome of the same run and generation is
// not held out by a selection nobody owns; an install that did not opt in records nothing.
async function withKeyUnavailable<T>(outbox: Outbox, body: () => Promise<T>): Promise<T> {
  const keyed = outbox as unknown as { key: Buffer | undefined };
  const key = keyed.key;
  keyed.key = undefined;
  try { return await body(); } finally { keyed.key = key; }
}
const install5162 = { runId: "r1", claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE, body: { status: "completed" } as StateRequest };

describe("issue #5162 17e: the unjournaled selection through installTerminalWriteAhead", () => {
  it("an opted-in reserve_exhausted install records the selection and returns its token", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    const installed = await withKeyUnavailable(outbox, () => installTerminalWriteAhead(deps, { ...install5162, selectUnjournaled: true }));
    assert.equal(installed.journaled, false);
    assert.ok("canonical" in installed && typeof installed.selection === "symbol", "the token rides the result");
    assert.equal(outbox.hasUnjournaledSelection("r1", GEN), true);
    const competing = await withKeyUnavailable(outbox, () => installTerminalWriteAhead(deps, { ...install5162, selectUnjournaled: true }));
    assert.deepEqual(competing, { journaled: false, deferred: true, outstanding: true });
  });

  it("an install that did not opt in records no selection and returns no token", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    const installed = await withKeyUnavailable(outbox, () => installTerminalWriteAhead(deps, install5162));
    assert.equal(installed.journaled, false);
    assert.ok("canonical" in installed);
    assert.equal("selection" in installed, false);
    assert.equal(outbox.hasUnjournaledSelection("r1", GEN), false);
  });

  // The store state is the one r1-owned-rejection.test.ts uses for a terminal `reserve_exhausted` whose run also has a
  // pending policy outcome: a journaled terminal, 1024 policy flights of another run, and the terminal file replaced
  // by a symlink. With every flight held the install defers (`winner_unavailable`); once one flight is released the
  // outbox answers `reserve_exhausted` (and, opted in, records the selection) while `hasPendingPolicyOutcome` is true.
  async function reserveExhaustedWithPolicyOutcome() {
    const dir = makeScratchRoot("r1-17e-", await fs.realpath(os.tmpdir()));
    tmpRoots.push(dir);
    const root = path.join(dir, "outbox");
    const box = new Outbox({ root, log: nullLogger(), maxBytes: 1e6, runMaxBytes: 1e6, retentionMs: 1 });
    await box.init();
    const run = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa";
    const other = "cccccccc-cccc-4ccc-8ccc-cccccccccccc";
    assert.equal((await box.journalTerminal(run, GEN, "running", 0, { status: "failed" })).journaled, true);
    const tokens = Array.from({ length: 1024 }, (_, i) => box.reservePolicyFlight(other, i + 1));
    assert.ok(tokens.every((token) => token !== undefined));
    const file = path.join(root, run, `terminal-${GEN}.json`);
    const target = path.join(root, "untouched");
    await fs.writeFile(target, "untouched");
    await fs.unlink(file);
    await fs.symlink(target, file);
    box.releasePolicyFlight(tokens[0]!);
    const args = { runId: run, claimGeneration: GEN, phase: "running", messagesThroughSeq: 0, body: { status: "completed" } as StateRequest, selectUnjournaled: true as const };
    return { box, run, args, deps: depsFor(box, new FakeClient()), cleanup: () => { for (const token of tokens.slice(1)) box.releasePolicyFlight(token!); } };
  }

  it("a pending policy outcome found after the lock defers and releases the selection it just recorded", async () => {
    const { box, run, args, deps, cleanup } = await reserveExhaustedWithPolicyOutcome();
    try {
      // Watch the install's own journalTerminal call: it must answer reserve_exhausted AND hold the selection the
      // moment it returns, with the run's policy outcome already pending, so the deferral below is the post-lock one.
      const inner = box.journalTerminal.bind(box);
      const seen: Array<{ reason: unknown; held: boolean }> = [];
      box.journalTerminal = (async (...a: Parameters<Outbox["journalTerminal"]>) => {
        const r = await inner(...a);
        seen.push({ reason: r.journaled ? "journaled" : r.reason, held: box.hasUnjournaledSelection(run, GEN) });
        return r;
      }) as Outbox["journalTerminal"];
      const { logger, lines } = recordingLogger();
      const deferred = await installTerminalWriteAhead({ ...deps, log: logger }, args);
      assert.deepEqual(seen, [{ reason: "reserve_exhausted", held: true }], "the outbox recorded the selection before the install deferred");
      assert.equal(await box.hasPendingPolicyOutcome(run), true, "and the run has a pending policy outcome");
      assert.deepEqual(deferred, { journaled: false, deferred: true }, "a post-lock deferral is not an outstanding unjournaled terminal");
      assert.equal(box.hasUnjournaledSelection(run, GEN), false, "the selection the install recorded was released");
      assert.ok(lines.some((l) => (l as Record<string, unknown>).msg === "outbox: selected terminal winner unavailable; deferring outcome"));
      const later = await box.journalTerminal(run, GEN, "running", 0, { status: "failed" }, "terminal", { selectUnjournaled: true });
      assert.notEqual(later.journaled === false && later.reason, "unjournaled_selection",
        "a later outcome of the same run and generation is not held out by a selection nobody owns");
    } finally { cleanup(); }
  });

  it("a throwing policy probe after the lock propagates and leaves no selection behind", async t => {
    const { box, run, args, deps, cleanup } = await reserveExhaustedWithPolicyOutcome();
    try {
      const inner = box.journalTerminal.bind(box);
      const realProbe = box.hasPendingPolicyOutcome.bind(box);
      let armed = false;
      box.journalTerminal = (async (...a: Parameters<Outbox["journalTerminal"]>) => { const r = await inner(...a); armed = true; return r; }) as Outbox["journalTerminal"];
      t.mock.method(box, "hasPendingPolicyOutcome", async (id?: string) => { if (armed) throw new Error("probe failed"); return realProbe(id); });
      await assert.rejects(installTerminalWriteAhead(deps, args), /probe failed/);
      assert.equal(box.hasUnjournaledSelection(run, GEN), false, "the selection was released before the throw left");
    } finally { cleanup(); }
  });
});

describe("issue #5162: journalAndResolveTerminal as a direct caller on the unjournaled path", () => {
  const direct = { runId: "r1", claimGeneration: GEN, phase: "running", messagesThroughSeq: FENCE };

  it("an ACK without the run id is unresolved malformed_ack, warned once, and holds the selection", async () => {
    const { outbox } = await mkOutbox();
    const { logger, lines } = recordingLogger();
    const deps = { ...depsFor(outbox, new FakeClient()), log: logger };
    const { send, bodies } = scriptedSend([{ applied: true, status: "completed" }]);
    const first = await withKeyUnavailable(outbox, () => journalAndResolveTerminal(deps, { ...direct, body: { status: "completed" }, send }));
    assert.deepEqual(first, { kind: "unresolved", refusal: "malformed_ack" });
    assert.equal(lines.filter((l) => (l as Record<string, unknown>).level === "warn").length, 1);
    assert.equal(outbox.hasUnjournaledSelection("r1", GEN), true);
    // A follow-up of the same run and generation is held out rather than sent.
    const second = await withKeyUnavailable(outbox, () => journalAndResolveTerminal(deps, { ...direct, body: { status: "failed" }, send }));
    assert.deepEqual(second, { kind: "outstanding" });
    assert.deepEqual(bodies, [{ status: "completed" }], "only the first outcome reached the send");
  });

  it("an ACK naming the run is handled and releases the selection, so a follow-up sends", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    const { send, bodies } = scriptedSend([{ applied: true, status: "completed", runId: "r1" }, { applied: true, status: "failed", runId: "r1" }]);
    assert.deepEqual(await withKeyUnavailable(outbox, () => journalAndResolveTerminal(deps, { ...direct, body: { status: "completed" }, send })), { kind: "handled", disposition: "applied" });
    assert.equal(outbox.hasUnjournaledSelection("r1", GEN), false);
    assert.deepEqual(await withKeyUnavailable(outbox, () => journalAndResolveTerminal(deps, { ...direct, body: { status: "failed" }, send })), { kind: "handled", disposition: "applied" });
    assert.equal(bodies.length, 2);
  });

  it("a send that throws an unclassified error releases the selection so the caller's failed fallback can send", async () => {
    const { outbox } = await mkOutbox();
    const deps = depsFor(outbox, new FakeClient());
    const { send } = scriptedSend([new Error("api unreachable"), { applied: true, status: "failed", runId: "r1" }]);
    await assert.rejects(
      withKeyUnavailable(outbox, () => journalAndResolveTerminal(deps, { ...direct, body: { status: "completed" }, send })),
      /api unreachable/);
    assert.equal(outbox.hasUnjournaledSelection("r1", GEN), false);
    assert.deepEqual(await withKeyUnavailable(outbox, () => journalAndResolveTerminal(deps, { ...direct, body: { status: "failed" }, send })), { kind: "handled", disposition: "applied" });
  });
});
