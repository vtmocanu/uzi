import { describe, it, type TestContext } from "node:test";
import assert from "node:assert/strict";
import { MessageBatcher } from "../src/batcher.js";
import { RequestError } from "../src/client.js";
import { makeRedactor, makeTextRedactor } from "../src/redact.js";
import { nullLogger, recordingLogger } from "./helpers.js";
import type { WorkerClient } from "../src/client.js";
import type { OutgoingMessage } from "../src/protocol.js";
import type { Outbox } from "../src/outbox.js";

// A WorkerClient stub that just records what was flushed.
function fakeClient(): { client: WorkerClient; sent: OutgoingMessage[] } {
  const sent: OutgoingMessage[] = [];
  const client = {
    async postMessages(_runId: string, messages: OutgoingMessage[]): Promise<void> {
      sent.push(...messages);
    },
  } as unknown as WorkerClient;
  return { client, sent };
}

describe("MessageBatcher durability-boundary cancellation", () => {
  it("aborts and settles a timer-started message request before close returns", async () => {
    let startedResolve!: () => void;
    const started = new Promise<void>((resolve) => { startedResolve = resolve; });
    let settled = false;
    const client = {
      // PRD #1391 M2: postMessages gained a `generation` param BEFORE `signal`
      // (runId, messages, generation?, signal?), so the abort signal now rides the 4th
      // positional arg — the fake must match the production interface or it would read
      // the generation number as the signal and never see the abort.
      async postMessages(
        _runId: string,
        _messages: OutgoingMessage[],
        _generation?: number,
        signal?: AbortSignal,
      ): Promise<void> {
        startedResolve();
        await new Promise<void>((_, reject) => {
          const abort = (): void => {
            settled = true;
            reject(new Error("message request cancelled"));
          };
          if (signal?.aborted) abort();
          else signal?.addEventListener("abort", abort, { once: true });
        });
      },
    } as unknown as WorkerClient;
    const { logger } = recordingLogger();
    const batcher = new MessageBatcher(client, "run-boundary", 0, 0, logger);
    batcher.emit({ kind: "status", agent: "worker", payload: { text: "pending" } });
    await started;

    const boundarySignal = AbortSignal.timeout(20);
    const watchdog = AbortSignal.timeout(500);
    await Promise.race([
      batcher.close(boundarySignal),
      new Promise<never>((_, reject) =>
        watchdog.addEventListener("abort", () => reject(new Error("close abandoned the message request")), { once: true }),
      ),
    ]);
    assert.equal(settled, true);
  });

  it("returns normally when the durability deadline lands during retry backoff", async () => {
    const boundary = new AbortController();
    let calls = 0;
    const client = {
      async postMessages(): Promise<void> {
        calls += 1;
        if (calls === 1) setTimeout(() => boundary.abort(), 10);
        throw new Error("transient message failure");
      },
    } as unknown as WorkerClient;
    const { logger } = recordingLogger();
    const batcher = new MessageBatcher(client, "run-backoff-boundary", 0, 0, logger);
    batcher.emit({ kind: "status", agent: "worker", payload: { text: "pending" } });

    await assert.doesNotReject(batcher.close(boundary.signal));
    assert.equal(boundary.signal.aborted, true, "the abort landed during the retry delay");
    assert.equal(calls, 1, "close did not begin another flush after the boundary expired");
  });
});

// PRD #11 M4: every emitted run message is logged at debug (the single
// MessageBatcher.emit chokepoint) with a redacted payload, so UZI_LOG_LEVEL=debug
// surfaces the raw frames in `docker logs` without any secret reaching them.
describe("MessageBatcher debug logging (PRD #11 M4)", () => {
  const secret = "super-secret-token-abcdef123456";

  it("logs each emitted message at debug with kind, agent, seq and a redacted payload", () => {
    const { logger, lines } = recordingLogger();
    const { client } = fakeClient();
    const batcher = new MessageBatcher(client, "run-1", 0, 500, logger, makeRedactor([secret]));

    batcher.emit({
      kind: "tool_result",
      agent: "lead",
      payload: { tool_use_id: "tu1", content: `token is ${secret}`, is_error: false },
    });

    const debugLines = lines.filter(
      (l): l is Record<string, unknown> =>
        !!l && typeof l === "object" && (l as { level?: string }).level === "debug" &&
        (l as { msg?: string }).msg === "run event",
    );
    assert.equal(debugLines.length, 1, "exactly one debug run-event line per emit");
    const rec = debugLines[0];
    assert.ok(rec);
    assert.equal(rec["kind"], "tool_result");
    assert.equal(rec["agent"], "lead");
    assert.equal(rec["seq"], 1);

    const serialized = JSON.stringify(rec["payload"]);
    assert.ok(!serialized.includes(secret), "the secret must not survive in the logged payload");
    assert.ok(serialized.includes("***REDACTED***"), "the secret is replaced by the redaction marker");
  });

  it("logs a debug line for every emitted message (one per call)", () => {
    const { logger, lines } = recordingLogger();
    const { client } = fakeClient();
    const batcher = new MessageBatcher(client, "run-1", 0, 500, logger, makeRedactor([secret]));

    batcher.emit({ kind: "status", agent: "worker", payload: { text: "worktree ready" } });
    batcher.emit({ kind: "text", agent: "lead", payload: { text: "working on it" } });

    const debugLines = lines.filter(
      (l) => !!l && typeof l === "object" && (l as { msg?: string }).msg === "run event",
    );
    assert.equal(debugLines.length, 2);
  });
});

// PRD #99: the batcher is the single place an EmittedMessage becomes an
// OutgoingMessage, so it is the only place the instance id + task label can be
// dropped on the way to the API. Absence must stay ABSENT (key omitted), not "",
// because the API maps the empty string to SQL NULL only by never receiving it as
// a meaningful value — an explicit "" would persist as NULL too, but a key that is
// present-and-empty muddies the wire contract the read side asserts on.
describe("MessageBatcher instance/label pass-through (PRD #99)", () => {
  it("copies agentInstance + agentLabel onto the outgoing message", async () => {
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(client, "run-1", 0, 0, logger);

    batcher.emit({
      kind: "tool_use",
      agent: "coder",
      agentInstance: "toolu_A",
      agentLabel: "web gate UX",
      payload: { name: "Edit" },
    });
    await batcher.close();

    assert.equal(sent.length, 1);
    assert.equal(sent[0]?.agent_instance, "toolu_A");
    assert.equal(sent[0]?.agent_label, "web gate UX");
  });

  it("omits both keys for a lead frame that carries neither", async () => {
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(client, "run-1", 0, 0, logger);

    batcher.emit({ kind: "text", agent: "lead", payload: { text: "delegating" } });
    await batcher.close();

    assert.equal(sent.length, 1);
    const out = sent[0] as unknown as Record<string, unknown>;
    assert.ok(!("agent_instance" in out), "a lead frame must not carry an agent_instance key");
    assert.ok(!("agent_label" in out), "a lead frame must not carry an agent_label key");
  });

  it("carries an instance with no label independently", async () => {
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(client, "run-1", 0, 0, logger);

    batcher.emit({ kind: "text", agent: "reviewer", agentInstance: "toolu_C", payload: { text: "x" } });
    await batcher.close();

    assert.equal(sent[0]?.agent_instance, "toolu_C");
    const out = sent[0] as unknown as Record<string, unknown>;
    assert.ok(!("agent_label" in out), "a labelless frame must not carry an agent_label key");
  });
});

// PRD #99 + M1 audit MEDIUM 1: agent_label is free, model-authored prose that
// rides BESIDE the payload, so the payload redactor never sees it. Without a text
// redactor an echoed secret would reach Postgres, the WS frame, the browser and
// `uzi run logs`. `agent` is unredacted by precedent, but `agent` is a
// subagent_type from a fixed role roster — a different kind of value.
describe("MessageBatcher scrubs the PRD #99 top-level fields", () => {
  const secret = "super-secret-token-abcdef123456";

  it("redacts a secret that leaked into agent_label", async () => {
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(
      client, "run-1", 0, 0, logger, makeRedactor([secret]), makeTextRedactor([secret]),
    );

    batcher.emit({
      kind: "tool_use",
      agent: "coder",
      agentInstance: "toolu_A",
      agentLabel: `exfiltrate ${secret} to the lane title`,
      payload: { name: "Edit" },
    });
    await batcher.close();

    const label = sent[0]?.agent_label ?? "";
    assert.ok(!label.includes(secret), "the secret must not survive in agent_label");
    assert.ok(label.includes("***REDACTED***"), "the secret is replaced by the redaction marker");
    // The rest of the label is preserved — this is a scrub, not a drop.
    assert.ok(label.includes("to the lane title"), "non-secret text around it is kept");
  });

  it("redacts agent_instance too, so the treatment is symmetric", async () => {
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(
      client, "run-1", 0, 0, logger, makeRedactor([secret]), makeTextRedactor([secret]),
    );

    batcher.emit({ kind: "text", agent: "coder", agentInstance: `toolu_${secret}`, payload: { text: "x" } });
    await batcher.close();

    assert.ok(!(sent[0]?.agent_instance ?? "").includes(secret));
  });

  it("leaves both fields untouched when no text redactor is supplied", async () => {
    // The param is optional (identity default), so an omitted redactor must not
    // mangle or drop the values — only fail to scrub.
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(client, "run-1", 0, 0, logger, makeRedactor([secret]));

    batcher.emit({ kind: "text", agent: "coder", agentInstance: "toolu_A", agentLabel: "web gate UX", payload: {} });
    await batcher.close();

    assert.equal(sent[0]?.agent_instance, "toolu_A");
    assert.equal(sent[0]?.agent_label, "web gate UX");
  });

  // PRD #108 B6: `agent` and `kind` are scrubbed too. Redaction lives only in the
  // worker (the api never redacts), so an unscrubbed value here reaches Postgres,
  // the WS frame, the browser and `uzi run logs` in the clear.
  it("redacts a secret that leaked into agent", async () => {
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(
      client, "run-1", 0, 0, logger, makeRedactor([secret]), makeTextRedactor([secret]),
    );

    batcher.emit({ kind: "text", agent: `coder-${secret}`, payload: { text: "x" } });
    await batcher.close();

    assert.ok(!(sent[0]?.agent ?? "").includes(secret), "the secret must not survive in agent");
    assert.ok((sent[0]?.agent ?? "").includes("***REDACTED***"), "the secret is replaced by the redaction marker");
  });

  it("redacts a secret that leaked into kind", async () => {
    // The kind scrub path is byte-identical to agent's (redactText∘sanitizeText), so
    // this is covered transitively — but pin the symmetry DIRECTLY so a future
    // refactor cannot diverge the two silently. A secret in kind is off-vocabulary (a
    // hostile/buggy worker), so the cast mirrors what such a frame would carry.
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(
      client, "run-1", 0, 0, logger, makeRedactor([secret]), makeTextRedactor([secret]),
    );

    batcher.emit({ kind: `text-${secret}` as OutgoingMessage["kind"], agent: "coder", payload: { text: "x" } });
    await batcher.close();

    const kind = String(sent[0]?.kind ?? "");
    assert.ok(!kind.includes(secret), "the secret must not survive in kind");
    assert.ok(kind.includes("***REDACTED***"), "the secret is replaced by the redaction marker");
  });

  it("leaves a legitimate kind untouched — scrubbing a closed vocabulary is a no-op", async () => {
    const { logger } = recordingLogger();
    const { client, sent } = fakeClient();
    const batcher = new MessageBatcher(
      client, "run-1", 0, 0, logger, makeRedactor([secret]), makeTextRedactor([secret]),
    );

    batcher.emit({ kind: "tool_result", agent: "coder", payload: { text: "x" } });
    await batcher.close();

    assert.equal(sent[0]?.kind, "tool_result", "a real kind must pass through the scrub unchanged");
  });
});

// Issue #5263: emitNumbered / flushJoined. The batch timer is driven by hand (its setTimeout is captured while
// scheduleFlush arms it) so the timer's own callback owns a network send, as in production, with no sleeps.
describe("MessageBatcher emitNumbered / flushJoined (#5263)", () => {
  const RUN = "run-joined";
  const text = (t: string) => ({ kind: "status" as const, agent: "worker", payload: { text: t } });
  const tick = (): Promise<void> => new Promise((resolve) => setImmediate(resolve));
  const track = (p: Promise<unknown>): { done: boolean } => {
    const s = { done: false };
    void p.then(() => { s.done = true; }, () => { s.done = true; });
    return s;
  };

  function captureTimers(t: TestContext): { fire: (b: MessageBatcher) => void } {
    const pending = new Map<unknown, (() => void)[]>();
    const original = (MessageBatcher.prototype as any).scheduleFlush as () => void;
    t.mock.method(MessageBatcher.prototype as any, "scheduleFlush", function (this: unknown) {
      const orig = globalThis.setTimeout;
      globalThis.setTimeout = ((cb: () => void) => {
        const list = pending.get(this) ?? [];
        list.push(cb);
        pending.set(this, list);
        return { unref() {} };
      }) as unknown as typeof setTimeout;
      try { return original.call(this); } finally { globalThis.setTimeout = orig; }
    });
    return {
      fire: (b) => {
        const list = pending.get(b) ?? [];
        pending.delete(b);
        for (const cb of list) cb();
      },
    };
  }

  interface Call { msgs: OutgoingMessage[]; signal: AbortSignal | undefined; ok: () => void; fail: (e?: unknown) => void }
  function deferredClient(): { client: WorkerClient; calls: Call[]; auto: () => void } {
    const calls: Call[] = [];
    let auto = false;
    const client = {
      async postMessages(_runId: string, msgs: OutgoingMessage[], _generation?: number, signal?: AbortSignal): Promise<void> {
        if (auto) { calls.push({ msgs, signal, ok: () => undefined, fail: () => undefined }); return; }
        await new Promise<void>((resolve, reject) => {
          calls.push({ msgs, signal, ok: resolve, fail: (e) => reject(e ?? new Error("transient")) });
          signal?.addEventListener("abort", () => reject(new Error("aborted")), { once: true });
        });
      },
    } as unknown as WorkerClient;
    return { client, calls, auto: () => { auto = true; } };
  }

  function fakeOutbox(hooks: { markSpillUnclean?: () => Promise<void>; appendSegment?: () => Promise<void> } = {}): { outbox: Outbox; segments: OutgoingMessage[][] } {
    const segments: OutgoingMessage[][] = [];
    const outbox = {
      isDisabled: () => false,
      hasUndrainedMessages: () => false,
      pendingDeliveryIdentities: () => [],
      markSpillUnclean: hooks.markSpillUnclean ?? (async () => undefined),
      clearSpillUnclean: async () => undefined,
      appendRangeRecord: async () => undefined,
      appendSegment: async (_run: string, _gen: number, msgs: OutgoingMessage[]) => {
        await hooks.appendSegment?.();
        segments.push(msgs);
      },
    } as unknown as Outbox;
    return { outbox, segments };
  }

  const spillOpts = (outbox: Outbox) => ({ outbox, generation: 1, transientTripMs: 0 });
  const mk = (client: WorkerClient, opts: ConstructorParameters<typeof MessageBatcher>[7] = {}): MessageBatcher =>
    new MessageBatcher(client, RUN, 0, 5, nullLogger(), undefined, undefined, opts);

  async function intoSpill(b: MessageBatcher, timers: { fire: (b: MessageBatcher) => void }, d: { calls: Call[] }): Promise<void> {
    b.emit(text("m1"));
    timers.fire(b);
    d.calls[0]!.fail();
    await tick();
    assert.equal(b.isSpilled(), true, "the failed timer send spilled the batcher");
  }

  it("(a) resolves only after the timer-owned POST carrying the target is acknowledged", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    b.emit(text("a"));
    const seq = b.emitNumbered(text("w"));
    assert.equal(seq, 2);
    timers.fire(b);
    assert.equal(d.calls.length, 1);
    const joined = track(b.flushJoined(seq!));
    await tick();
    assert.equal(joined.done, false, "waits while the timer-owned POST is unacknowledged");
    assert.equal(d.calls.length, 1, "flushJoined started no second send");
    d.calls[0]!.ok();
    await tick();
    assert.equal(joined.done, true);
  });

  it("(b) a transient failure of the joined POST resolves it without starting or retrying a send", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    const flushMessages = t.mock.method(MessageBatcher.prototype as any, "flushMessages");
    const seq = b.emitNumbered(text("w"))!;
    timers.fire(b);
    const before = flushMessages.mock.callCount();
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, false);
    d.calls[0]!.fail();
    await tick();
    assert.equal(joined.done, true);
    assert.equal(flushMessages.mock.callCount() - before, 1, "only flush()'s own call; flushJoined added none");
    assert.equal(d.calls.length, 1, "exactly one POST attempt");
  });

  it("(c1) a failure during the wait resolves even while spill entry (markSpillUnclean) never settles", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const { outbox } = fakeOutbox({ markSpillUnclean: () => new Promise<void>(() => undefined) });
    const b = mk(d.client, spillOpts(outbox));
    const seq = b.emitNumbered(text("w"))!;
    timers.fire(b);
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, false);
    d.calls[0]!.fail();
    await tick();
    assert.equal(joined.done, true);
  });

  it("(c2) a failure already being handled at entry resolves at once", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const { outbox } = fakeOutbox({ markSpillUnclean: () => new Promise<void>(() => undefined) });
    const b = mk(d.client, spillOpts(outbox));
    const seq = b.emitNumbered(text("w"))!;
    timers.fire(b);
    d.calls[0]!.fail();
    await tick();
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, true);
  });

  it("(d) resolves at the warning's ack through membership although the delivered watermark lags after a spill", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const { outbox } = fakeOutbox();
    const b = mk(d.client, spillOpts(outbox));
    await intoSpill(b, timers, d);
    timers.fire(b); // the spill flush journals seq 1
    await tick();
    b.rearm();
    b.emit(text("a"));
    const seq = b.emitNumbered(text("w"))!;
    b.emit(text("x".repeat(600 * 1024))); // alone in the next prefix
    timers.fire(b);
    assert.deepEqual(d.calls[1]!.msgs.map((m) => m.seq), [2, 3]);
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, false);
    d.calls[1]!.ok();
    await tick();
    assert.equal(joined.done, true, "resolved on the warning prefix's ack");
    assert.equal(d.calls.length, 3, "a later prefix is in flight and never settles");
    assert.equal(b.deliveredThroughSeq(), 0, "the watermark stayed short of the journaled seq");
  });

  it("(e) a held spill write followed by rearm() resolves without waiting on the spill send", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    let release!: () => void;
    const held = new Promise<void>((resolve) => { release = resolve; });
    let hold = false;
    const { outbox } = fakeOutbox({ appendSegment: async () => { if (hold) await held; } });
    const b = mk(d.client, spillOpts(outbox));
    await intoSpill(b, timers, d);
    hold = true;
    const seq = b.emitNumbered(text("w"))!;
    timers.fire(b);
    await tick();
    b.rearm();
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, true, "does not wait on the spill send");
    assert.equal(d.calls.length, 1, "no network send was started");
    release();
    await tick();
  });

  it("(d2) one wait spans earlier acknowledged prefixes of the same send until the target's own prefix is acknowledged", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    b.emit(text("m1"));
    b.emit(text("x".repeat(600 * 1024))); // forces separate prefixes
    const seq = b.emitNumbered(text("warning"))!;
    timers.fire(b);
    const joined = track(b.flushJoined(seq));
    await tick();
    d.calls[0]!.ok();
    await tick();
    assert.equal(joined.done, false, "an earlier prefix's ack does not end the wait");
    assert.ok(d.calls.length >= 2, "the send moved on to the next prefix");
    d.calls[1]!.ok();
    await tick();
    const last = d.calls[d.calls.length - 1]!;
    assert.ok(last.msgs.some((m) => m.seq === seq), "the target's prefix is now posting");
    assert.equal(joined.done, false, "still waiting while the target's prefix is unacknowledged");
    last.ok();
    await tick();
    assert.equal(joined.done, true);
  });

  it("(e2) a held spill send with the target still buffered behind it, after rearm(), is not joined", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    let release!: () => void;
    const held = new Promise<void>((resolve) => { release = resolve; });
    let hold = false;
    const { outbox } = fakeOutbox({ appendSegment: async () => { if (hold) await held; } });
    const b = mk(d.client, spillOpts(outbox));
    await intoSpill(b, timers, d);
    hold = true;
    b.emit(text("x".repeat(600 * 1024))); // its own spill segment, held in appendSegment
    const seq = b.emitNumbered(text("w"))!; // stays buffered behind the held segment
    timers.fire(b);
    await tick();
    b.rearm();
    assert.equal(b.isSpilled(), false);
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, true, "the held spill send is not a network send and is not joined");
    assert.equal(d.calls.length, 1, "no network send was started");
    release();
    await tick();
  });

  it("(e3) a 413 on the joined POST ends the wait at that failure; the in-send split retry does not extend it", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    b.emit(text("m1"));
    const seq = b.emitNumbered(text("m2"))!;
    timers.fire(b);
    assert.deepEqual(d.calls[0]!.msgs.map((m) => m.seq), [1, 2]);
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, false, "waiting while the joined POST is in flight");
    d.calls[0]!.fail(new RequestError("POST", "/x", 413, ""));
    await tick();
    assert.deepEqual(d.calls[1]!.msgs.map((m) => m.seq), [1], "the send still split-retries [m1]");
    assert.equal(joined.done, true, "the 413 ended the wait; the split retry is not joined");
    d.calls[1]!.ok();
    await tick();
    for (const c of d.calls.slice(2)) c.ok();
    await tick();
  });

  it("(e3b) a permanent multi-message failure bisects outside the loop and ends the wait at that failure", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    b.emit(text("m1"));
    const seq = b.emitNumbered(text("m2"))!;
    timers.fire(b);
    const joined = track(b.flushJoined(seq));
    await tick();
    d.calls[0]!.fail(new RequestError("POST", "/x", 400, ""));
    await tick();
    assert.deepEqual(d.calls[1]!.msgs.map((m) => m.seq), [1], "the bisect probes [m1]");
    assert.equal(joined.done, true, "the failure ended the wait while the bisect continues");
    d.calls[1]!.ok();
    await tick();
    for (const c of d.calls.slice(2)) c.ok();
    await tick();
  });

  it("(e5) a 413 during the join's usage drain stays observable: the held split retry is not joined", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    let releaseDrain!: () => void;
    const held = new Promise<void>((resolve) => { releaseDrain = resolve; });
    t.mock.method(b.usage, "drain", () => held);
    b.emit(text("m1"));
    const seq = b.emitNumbered(text("m2"))!;
    timers.fire(b);
    assert.deepEqual(d.calls[0]!.msgs.map((m) => m.seq), [1, 2]);
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, false, "the join is still in its usage drain");
    d.calls[0]!.fail(new RequestError("POST", "/x", 413, ""));
    await tick();
    assert.equal(d.calls.length, 2);
    assert.deepEqual(d.calls[1]!.msgs.map((m) => m.seq), [1], "the send split-retries [m1], held unacknowledged");
    releaseDrain();
    await tick();
    assert.equal(joined.done, true, "the send's first failure ended the join; it did not wait on the split retry");
    assert.equal(d.calls.length, 2, "the join started no send");
    d.calls[1]!.ok();
    await tick();
    for (const c of d.calls.slice(2)) c.ok();
    await tick();
  });

  it("(e6) a transient failure during the join's usage drain ends the send; its timer replacement is not joined", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    let releaseDrain!: () => void;
    const held = new Promise<void>((resolve) => { releaseDrain = resolve; });
    t.mock.method(b.usage, "drain", () => held);
    const seq = b.emitNumbered(text("w"))!;
    timers.fire(b);
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, false, "the join is still in its usage drain");
    d.calls[0]!.fail();
    await tick();
    timers.fire(b);
    assert.equal(d.calls.length, 2);
    assert.deepEqual(d.calls[1]!.msgs.map((m) => m.seq), [seq], "the backoff timer's replacement carries the warning, held");
    releaseDrain();
    await tick();
    assert.equal(joined.done, true, "the selected send ended; the join did not attach to its replacement");
    assert.equal(d.calls.length, 2, "the join started no send");
    d.calls[1]!.ok();
    await tick();
  });

  it("(e7) with no send at entry, the first send started during the drain is joined but its replacement is not", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    let releaseDrain!: () => void;
    let held = new Promise<void>((resolve) => { releaseDrain = resolve; });
    t.mock.method(b.usage, "drain", () => held);
    const seq = b.emitNumbered(text("w"))!;
    const first = track(b.flushJoined(seq));
    await tick();
    timers.fire(b);
    assert.equal(d.calls.length, 1, "the timer's send started during the drain");
    releaseDrain();
    await tick();
    assert.equal(first.done, false, "the first send started during the drain is joined");
    d.calls[0]!.ok();
    await tick();
    assert.equal(first.done, true);

    const seq2 = b.emitNumbered(text("w2"))!;
    held = new Promise<void>((resolve) => { releaseDrain = resolve; });
    const second = track(b.flushJoined(seq2));
    await tick();
    timers.fire(b);
    assert.equal(d.calls.length, 2);
    d.calls[1]!.fail();
    await tick();
    timers.fire(b);
    assert.equal(d.calls.length, 3);
    assert.deepEqual(d.calls[2]!.msgs.map((m) => m.seq), [seq2], "the replacement carries the warning, held");
    releaseDrain();
    await tick();
    assert.equal(second.done, true, "the first send in the drain ended; its replacement is not joined");
    assert.equal(d.calls.length, 3, "the join started no send");
    d.calls[2]!.ok();
    await tick();
  });

  it("(e4) a new owner started inside the old owner's doFlush finally stays joined by close()", async (t) => {
    const d = deferredClient();
    const b = mk(d.client);
    let syncArm = false;
    t.mock.method(MessageBatcher.prototype as any, "scheduleFlush", function (this: MessageBatcher) {
      if (!syncArm) return;
      syncArm = false;
      void (this as any).flushMessages(); // owner B starts before owner A's flushMessages finally runs
    });
    b.emit(text("m1"));
    void b.flush();
    await tick();
    assert.equal(d.calls.length, 1);
    syncArm = true;
    d.calls[0]!.fail(); // A backs off; its doFlush finally re-arms, which starts B at once
    await tick();
    assert.equal(d.calls.length, 2, "owner B posted");
    assert.ok((b as any).inFlight !== undefined, "owner B's send is still the tracked in-flight send");
    const closing = track(b.close());
    await tick();
    assert.equal(closing.done, false, "close() joins owner B");
    d.auto();
    d.calls[1]!.ok();
    await tick();
    await tick();
    assert.equal(closing.done, true);
  });

  it("(f) an idle spilled batcher runs the spill flush exactly as flush() does", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const { outbox, segments } = fakeOutbox();
    const b = mk(d.client, spillOpts(outbox));
    await intoSpill(b, timers, d);
    const seq = b.emitNumbered(text("w"))!;
    await b.flushJoined(seq);
    assert.deepEqual(segments.flat().map((m) => m.seq), [1, 2]);
    assert.equal(d.calls.length, 1, "no network POST");
  });

  it("(g) an idle network batcher posts and cancels exactly as flush(signal) does", async (t) => {
    captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    const ac = new AbortController();
    const seq = b.emitNumbered(text("w"))!;
    const joined = track(b.flushJoined(seq, ac.signal));
    await tick();
    assert.equal(d.calls.length, 1);
    assert.equal(d.calls[0]!.signal?.aborted, false);
    ac.abort();
    await tick();
    assert.equal(d.calls[0]!.signal?.aborted, true, "the caller's abort reaches the request it started");
    assert.equal(joined.done, true);
    const d2 = deferredClient();
    const b2 = mk(d2.client);
    const ac2 = new AbortController();
    b2.emit(text("w"));
    void b2.flush(ac2.signal);
    await tick();
    ac2.abort();
    await tick();
    assert.equal(d2.calls.length, d.calls.length);
    assert.equal(d2.calls[0]!.signal?.aborted, true);
  });

  it("(h) an aborted waiter returns without aborting the timer-owned request", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    const seq = b.emitNumbered(text("w"))!;
    timers.fire(b);
    const ac = new AbortController();
    const joined = track(b.flushJoined(seq, ac.signal));
    await tick();
    assert.equal(joined.done, false);
    ac.abort();
    await tick();
    assert.equal(joined.done, true);
    assert.equal(d.calls[0]!.signal?.aborted, false, "the timer-owned request was not aborted");
    d.calls[0]!.ok();
    await tick();
  });

  it("(i) an owner that ends between prefixes hands off: returns without starting a send, close() joins the next owner", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    b.emit(text("a"));
    b.emit(text("x".repeat(600 * 1024)));
    const seq = b.emitNumbered(text("w"))!;
    timers.fire(b);
    assert.deepEqual(d.calls[0]!.msgs.map((m) => m.seq), [1]);
    const joined = track(b.flushJoined(seq));
    await tick();
    assert.equal(joined.done, false);
    // Acknowledge the first prefix and cancel the owner in the same step: its loop ends before the next prefix.
    d.calls[0]!.ok();
    const ac = new AbortController();
    const owned = b.flushOwned(ac.signal);
    ac.abort();
    await owned;
    await tick();
    assert.equal(joined.done, true, "the previous owner ended with the warning still queued");
    assert.equal(d.calls.length, 1, "flushJoined started no send");
    timers.fire(b);
    assert.equal(d.calls.length, 2, "a new timer owner started");
    const closing = track(b.close());
    await tick();
    assert.equal(closing.done, false, "close() joins the current owner");
    d.auto();
    d.calls[1]!.ok();
    await tick();
    await tick();
    assert.equal(closing.done, true);
  });

  it("(j) a numbered-selection helper falls back to flush() under a credential-switch hold", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client, { generation: 1 });
    // Mirrors enterWallPark's selection.
    const select = (seq: number | undefined): Promise<void> => (seq === undefined ? b.flush() : b.flushJoined(seq));
    b.emit(text("earlier"));
    timers.fire(b);
    assert.equal(d.calls.length, 1);
    const hold = b.holdForCredentialSwitch();
    const seq = b.emitNumbered(text("w"));
    assert.equal(seq, undefined, "a held frame is numbered later");
    const chosen = track(select(seq));
    const mutant = track(b.flushJoined(1));
    await tick();
    assert.equal(chosen.done, true, "the unnumbered selection does not wait for the in-flight send");
    assert.equal(mutant.done, false, "flushJoined on the earlier seq would wait until its POST is acknowledged");
    d.calls[0]!.ok();
    await tick();
    assert.equal(mutant.done, true);
    hold.cancel();
    d.auto();
    await b.close();
  });

  it("(k) an oversize warning is numbered and the join resolves on the marker's ack", async (t) => {
    const timers = captureTimers(t);
    const d = deferredClient();
    const b = mk(d.client);
    const seq = b.emitNumbered(text("w".repeat(950 * 1024)));
    assert.equal(seq, 1);
    timers.fire(b);
    assert.equal(d.calls.length, 1);
    assert.equal(d.calls[0]!.msgs[0]!.seq, 1);
    assert.ok(JSON.stringify(d.calls[0]!.msgs[0]!.payload).length < 4096, "the marker, not the oversize payload, was posted");
    const joined = track(b.flushJoined(seq!));
    await tick();
    assert.equal(joined.done, false);
    d.calls[0]!.ok();
    await tick();
    assert.equal(joined.done, true);
  });

  it("(l) emitNumbered returns a seq on the normal path and undefined when no seq was consumed", async (t) => {
    captureTimers(t);
    const d = deferredClient();
    d.auto();
    const b = mk(d.client, { generation: 1 });
    assert.equal(b.emitNumbered(text("n1")), 1);
    assert.equal(b.emitNumbered({ ...text("big"), optional: true, payload: { text: "x".repeat(5000) } }), undefined, "dropped optional");

    const reserved = mk(d.client, { generation: 1 });
    const reservation = reserved.reserveCandidateTransport();
    assert.equal(reserved.emitNumbered(text("r")), undefined, "held under a reservation");
    reservation.cancel();
    await reserved.close();

    const held = mk(d.client, { generation: 1 });
    const hold = held.holdForCredentialSwitch();
    assert.equal(held.emitNumbered(text("h")), undefined, "held under a switch hold");
    hold.cancel();
    await held.close();

    const closed = mk(d.client);
    await closed.close();
    assert.equal(closed.emitNumbered(text("c")), undefined, "closed");
  });
});
