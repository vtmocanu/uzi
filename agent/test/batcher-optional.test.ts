import { afterEach, describe, it, mock } from "node:test";
import assert from "node:assert/strict";
import { promises as fs } from "node:fs";
import os from "node:os";
import path from "node:path";
import { MessageBatcher, OPTIONAL_MAX_BYTES, type PermanentFailureInfo } from "../src/batcher.js";
import { Outbox } from "../src/outbox.js";
import { RequestError } from "../src/client.js";
import type { WorkerClient } from "../src/client.js";
import type { EmittedMessage } from "../src/executor.js";
import type { OutgoingMessage } from "../src/protocol.js";
import { sleep } from "../src/util.js";
import { nullLogger } from "./helpers.js";

/**
 * Issue #4842 M2a: optional frames (Codex usage checkpoints) in the shared batcher. An optional
 * frame's delivery failure must never trip, spill or tombstone, and must never change what happens
 * to the required frames behind it. Every test states the api's behaviour through a controllable
 * fake client; real timers with small batchMs/transientTripMs, no outbox unless the test is about
 * spilling.
 */

const RUN = "run-optional";
const CP = "codex_usage_checkpoint";

function eventOf(m: OutgoingMessage): string | undefined {
  return (m.payload as { event?: string }).event;
}

function reject(status: number, body = `{"error":"status ${status}"}`): RequestError {
  return new RequestError("POST", `/api/worker/runs/${RUN}/messages`, status, body);
}

interface Post {
  seqs: number[];
  msgs: OutgoingMessage[];
  at: number;
  /** The status this attempt got, undefined when accepted. */
  status: number | undefined;
}

interface Held {
  msgs: OutgoingMessage[];
  /** Settle the held POST: undefined accepts, a number rejects with that status. */
  settle: (status?: number) => void;
}

/** A client the test drives: `rule` answers each (non-held) POST, `holdNext` parks the next POSTs. */
class FakeApi {
  readonly posts: Post[] = [];
  readonly accepted: OutgoingMessage[] = [];
  readonly held: Held[] = [];
  rule: (msgs: OutgoingMessage[]) => number | undefined = () => undefined;
  private toHold = 0;
  readonly client = {
    postMessages: (_runId: string, msgs: OutgoingMessage[]): Promise<void> => {
      const post: Post = { seqs: msgs.map((m) => m.seq), msgs, at: Date.now(), status: undefined };
      this.posts.push(post);
      const finish = (status: number | undefined): void => {
        post.status = status;
        if (status !== undefined) throw reject(status);
        this.accepted.push(...msgs);
      };
      if (this.toHold > 0) {
        this.toHold -= 1;
        return new Promise<void>((resolve, rejectP) => {
          this.held.push({
            msgs,
            settle: (status) => {
              try {
                finish(status);
                resolve();
              } catch (e) {
                rejectP(e);
              }
            },
          });
        });
      }
      try {
        finish(this.rule(msgs));
      } catch (e) {
        return Promise.reject(e);
      }
      return Promise.resolve();
    },
  } as unknown as WorkerClient;

  holdNext(n = 1): void {
    this.toHold = n;
  }
}

async function until(cond: () => boolean, label: string, timeoutMs = 4000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!cond()) {
    if (Date.now() > deadline) assert.fail(`timed out waiting for: ${label}`);
    await sleep(2);
  }
}

function checkpoint(extra: Record<string, unknown> = {}): EmittedMessage {
  return {
    kind: "status",
    agent: "cross-checker",
    payload: { event: CP, subtype: "cross_check", modelUsage: { "gpt-x": { inputTokens: 10, outputTokens: 3 } }, ...extra },
    optional: true,
  };
}

function result(): EmittedMessage {
  return { kind: "status", agent: "cross-checker", payload: { event: "result", subtype: "cross_check", verdict: "approve" } };
}

function text(t: string): EmittedMessage {
  return { kind: "text", agent: "cross-checker", payload: { text: t } };
}

function make(
  api: FakeApi,
  opts: { batchMs?: number; lastSeq?: number; transientTripMs?: number; outbox?: Outbox; spillBufferBytes?: number; generation?: number } = {},
): { batcher: MessageBatcher; trips: PermanentFailureInfo[] } {
  const trips: PermanentFailureInfo[] = [];
  const batcher = new MessageBatcher(api.client, RUN, opts.lastSeq ?? 0, opts.batchMs ?? 5, nullLogger(), undefined, undefined, {
    transientTripMs: opts.transientTripMs ?? 60_000,
    ...(opts.generation !== undefined ? { generation: opts.generation } : {}),
    ...(opts.outbox ? { outbox: opts.outbox } : {}),
    ...(opts.spillBufferBytes !== undefined ? { spillBufferBytes: opts.spillBufferBytes } : {}),
    onPermanentFailure: (info) => {
      trips.push(info);
    },
  });
  return { batcher, trips };
}

const tmpRoots: string[] = [];
afterEach(async () => {
  for (const r of tmpRoots.splice(0)) await fs.rm(r, { recursive: true, force: true }).catch(() => undefined);
});

async function mkOutbox(rawWrite?: ConstructorParameters<typeof Outbox>[0]["rawWrite"]): Promise<Outbox> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), "batcher-optional-"));
  tmpRoots.push(dir);
  const o = new Outbox({
    root: path.join(dir, "outbox"),
    log: nullLogger(),
    runMaxBytes: 64 * 1024 * 1024,
    maxBytes: 512 * 1024 * 1024,
    retentionMs: 7 * 86_400_000,
    ...(rawWrite ? { rawWrite } : {}),
  });
  await o.init();
  return o;
}

describe("optional frame: owner race (held optional-only POST, then a required frame)", () => {
  for (const [name, status] of [["fatal", 401], ["transient", 503]] as const) {
    it(`a ${name} answer to the held optional-only POST does not trip; [checkpoint, result] follows at once`, async () => {
      const api = new FakeApi();
      const { batcher, trips } = make(api, { batchMs: 5, transientTripMs: 30 });
      api.holdNext(1);
      batcher.emit(checkpoint());
      await until(() => api.held.length === 1, "the optional-only POST is held");
      assert.deepStrictEqual(api.posts[0]!.seqs, [1]);

      batcher.emit(result());
      const before = Date.now();
      api.held[0]!.settle(status);

      await until(() => api.posts.length === 2, "the immediate retry");
      assert.ok(Date.now() - before < 100, "the retry is immediate, not a backed-off timer");
      assert.deepStrictEqual(api.posts[1]!.seqs, [1, 2], "checkpoint then result, in seq order, in one POST");
      assert.strictEqual(eventOf(api.posts[1]!.msgs[0]!), CP);
      await until(() => batcher.deliveredThroughSeq() === 2, "delivered");
      assert.strictEqual(batcher.isTripped(), false);
      assert.strictEqual(batcher.isSpilled(), false);
      assert.deepStrictEqual(trips, []);
      assert.strictEqual(batcher.undeliveredRequiredFromSeq(), undefined);
      await batcher.close();
    });
  }
});

describe("optional frame: mixed-batch 413 replacement (R3)", () => {
  const cpBody = (msgs: OutgoingMessage[]): boolean => msgs.some((m) => eventOf(m) === CP);

  function assertReplaced(api: FakeApi, batcher: MessageBatcher, trips: PermanentFailureInfo[]): void {
    assert.deepStrictEqual(api.posts[0]!.seqs, [1, 2], "the pair went first and was refused");
    assert.strictEqual(api.posts[0]!.status, 413);
    assert.deepStrictEqual(api.accepted.map((m) => m.seq), [1, 2], "marker then result, no gap");
    assert.strictEqual(eventOf(api.accepted[0]!), "message_dropped", "the marker rides the checkpoint's seq");
    assert.strictEqual(api.accepted[0]!.kind, "status");
    assert.deepStrictEqual(api.accepted[1]!.payload, result().payload, "the result's payload was accepted intact");
    const lastTwo = api.posts.slice(-2);
    assert.deepStrictEqual(lastTwo.map((p) => p.seqs), [[1], [2]], "marker and result are two separate POSTs");
    assert.ok(!api.accepted.some((m) => eventOf(m) === CP), "the original checkpoint was never accepted");
    assert.ok(!JSON.stringify(api.accepted).includes('"optional"'), "the flag never reaches the wire");
    assert.deepStrictEqual([...batcher.optionalTombstonedSeqs().seqs], [1]);
    assert.strictEqual(batcher.tombstonedSeqs().seqs.size, 0, "never in the required tombstone set");
    assert.strictEqual(batcher.tombstonedSeqs().overflow, false);
    assert.strictEqual(batcher.deliveredThroughSeq(), 2);
    assert.strictEqual(batcher.isTripped(), false);
    assert.strictEqual(batcher.isSpilled(), false);
    assert.deepStrictEqual(trips, []);
  }

  it("normal flush: the checkpoint becomes its marker, the result is accepted, splitLimit is cleared", async () => {
    const api = new FakeApi();
    api.rule = (msgs) => (cpBody(msgs) ? 413 : undefined);
    const { batcher, trips } = make(api, { batchMs: 5 });
    batcher.emit(checkpoint());
    batcher.emit(result());
    await until(() => batcher.deliveredThroughSeq() === 2, "result delivered");
    assertReplaced(api, batcher, trips);

    // splitLimit was cleared by the marker's success: three required frames ride one POST again.
    const n = api.posts.length;
    batcher.emit(text("a"));
    batcher.emit(text("b"));
    batcher.emit(text("c"));
    await until(() => batcher.deliveredThroughSeq() === 5, "tail delivered");
    assert.strictEqual(api.posts.length, n + 1);
    assert.deepStrictEqual(api.posts[n]!.seqs, [3, 4, 5]);
    await batcher.close();
  });

  it("close(): the same replacement drains the result", async () => {
    const api = new FakeApi();
    api.rule = (msgs) => (cpBody(msgs) ? 413 : undefined);
    const { batcher, trips } = make(api, { batchMs: 10_000 });
    batcher.emit(checkpoint());
    batcher.emit(result());
    assert.strictEqual(api.posts.length, 0, "nothing flushed before close");
    await batcher.close();
    assertReplaced(api, batcher, trips);
  });

  it("bisect variant: 400 on the pair, then 413 on the [checkpoint] half", async () => {
    const api = new FakeApi();
    api.rule = (msgs) => {
      if (!cpBody(msgs)) return undefined;
      return msgs.length > 1 ? 400 : 413;
    };
    const { batcher, trips } = make(api, { batchMs: 5 });
    batcher.emit(checkpoint());
    batcher.emit(result());
    await until(() => batcher.deliveredThroughSeq() === 2, "result delivered");
    assert.deepStrictEqual(api.posts.slice(0, 2).map((p) => [p.seqs, p.status]), [[[1, 2], 400], [[1], 413]]);
    assert.deepStrictEqual(api.accepted.map((m) => m.seq), [1, 2]);
    assert.strictEqual(eventOf(api.accepted[0]!), "message_dropped");
    assert.deepStrictEqual(api.accepted[1]!.payload, result().payload);
    assert.ok(!api.accepted.some((m) => eventOf(m) === CP));
    assert.deepStrictEqual([...batcher.optionalTombstonedSeqs().seqs], [1]);
    assert.strictEqual(batcher.tombstonedSeqs().seqs.size, 0);
    assert.strictEqual(batcher.isTripped(), false);
    assert.strictEqual(batcher.isSpilled(), false);
    assert.deepStrictEqual(trips, []);
    await batcher.close();
  });

  it("bisect variant through close()", async () => {
    const api = new FakeApi();
    api.rule = (msgs) => (cpBody(msgs) ? (msgs.length > 1 ? 400 : 413) : undefined);
    const { batcher, trips } = make(api, { batchMs: 10_000 });
    batcher.emit(checkpoint());
    batcher.emit(result());
    await batcher.close();
    assert.strictEqual(batcher.deliveredThroughSeq(), 2);
    assert.deepStrictEqual(api.accepted.map((m) => m.seq), [1, 2]);
    assert.ok(!api.accepted.some((m) => eventOf(m) === CP));
    assert.strictEqual(batcher.isTripped(), false);
    assert.deepStrictEqual(trips, []);
  });

  for (const variant of ["direct 413 on the pair", "bisect 400 then 413 on the checkpoint half"] as const) {
    it(`${variant}: a marker that shares no POST with the result, so a 400 on any multi-frame body never tombstones the result`, async () => {
      const api = new FakeApi();
      // Any body with more than one frame is refused 400, and the checkpoint is refused as too large.
      // If the marker rode with the result (a [marker, result] body) the bisector would tombstone the
      // required result without ever trying it alone.
      api.rule = (msgs) => {
        if (cpBody(msgs)) return variant === "direct 413 on the pair" ? 413 : msgs.length > 1 ? 400 : 413;
        return msgs.length > 1 ? 400 : undefined;
      };
      const { batcher, trips } = make(api, { batchMs: 5 });
      batcher.emit(checkpoint());
      batcher.emit(result());
      await until(() => batcher.deliveredThroughSeq() === 2, "result delivered");
      assert.deepStrictEqual(api.posts.slice(-2).map((p) => [p.seqs, p.status]), [[[1], undefined], [[2], undefined]],
        "the marker and the result are two separate accepted POSTs");
      assert.strictEqual(eventOf(api.accepted[0]!), "message_dropped");
      assert.deepStrictEqual(api.accepted[1]!.payload, result().payload, "the result was delivered intact, not tombstoned");
      assert.strictEqual(batcher.tombstonedSeqs().seqs.size, 0, "no required message was tombstoned");
      assert.strictEqual(batcher.isTripped(), false);
      assert.deepStrictEqual(trips, []);
      await batcher.close();
    });
  }

  it("R1: a marker the api rejects after the replacement trips (documented residual)", async () => {
    const api = new FakeApi();
    api.rule = (msgs) => {
      if (cpBody(msgs)) return 413;
      if (msgs.some((m) => eventOf(m) === "message_dropped")) return 400;
      return undefined;
    };
    const { batcher, trips } = make(api, { batchMs: 5 });
    batcher.emit(checkpoint());
    batcher.emit(result());
    await until(() => batcher.isTripped(), "trip on the rejected marker");
    assert.strictEqual(trips.length, 1);
    assert.match(trips[0]!.reason, /replacement marker for seq 1/);
    assert.ok(!api.accepted.some((m) => m.seq === 2), "the result was not delivered");
  });

  it("a transient failure of the marker is ordinary required traffic: it starts the required clock", async () => {
    const api = new FakeApi();
    api.rule = (msgs) => {
      if (cpBody(msgs)) return 413;
      if (msgs.some((m) => eventOf(m) === "message_dropped")) return 503;
      return undefined;
    };
    const { batcher, trips } = make(api, { batchMs: 5, transientTripMs: 150 });
    batcher.emit(checkpoint());
    batcher.emit(result());
    await until(() => api.posts.some((p) => p.status === 503), "the marker failed transiently");
    assert.strictEqual(batcher.isTripped(), false, "one transient failure never trips");
    await until(() => batcher.isTripped(), "the required clock runs out");
    assert.match(trips[0]!.reason, /unreachable or failing/);
  });
});

describe("optional frame: companion rule and size bound", () => {
  it("a required frame over 512 KiB co-rides with the optional head", async () => {
    const api = new FakeApi();
    const { batcher } = make(api, { batchMs: 5 });
    batcher.emit(checkpoint());
    batcher.emit(text("x".repeat(600 * 1024)));
    await until(() => batcher.deliveredThroughSeq() === 2, "both delivered");
    assert.strictEqual(api.posts.length, 1, "one POST carried both");
    assert.deepStrictEqual(api.posts[0]!.seqs, [1, 2]);
    await batcher.close();
  });

  it("without an optional head a large frame still goes alone (soft cap unchanged)", async () => {
    const api = new FakeApi();
    const { batcher } = make(api, { batchMs: 5 });
    batcher.emit(text("y"));
    batcher.emit(text("x".repeat(600 * 1024)));
    await until(() => batcher.deliveredThroughSeq() === 2, "both delivered");
    assert.deepStrictEqual(api.posts.map((p) => p.seqs), [[1], [2]]);
    await batcher.close();
  });

  it("an optional frame over OPTIONAL_MAX_BYTES is dropped and consumes no seq", async () => {
    const api = new FakeApi();
    const { batcher } = make(api, { batchMs: 5 });
    batcher.emit(checkpoint({ pad: "p".repeat(OPTIONAL_MAX_BYTES + 1) }));
    assert.strictEqual(batcher.currentSeq(), 0);
    assert.strictEqual(batcher.bufferedCount(), 0);
    batcher.emit(text("next"));
    assert.strictEqual(batcher.currentSeq(), 1, "the next frame takes seq 1: gapless");
    batcher.emit(checkpoint());
    assert.strictEqual(batcher.currentSeq(), 2, "a small optional frame is kept");
    await batcher.close();
    assert.deepStrictEqual(api.accepted.map((m) => m.seq), [1, 2]);
    assert.ok(!api.accepted.some((m) => (m.payload as { pad?: string }).pad !== undefined));
  });
});

describe("optional frame: optional-only failures never trip, spill or tombstone", () => {
  it("an outage past the trip threshold, then recovery: no trip, no spill, delivered", async () => {
    const outbox = await mkOutbox();
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher, trips } = make(api, { batchMs: 5, transientTripMs: 40, outbox });
    batcher.emit(checkpoint());
    await sleep(200); // several multiples of transientTripMs
    assert.ok(api.posts.length >= 3, "it kept retrying");
    assert.strictEqual(batcher.isTripped(), false);
    assert.strictEqual(batcher.isSpilled(), false);
    api.rule = () => undefined;
    await until(() => batcher.deliveredThroughSeq() === 1, "delivered after recovery");
    assert.strictEqual(batcher.isTripped(), false);
    assert.strictEqual(batcher.isSpilled(), false);
    assert.deepStrictEqual(trips, []);
    assert.strictEqual(outbox.depthFor(RUN)?.pendingMessages ?? 0, 0, "nothing was journaled");
    await batcher.close();
  });

  for (const status of [400, 401, 404, 409, 413]) {
    it(`a ${status} on an optional-only POST is held with exponential backoff: no trip, no tombstone`, async () => {
      const api = new FakeApi();
      api.rule = () => (status === 409 ? undefined : status);
      if (status === 409) {
        api.rule = () => {
          throw reject(409, '{"error":"stale_claim"}');
        };
      }
      // Deterministic: jitter is zeroed (Math.random 0.5) and the delays the batcher hands to
      // setTimeout are recorded, so the backoff is asserted exactly rather than through wall-clock gaps.
      const delays: number[] = [];
      const realSetTimeout = globalThis.setTimeout;
      const spy = mock.method(globalThis, "setTimeout", ((fn: () => void, ms?: number, ...rest: unknown[]) => {
        if (ms !== undefined && ms >= 20) delays.push(ms);
        return (realSetTimeout as unknown as (...a: unknown[]) => NodeJS.Timeout)(fn, ms, ...rest);
      }) as unknown as typeof setTimeout);
      const rnd = mock.method(Math, "random", () => 0.5);
      let batcher: MessageBatcher;
      let trips: PermanentFailureInfo[];
      try {
        ({ batcher, trips } = make(api, { batchMs: 20, transientTripMs: 30 }));
        batcher.emit(checkpoint());
        await until(() => api.posts.length >= 4, "four attempts");
      } finally {
        spy.mock.restore();
        rnd.mock.restore();
      }
      assert.deepStrictEqual(delays.slice(0, 4), [20, 40, 80, 160], "the optional backoff doubles per failure");
      assert.strictEqual(batcher.isTripped(), false);
      assert.strictEqual(batcher.tombstonedSeqs().seqs.size, 0);
      assert.strictEqual(batcher.optionalTombstonedSeqs().seqs.size, 0, "no replacement for an optional-only batch");
      assert.strictEqual(batcher.bufferedCount(), 1, "still held at the head");
      assert.deepStrictEqual(trips, []);
      api.rule = () => undefined;
      await until(() => batcher.deliveredThroughSeq() === 1, "delivered once the api accepts");
      await batcher.close();
    });
  }

  it("the required clock starts at the first failed POST that carried a required frame", async () => {
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher, trips } = make(api, { batchMs: 5, transientTripMs: 200 });
    batcher.emit(checkpoint());
    await sleep(320); // optional-only outage longer than transientTripMs
    assert.strictEqual(batcher.isTripped(), false);
    const attempts = api.posts.length;
    batcher.emit(result());
    // The required emit replaces the armed optional backoff timer: the result is posted promptly.
    await until(() => api.posts.length > attempts, "the mixed POST is attempted promptly", 150);
    assert.deepStrictEqual(api.posts[api.posts.length - 1]!.seqs, [1, 2]);
    assert.strictEqual(batcher.isTripped(), false, "optional failures did not pre-start the required clock");
    await until(() => batcher.isTripped(), "trips once the required clock runs out");
    assert.match(trips[0]!.reason, /unreachable or failing/);
  });

  it("required-carrying failure timing is unchanged: fatal trips at once, transient trips after the threshold", async () => {
    const fatal = new FakeApi();
    fatal.rule = () => 401;
    const a = make(fatal, { batchMs: 5 });
    a.batcher.emit(checkpoint());
    a.batcher.emit(result());
    await until(() => a.batcher.isTripped(), "mixed fatal trips");
    assert.strictEqual(fatal.posts.length, 1);

    const requiredOnly = new FakeApi();
    requiredOnly.rule = () => 503;
    const b = make(requiredOnly, { batchMs: 5, transientTripMs: 80 });
    b.batcher.emit(text("r"));
    const start = Date.now();
    await until(() => b.batcher.isTripped(), "required transient trips");
    assert.ok(Date.now() - start >= 80);
  });

  it("mixed-batch bisect: a fatal on the optional half causes no trip from that half", async () => {
    const api = new FakeApi();
    api.rule = (msgs) => {
      if (msgs.length > 1) return 400;
      return msgs[0]!.seq === 1 ? 401 : undefined;
    };
    const { batcher, trips } = make(api, { batchMs: 5, transientTripMs: 60_000 });
    batcher.emit(checkpoint());
    batcher.emit(result());
    await until(() => api.posts.filter((p) => p.seqs.length === 1 && p.status === 401).length >= 2, "optional half refused twice");
    assert.strictEqual(batcher.isTripped(), false, "the 401 on the [checkpoint] half did not trip");
    assert.deepStrictEqual(trips, []);
    assert.strictEqual(batcher.tombstonedSeqs().seqs.size, 0);
    api.rule = () => undefined;
    await until(() => batcher.deliveredThroughSeq() === 2, "everything delivered once the api accepts");
    assert.strictEqual(batcher.isTripped(), false);
    await batcher.close();
  });
});

describe("optional frame: the single immediate retry (structural: the retry is a mixed POST)", () => {
  it("one immediate mixed retry per held optional-only failure, however many required frames arrived", async () => {
    const api = new FakeApi();
    const { batcher } = make(api, { batchMs: 400, transientTripMs: 60_000 });
    api.holdNext(1);
    batcher.emit(checkpoint());
    // The batch timer is 400ms; kick the optional-only POST now.
    const flushed = batcher.flush();
    await until(() => api.held.length === 1, "optional-only POST held");
    batcher.emit(text("r1"));
    batcher.emit(text("r2"));
    api.rule = () => 503; // the retry itself fails too
    api.held[0]!.settle(503);
    await flushed;
    assert.strictEqual(api.posts.length, 2, "exactly one immediate retry");
    assert.deepStrictEqual(api.posts[1]!.seqs, [1, 2, 3]);
    await sleep(60);
    assert.strictEqual(api.posts.length, 2, "no further attempt until the backoff timer");

    // Recover, then a fresh optional-only failure followed by a required frame retries once more.
    api.rule = () => undefined;
    await batcher.flush();
    assert.strictEqual(batcher.deliveredThroughSeq(), 3);
    const n = api.posts.length;
    api.holdNext(1);
    batcher.emit(checkpoint());
    const flushed2 = batcher.flush();
    await until(() => api.held.length === 2, "second optional-only POST held");
    batcher.emit(text("r3"));
    api.held[1]!.settle(503);
    await flushed2;
    assert.deepStrictEqual(api.posts[n + 1]!.seqs, [4, 5], "the immediate retry carried both");
    assert.strictEqual(batcher.deliveredThroughSeq(), 5);
    await batcher.close();
  });
});

describe("optional frame: a permanent (400/422) verdict on the checkpoint is isolated, not retried forever", () => {
  for (const status of [400, 422]) {
    for (const withOutbox of [false, true]) {
      for (const viaClose of [false, true]) {
        it(`${status}, ${withOutbox ? "with" : "without"} outbox, via ${viaClose ? "close()" : "normal flush"}: marker at the checkpoint's seq, result accepted, no trip/spill`, async () => {
          const api = new FakeApi();
          api.rule = (msgs) => (msgs.some((m) => eventOf(m) === CP) ? status : undefined);
          const outbox = withOutbox ? await mkOutbox() : undefined;
          const { batcher, trips } = make(api, { batchMs: viaClose ? 10_000 : 5, ...(outbox ? { outbox } : {}) });
          batcher.emit(checkpoint());
          batcher.emit(result());
          if (viaClose) await batcher.close();
          else await until(() => batcher.deliveredThroughSeq() === 2, "result delivered");
          assert.deepStrictEqual(api.accepted.map((m) => m.seq), [1, 2], "marker then result, no gap");
          assert.strictEqual(eventOf(api.accepted[0]!), "message_dropped");
          assert.deepStrictEqual(api.accepted[1]!.payload, result().payload);
          assert.ok(!api.accepted.some((m) => eventOf(m) === CP));
          assert.deepStrictEqual([...batcher.optionalTombstonedSeqs().seqs], [1]);
          assert.strictEqual(batcher.tombstonedSeqs().seqs.size, 0, "never in the required tombstone set");
          assert.strictEqual(batcher.deliveredThroughSeq(), 2);
          assert.strictEqual(batcher.isTripped(), false);
          assert.strictEqual(batcher.isSpilled(), false);
          assert.deepStrictEqual(trips, []);
          if (outbox) assert.strictEqual(outbox.depthFor(RUN)?.pendingMessages ?? 0, 0, "nothing journaled");
          if (!viaClose) await batcher.close();
        });
      }
    }
  }
});

describe("optional frame: at most one optional item outstanding", () => {
  it("2000 optional emits under a constant 503 leave one buffered optional item and consume one seq", async () => {
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher } = make(api, { batchMs: 10_000 });
    for (let i = 0; i < 2000; i++) batcher.emit(checkpoint({ i }));
    assert.strictEqual(batcher.bufferedCount(), 1);
    assert.strictEqual(batcher.currentSeq(), 1);
    api.rule = () => undefined;
    await batcher.close();
    assert.deepStrictEqual(api.accepted.map((m) => m.seq), [1]);
  });

  it("an optional emit is dropped again only once the outstanding one is delivered", async () => {
    const api = new FakeApi();
    const { batcher } = make(api, { batchMs: 10_000 });
    batcher.emit(checkpoint());
    await batcher.flush();
    batcher.emit(checkpoint());
    assert.strictEqual(batcher.currentSeq(), 2, "a new optional is accepted after delivery");
    await batcher.close();
  });

  it("an optional emit while spilled is dropped without a seq and never appears in tombstonedSeqs()", async () => {
    const outbox = await mkOutbox();
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher } = make(api, { batchMs: 5, transientTripMs: 30, outbox });
    batcher.emit(text("j1"));
    await until(() => batcher.isSpilled(), "spilled");
    const seq = batcher.currentSeq();
    batcher.emit(checkpoint());
    assert.strictEqual(batcher.currentSeq(), seq, "no seq consumed");
    assert.strictEqual(batcher.tombstonedSeqs().seqs.has(seq + 1), false);
    assert.strictEqual(batcher.optionalTombstonedSeqs().seqs.size, 0);
    await batcher.close();
  });
});

describe("optional frame: bookkeeping", () => {
  it("deliveredThroughSeq advances over buffered frames a candidate reservation's prepare posted", async () => {
    const api = new FakeApi();
    const { batcher } = make(api, { batchMs: 10_000, generation: 1 });
    batcher.emit(text("a"));
    batcher.emit(text("b"));
    const r = batcher.reserveCandidateTransport();
    assert.deepStrictEqual(await r.prepare(), { prepared: true, tail: 2 });
    assert.deepStrictEqual(api.accepted.map((m) => m.seq), [1, 2]);
    assert.strictEqual(batcher.deliveredThroughSeq(), 2);
    r.cancel();
    await batcher.close();
  });

  it("deliveredThroughSeq starts at the claim's last_seq and advances per acknowledged post", async () => {
    const api = new FakeApi();
    const { batcher } = make(api, { batchMs: 5, lastSeq: 10 });
    assert.strictEqual(batcher.deliveredThroughSeq(), 10);
    assert.strictEqual(batcher.undeliveredRequiredFromSeq(), undefined);
    api.holdNext(1);
    batcher.emit(text("a"));
    await until(() => api.held.length === 1, "held");
    assert.strictEqual(batcher.deliveredThroughSeq(), 10, "not delivered until acknowledged");
    assert.strictEqual(batcher.undeliveredRequiredFromSeq(), 11, "the in-flight batch counts");
    api.held[0]!.settle();
    await until(() => batcher.deliveredThroughSeq() === 11, "advanced");
    await batcher.close();
  });

  it("undeliveredRequiredFromSeq skips optional items", async () => {
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher } = make(api, { batchMs: 5 });
    batcher.emit(checkpoint());
    assert.strictEqual(batcher.undeliveredFromSeq(), 1);
    assert.strictEqual(batcher.undeliveredRequiredFromSeq(), undefined);
    batcher.emit(text("r"));
    assert.strictEqual(batcher.undeliveredRequiredFromSeq(), 2);
    api.rule = () => undefined;
    await batcher.close();
  });

  it("a bisect-isolated optional frame and a required poison both advance delivery; their tombstones stay separate", async () => {
    const api = new FakeApi();
    // The api permanently rejects any body carrying the checkpoint or the poison text. The stream is
    // [a, checkpoint, poison, c]: bisect clears [a], isolates the checkpoint (the optional arm of
    // the replacement bookkeeping), then the poison.
    api.rule = (msgs) =>
      msgs.some((m) => eventOf(m) === CP || (m.payload as { text?: string }).text === "poison") ? 400 : undefined;
    const { batcher } = make(api, { batchMs: 10_000 });
    batcher.emit(text("a"));
    batcher.emit(checkpoint());
    batcher.emit(text("poison"));
    batcher.emit(text("c"));
    await batcher.close();
    assert.strictEqual(batcher.deliveredThroughSeq(), 4);
    assert.deepStrictEqual([...batcher.optionalTombstonedSeqs().seqs], [2]);
    assert.deepStrictEqual([...batcher.tombstonedSeqs().seqs], [3]);
  });

  it("pending-range tombstone chunks advance delivery after a re-arm", async () => {
    let blockWrites = true;
    const outbox = await mkOutbox(async (write, ctx) => {
      if (blockWrites && (ctx.kind === "segment" || ctx.kind === "range")) throw new Error("injected write failure");
      await write();
    });
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher } = make(api, { batchMs: 5, transientTripMs: 30, outbox, spillBufferBytes: 1 });
    batcher.emit(text("p1"));
    batcher.emit(text("p2"));
    await until(() => batcher.isSpilled(), "spilled");
    batcher.emit(text("b1"));
    batcher.emit(text("b2"));
    batcher.emit(text("b3"));
    assert.strictEqual(batcher.currentSeq(), 5);
    api.rule = () => undefined;
    batcher.rearm();
    await until(() => batcher.deliveredThroughSeq() === 5, "pre-spill frames and the tombstoned range delivered");
    blockWrites = false;
    assert.strictEqual(batcher.isTripped(), false);
    assert.ok(api.accepted.filter((m) => eventOf(m) === "message_dropped").length >= 3, "the range went out as chunks of markers");
    await batcher.close();
  });

  it("after a spill deliveredThroughSeq never covers the journaled seqs", async () => {
    const outbox = await mkOutbox();
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher } = make(api, { batchMs: 5, transientTripMs: 30, outbox });
    batcher.emit(text("j1"));
    batcher.emit(text("j2"));
    await until(() => batcher.isSpilled(), "spilled");
    await until(() => outbox.depthFor(RUN)?.pendingMessages === 2, "journaled");
    assert.strictEqual(batcher.deliveredThroughSeq(), 0);
    api.rule = () => undefined;
    batcher.rearm();
    batcher.emit(text("n3"));
    await until(() => api.accepted.some((m) => m.seq === 3), "post-spill frame delivered over the network");
    assert.strictEqual(batcher.deliveredThroughSeq(), 0, "journaled seqs 1-2 are not network-acknowledged");
    assert.deepStrictEqual(batcher.journalOnlySeqs().seqs.size, 2);
    await batcher.close();
  });

  it("hasEverSpilled is sticky: false before a spill, true after it, and still true after rearm and catch-up", async () => {
    const outbox = await mkOutbox();
    const api = new FakeApi();
    api.rule = () => 503;
    const { batcher } = make(api, { batchMs: 5, transientTripMs: 30, outbox });
    assert.strictEqual(batcher.hasEverSpilled(), false);
    batcher.emit(text("j1"));
    await until(() => batcher.isSpilled(), "spilled");
    assert.strictEqual(batcher.hasEverSpilled(), true);
    api.rule = () => undefined;
    batcher.rearm();
    batcher.emit(text("n2"));
    await until(() => api.accepted.some((m) => m.seq === 2), "caught up over the network");
    assert.strictEqual(batcher.isSpilled(), false, "rearm cleared the spill");
    assert.strictEqual(batcher.hasEverSpilled(), true, "but the flag is sticky");
    await batcher.close();
  });
});

describe("optional frame: optional-driven backoff bound", () => {
  it("at saturation with maximum jitter the optional retry delay never exceeds MAX_BACKOFF_MS", async () => {
    const api = new FakeApi();
    api.rule = () => 503;
    const delays: number[] = [];
    const realSetTimeout = globalThis.setTimeout;
    const spy = mock.method(globalThis, "setTimeout", ((fn: () => void, ms?: number, ...rest: unknown[]) => {
      if (ms !== undefined && ms >= 1000) delays.push(ms);
      // Collapse the real wait so saturation (2^n * batchMs past the cap) is reached quickly.
      return (realSetTimeout as unknown as (...a: unknown[]) => NodeJS.Timeout)(fn, ms !== undefined && ms >= 1000 ? 1 : ms, ...rest);
    }) as unknown as typeof setTimeout);
    const rnd = mock.method(Math, "random", () => 1); // +20% jitter
    let batcher: MessageBatcher;
    try {
      ({ batcher } = make(api, { batchMs: 1000 }));
      batcher.emit(checkpoint());
      await until(() => delays.length >= 8, "saturated retries");
    } finally {
      spy.mock.restore();
      rnd.mock.restore();
    }
    assert.ok(delays.some((d) => d === 30_000), "the cap itself was reached");
    assert.ok(delays.every((d) => d <= 30_000), `every optional delay is within the cap: ${delays.join(",")}`);
    api.rule = () => undefined;
    await batcher.close();
  });
});

describe("optional frame: R2, a superseded flight re-posting its held checkpoint", () => {
  it("every 409 stale_claim: nothing is accepted, re-posts back off, close trips on [cp, summary] within 3 posts, none after", async () => {
    const api = new FakeApi();
    api.rule = () => {
      throw reject(409, '{"code":"stale_claim"}');
    };
    const { batcher, trips } = make(api, { batchMs: 10, transientTripMs: 60_000 });
    batcher.emit(checkpoint());
    await until(() => api.posts.length >= 3, "re-posts at backoff");
    assert.strictEqual(batcher.isTripped(), false);
    assert.strictEqual(api.accepted.length, 0);

    const before = api.posts.length;
    batcher.emit({ kind: "status", agent: "cross-checker", payload: { event: "summary" } });
    await batcher.close();
    const closePosts = api.posts.slice(before);
    assert.ok(closePosts.length >= 1 && closePosts.length <= 3, `close-time posts: ${closePosts.length}`);
    assert.deepStrictEqual(closePosts[closePosts.length - 1]!.seqs, [1, 2]);
    assert.strictEqual(batcher.isTripped(), true, "the required-carrying [cp, summary] post trips");
    assert.strictEqual(trips.length, 1);
    assert.strictEqual(api.accepted.length, 0, "the fence refused every write");

    const after = api.posts.length;
    await sleep(120);
    assert.strictEqual(api.posts.length, after, "no post after close() resolved");
  });
});
