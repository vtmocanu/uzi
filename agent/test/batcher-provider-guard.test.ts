// PRD #4322 D33, the batcher as the final sink of a provider-bound check's run messages
// (MessageBatcherOptions.providerKeyForms and onProviderRefusal).
//
// A guarded batcher bounds a message, builds its final envelope once, and refuses it before a seq, a log record,
// a hold, the buffer, the outbox or the transport sees it. An unguarded batcher is byte-for-byte what it was.
// Every key and token below is assembled from fragments at run time.
import { afterEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { MAX_MESSAGE_BYTES, MessageBatcher, OPTIONAL_MAX_BYTES } from "../src/batcher.js";
import { boundedWalk, FRAME_WALK_LIMITS, PAYLOAD_WALK_LIMITS } from "../src/bounded-json.js";
import { RequestError, type WorkerClient } from "../src/client.js";
import { CheckActivityRecorder } from "../src/cross-check-activity.js";
import { crossCheckDiagnostic, crossCheckExecutionError } from "../src/cross-check-diagnostic.js";
import type { EmittedMessage } from "../src/executor.js";
import { Outbox } from "../src/outbox.js";
import type { OutgoingMessage } from "../src/protocol.js";
import { providerKeyShapeRefusal } from "../src/provider-verdict-guard.js";
import { REDACTION_WITHHELD, makeRedactor, makeTextRedactor, providerKeyForms } from "../src/redact.js";
import { mapSdkMessage } from "../src/sdk-messages.js";
import { sleep } from "../src/util.js";
import { nullLogger, recordingLogger } from "./helpers.js";

const MASK = "***REDACTED***";
const RUN = "run-provider-guard";
// A key with a "/" so its JSON-slash form differs from the raw one.
const KEY = ["gw", "fixture", "key-9f3a1c7e", "x/y"].join("-");
const FORMS = providerKeyForms(KEY);
const PAT = ["forge", "pat", "fixture", "0001"].join("-");
// A valid provider key is any printable ASCII string of 16 to 4096 characters. This one is the mask followed by a
// suffix, so it is what production redaction makes of `<PAT><suffix>`: the PAT is masked and nothing rescans the mask.
const SUFFIX = ["-reconstructed", "0123456789"].join("-");
const RECON_KEY = MASK + SUFFIX;
const RECON_FORMS = providerKeyForms(RECON_KEY);

interface Rig {
  readonly batcher: MessageBatcher;
  readonly sent: OutgoingMessage[];
  readonly lines: unknown[];
  readonly refusals: { count: number };
}

/** A batcher over a recording client and logger. `redacted` passes the secrets to BOTH production redactors, as the runner does. */
function rig(opts: { guard?: boolean; forms?: readonly string[]; redacted?: string[]; lastSeq?: number; credentialEpochs?: boolean } = {}): Rig {
  const sent: OutgoingMessage[] = [];
  const client = { async postMessages(_runId: string, messages: OutgoingMessage[]): Promise<void> { sent.push(...messages); } } as unknown as WorkerClient;
  const { logger, lines } = recordingLogger();
  const refusals = { count: 0 };
  const secrets = opts.redacted ?? [];
  const batcher = new MessageBatcher(client, RUN, opts.lastSeq ?? 0, 1, logger,
    secrets.length > 0 ? makeRedactor(secrets) : undefined, secrets.length > 0 ? makeTextRedactor(secrets) : undefined, {
      ...(opts.credentialEpochs ? { credentialEpochsNegotiated: () => true } : {}),
      ...(opts.guard === false ? {} : { providerKeyForms: opts.forms ?? FORMS, onProviderRefusal: () => { refusals.count++; } }),
    });
  return { batcher, sent, lines, refusals };
}

const text = (t: string, extra: Partial<EmittedMessage> = {}): EmittedMessage => ({ kind: "text", agent: "lead", payload: { text: t }, ...extra });
/** Each element of `actual` serializes to the bytes of the one in `expected`; the first mismatch is reported by index only, never as a diff of the whole. */
function sameJson(actual: readonly unknown[], expected: readonly unknown[], what: string): void {
  assert.equal(actual.length, expected.length, `the number of ${what}s`);
  for (let i = 0; i < expected.length; i++) assert.ok(JSON.stringify(actual[i]) === JSON.stringify(expected[i]), `${what} ${i} is byte-identical`);
}
const records = (lines: unknown[], msg: string): Array<Record<string, unknown>> =>
  (lines as Array<Record<string, unknown>>).filter((l) => l["msg"] === msg);
/** Whether any log record carries `needle`, spelled raw or as the serialization of a record spells it. */
const logCarries = (lines: unknown[], needle: string): boolean => {
  const all = JSON.stringify(lines);
  return all.includes(needle) || all.includes(JSON.stringify(needle).slice(1, -1));
};

describe("the guarded batcher passes what carries no key, as an unguarded batcher would", () => {
  const corpus: EmittedMessage[] = [
    text("hello"),
    // NUL stripping (value and member name), a lone surrogate, nested arrays with holes.
    { kind: "text", agent: "lead", payload: { text: "nul\u0000inside \ud800 lone", "k\u0000ey": ["a\u0000", { n: 1 }, undefined] } },
    { kind: "tool_result", agent: "sub", agentInstance: "toolu_1\u0000", agentLabel: "label", payload: { content: "x", nested: { deep: [1, 2, { z: null }] } } },
    // The draft-plan clamp.
    { kind: "status", agent: "worker", payload: { event: "draft_plan_capture", plan_md: "p".repeat(40_000) } },
    // The credential epoch stamp.
    { kind: "status", agent: "cross-checker", credentialEpochOrdinal: 2, payload: { event: "result", n: 1, omitted: undefined } },
  ];

  it("sends the same frames, in the same seqs, with the same log records, as an unguarded batcher", async () => {
    const plain = rig({ guard: false, lastSeq: 7, credentialEpochs: true });
    const guarded = rig({ lastSeq: 7, credentialEpochs: true });
    for (const msg of corpus) { plain.batcher.emit(msg); guarded.batcher.emit(msg); }
    await plain.batcher.close();
    await guarded.batcher.close();
    assert.equal(plain.sent.length, corpus.length);
    sameJson(guarded.sent, plain.sent, "frame");
    assert.deepEqual(guarded.sent.map((m) => m.seq), [8, 9, 10, 11, 12], "numbered from the claim's last_seq, no gap");
    sameJson(guarded.lines, plain.lines, "log record");
    assert.equal(guarded.refusals.count, 0);
  });

  it("builds the final envelope once: the redactors run as often as they do for an unguarded batcher", async () => {
    const calls = async (guard: boolean): Promise<{ payload: number; text: number }> => {
      const tally = { payload: 0, text: 0 };
      const client = { async postMessages(): Promise<void> {} } as unknown as WorkerClient;
      const batcher = new MessageBatcher(client, RUN, 0, 1, nullLogger(),
        (p) => { tally.payload++; return p; }, (s) => { tally.text++; return s; },
        guard ? { providerKeyForms: FORMS } : {});
      batcher.emit({ kind: "text", agent: "lead", agentInstance: "toolu_1", agentLabel: "lane", payload: { text: "hi" } });
      await batcher.close();
      return tally;
    };
    const plain = await calls(false);
    assert.deepEqual(plain, { payload: 1, text: 4 }, "control: the payload once, and kind, agent, agent_instance and agent_label");
    assert.deepEqual(await calls(true), plain);
  });

  it("an unguarded batcher is unchanged: NUL strip, clamp and epoch on the wire, strip warning before the debug record", async () => {
    const r = rig({ guard: false, lastSeq: 7, credentialEpochs: true });
    for (const msg of corpus) r.batcher.emit(msg);
    await r.batcher.close();
    assert.equal(JSON.stringify(r.sent[1]),
      '{"seq":9,"kind":"text","payload":{"text":"nulinside � lone","key":["a",{"n":1},null]},"agent":"lead"}');
    assert.equal(JSON.stringify(r.sent[2]),
      '{"seq":10,"kind":"tool_result","payload":{"content":"x","nested":{"deep":[1,2,{"z":null}]}},"agent":"sub","agent_instance":"toolu_1","agent_label":"label"}');
    const plan = r.sent[3]!.payload as { plan_md: string; truncated: boolean };
    assert.equal(Buffer.byteLength(plan.plan_md), 32_768, "the draft plan is clamped to 32 KiB");
    assert.equal(plan.truncated, true);
    assert.equal(JSON.stringify(r.sent[4]), '{"seq":12,"kind":"status","payload":{"event":"result","n":1},"credential_epoch_ordinal":2,"agent":"cross-checker"}');
    const order = (r.lines as Array<Record<string, unknown>>).filter((l) => l["seq"] === 9).map((l) => [l["level"], l["msg"]]);
    assert.deepEqual(order, [["warn", "stripped codepoints Postgres cannot store from a run message"], ["debug", "run event"]]);
    assert.equal(records(r.lines, "provider-bound run message refused; not delivered").length, 0, "nothing was refused");
  });

  it("an unguarded batcher still delivers a key: nothing in it checks", async () => {
    const r = rig({ guard: false });
    r.batcher.emit(text(`secret ${KEY}`));
    await r.batcher.close();
    assert.equal((r.sent[0]!.payload as { text: string }).text, `secret ${KEY}`);
  });
});

describe("the guarded batcher refuses a message that carries a key form", () => {
  /** The same message, delivered by an unguarded batcher (the control: it is a message the batcher would send). */
  async function controlDelivers(msg: EmittedMessage): Promise<void> {
    const r = rig({ guard: false });
    r.batcher.emit(msg);
    await r.batcher.close();
    assert.equal(r.sent.length, 1, "control: an unguarded batcher delivers the message");
  }

  it("a payload value, in every form of the key", async () => {
    for (const form of FORMS) {
      const msg = text(`before ${form} after`);
      await controlDelivers(msg);
      const r = rig();
      r.batcher.emit(msg);
      await r.batcher.close();
      assert.equal(r.sent.length, 0, `refused: ${form}`);
      assert.equal(r.refusals.count, 1);
    }
  });

  it("a key split by an invisible format character", async () => {
    const msg = text(`${KEY.slice(0, 6)}​${KEY.slice(6)}`);
    await controlDelivers(msg);
    const r = rig();
    r.batcher.emit(msg);
    await r.batcher.close();
    assert.equal(r.sent.length, 0, "nothing was delivered");
    assert.equal(r.refusals.count, 1);
  });

  it("a key split by a NUL: sanitation rejoins it, and the check sees the rejoined text", async () => {
    const msg = text(`${KEY.slice(0, 6)}\u0000${KEY.slice(6)}`);
    const control = rig({ guard: false });
    control.batcher.emit(msg);
    await control.batcher.close();
    assert.equal((control.sent[0]!.payload as { text: string }).text, KEY, "control: the NUL strip alone makes the text the key");
    const r = rig();
    r.batcher.emit(msg);
    await r.batcher.close();
    assert.equal(r.sent.length, 0, "nothing was delivered");
    assert.equal(r.refusals.count, 1);
  });

  it("an agent_label alone", async () => {
    const msg: EmittedMessage = { kind: "text", agent: "lead", agentLabel: `task for ${KEY}`, payload: { text: "clean" } };
    await controlDelivers(msg);
    const r = rig();
    r.batcher.emit(msg);
    await r.batcher.close();
    assert.equal(r.sent.length, 0, "nothing was delivered");
    assert.equal(r.refusals.count, 1);
    assert.equal(logCarries(r.lines, KEY), false, "the refusal warning carries nothing of the message");
  });

  it("the agent and the agent_instance alone", async () => {
    for (const msg of [
      { kind: "text", agent: KEY, payload: { text: "clean" } },
      { kind: "text", agent: "lead", agentInstance: KEY, payload: { text: "clean" } },
    ] as EmittedMessage[]) {
      await controlDelivers(msg);
      const r = rig();
      r.batcher.emit(msg);
      await r.batcher.close();
      assert.equal(r.sent.length, 0, "nothing was delivered");
      assert.equal(r.refusals.count, 1);
      assert.equal(logCarries(r.lines, KEY), false, "the refusal warning carries nothing of the message");
    }
  });

  it("a member name alone, at the top and nested", async () => {
    for (const payload of [{ [KEY]: 1 }, { a: { b: [{ [KEY]: "clean" }] } }]) {
      const msg: EmittedMessage = { kind: "status", agent: "worker", payload };
      await controlDelivers(msg);
      const r = rig();
      r.batcher.emit(msg);
      await r.batcher.close();
      assert.equal(r.sent.length, 0, "nothing was delivered");
      assert.equal(r.refusals.count, 1);
    }
  });

  it("a refusal consumes no seq: the stream stays contiguous around it, and the log holds nothing of the message", async () => {
    const r = rig({ lastSeq: 4 });
    r.batcher.emit(text("one"));
    r.batcher.emit(text(`leak ${KEY}`));
    r.batcher.emit({ kind: "text", agent: "lead", payload: { rows: Object.assign([], { length: 20_000 }) } });
    r.batcher.emit(text("two"));
    assert.equal(r.batcher.currentSeq(), 6, "two frames were numbered");
    await r.batcher.close();
    assert.deepEqual(r.sent.map((m) => m.seq), [5, 6]);
    assert.deepEqual(r.sent.map((m) => (m.payload as { text: string }).text), ["one", "two"]);
    assert.equal(r.refusals.count, 2, "once for the key, once for the over-bound payload");
    assert.deepEqual(records(r.lines, "provider-bound run message refused; not delivered").map((l) => l["reason"]), ["key_form", "over_bound"]);
    assert.equal(JSON.stringify(r.lines).includes(KEY), false, "no record carries the key");
    assert.deepEqual(records(r.lines, "run event").map((l) => l["seq"]), [5, 6], "the debug record is written only for what was numbered");
  });

  it("a refused message logs no strip warning, though sanitation stripped a NUL from it", async () => {
    const strip = "stripped codepoints Postgres cannot store from a run message";
    const control = rig();
    control.batcher.emit({ kind: "text", agent: "lead", payload: { text: "a\u0000b" } });
    await control.batcher.close();
    assert.equal(records(control.lines, strip).length, 1, "control: a delivered message that held a NUL logs the warning");
    const r = rig();
    r.batcher.emit({ kind: "text", agent: "lead", payload: { text: `a\u0000${KEY}` } });
    await r.batcher.close();
    assert.equal(r.refusals.count, 1);
    assert.equal(records(r.lines, strip).length, 0);
  });

  it("an over-bound payload is refused for each limit: nodes, depth and string units", async () => {
    let deep: unknown = 1;
    for (let i = 0; i < PAYLOAD_WALK_LIMITS.maxDepth + 1; i++) deep = [deep];
    const wide: Record<string, number> = {};
    for (let i = 0; i < PAYLOAD_WALK_LIMITS.maxNodes; i++) wide["k" + i] = i;
    for (const payload of [
      { rows: Object.assign([], { length: PAYLOAD_WALK_LIMITS.maxNodes + 1 }) },
      { deep },
      wide,
      { text: "x".repeat(PAYLOAD_WALK_LIMITS.maxStringUnits + 1) },
    ]) {
      const r = rig();
      r.batcher.emit({ kind: "text", agent: "lead", agentLabel: "label", payload });
      await r.batcher.close();
      assert.equal(r.sent.length, 0, "nothing was delivered");
      assert.equal(r.refusals.count, 1);
      assert.equal(r.batcher.currentSeq(), 0);
    }
  });

  it("the sibling strings share the payload's budget", async () => {
    const r = rig();
    r.batcher.emit({ kind: "text", agent: "lead", agentLabel: "l".repeat(PAYLOAD_WALK_LIMITS.maxStringUnits - 20), payload: { text: "x".repeat(100) } });
    await r.batcher.close();
    assert.equal(r.sent.length, 0, "nothing was delivered");
    assert.equal(r.refusals.count, 1);
  });

  it("a payload with no refusal callback is still refused", async () => {
    const sent: OutgoingMessage[] = [];
    const client = { async postMessages(_r: string, m: OutgoingMessage[]): Promise<void> { sent.push(...m); } } as unknown as WorkerClient;
    const b = new MessageBatcher(client, RUN, 0, 1, nullLogger(), undefined, undefined, { providerKeyForms: FORMS });
    b.emit(text(KEY));
    await b.close();
    assert.equal(sent.length, 0, "nothing was delivered");
  });
});

describe("the serialization is checked too, not only the decoded strings", () => {
  // UNIT COVERAGE of the batcher's own check, which this file drives directly. JSON.stringify(S) can spell a key K that no decoded
  // string of the message holds: K holds a backslash escape that S's serialization writes (an escaped quote, a newline, a control
  // character, a backslash), or K spans a member name and its value. The envelope is checked as it is built here, one string token at
  // a time, under a placeholder seq. A key like those of the first loops below (a quote, a backslash, a member-name-and-value span)
  // is refused by the runner before any model or gateway request (providerKeyShapeRefusal), which each loop asserts about its own key.
  // The runner has already built the provider-bound batcher by then and sends the fixed diagnostic through it, so what never reaches the
  // batcher for such a key is a model-authored frame. The keys the rule accepts and that only an escape tail can spell are in the
  // describe after these.
  const BS = "\\";
  const MASKED_TAIL = `"-suffix-0123`;

  /** The serialization an UNGUARDED batcher sends for `msg`: the control that it is a message the batcher delivers. */
  async function wireOf(msg: EmittedMessage, redacted: string[] = []): Promise<string> {
    const plain = rig({ guard: false, redacted });
    plain.batcher.emit(msg);
    await plain.batcher.close();
    assert.equal(plain.sent.length, 1, "control: an unguarded batcher delivers the message");
    return JSON.stringify(plain.sent[0]);
  }

  /** A guarded batcher refuses `msg`: no seq, the runner told once, the next clean frame is seq 1, and no log record carries any of `leaks`. */
  async function assertRefused(msg: EmittedMessage, key: string, redacted: string[], leaks: string[]): Promise<void> {
    const r = rig({ forms: providerKeyForms(key), redacted });
    r.batcher.emit(msg);
    assert.equal(r.batcher.currentSeq(), 0, "no seq consumed");
    r.batcher.emit(text("after"));
    assert.equal(r.batcher.currentSeq(), 1, "the stream stays contiguous");
    await r.batcher.close();
    assert.equal(r.sent.length, 1, "only the clean frame was delivered");
    assert.equal(r.sent[0]!.seq, 1);
    assert.equal(r.refusals.count, 1, "the runner is told once");
    assert.deepEqual(records(r.lines, "provider-bound run message refused; not delivered").map((l) => l["reason"]), ["key_form"]);
    for (const leak of leaks) assert.equal(logCarries(r.lines, leak), false, "no log record carries any of the message");
  }

  const placements: Array<[string, (t: string) => EmittedMessage]> = [
    ["a payload value", (t) => text(t)],
    ["a payload member name", (t) => ({ kind: "status", agent: "worker", payload: { [t]: 1 } })],
    ["the agent_label", (t) => ({ kind: "text", agent: "lead", agentLabel: t, payload: { text: "clean" } })],
    ["the agent_instance", (t) => ({ kind: "text", agent: "lead", agentInstance: t, payload: { text: "clean" } })],
    ["the agent", (t) => ({ kind: "text", agent: t, payload: { text: "clean" } })],
  ];

  // `key` is the provider key; `stored` is the string whose serialization spells it.
  const shapes: Array<{ name: string; key: string; stored: string }> = [
    { name: "an escaped quote", key: `abcdefghij${BS}"klmnopqrst`, stored: 'abcdefghij"klmnopqrst' },
    { name: "a backslash-n escape", key: `abcdefghij${BS}nklmnopqrst`, stored: "abcdefghij\nklmnopqrst" },
    { name: "a backslash-u001b escape", key: `abcdefghij${BS}u001bklmnopqrst`, stored: "abcdefghij\u001bklmnopqrst" },
    { name: "a double backslash", key: `abcdefghij${BS}${BS}klmnopqrst`, stored: `abcdefghij${BS}klmnopqrst` },
  ];
  for (const shape of shapes) {
    for (const [where, build] of placements) {
      it(`${shape.name} in ${where}: unguarded the frame's serialization spells the key; guarded it is refused with no seq (unit coverage; the runner refuses the key first)`, async () => {
        assert.notEqual(providerKeyShapeRefusal(shape.key), undefined, "the key-shape rule refuses this key before any frame exists");
        assert.equal(shape.stored.includes(shape.key), false, "control: the decoded string is not the key");
        const msg = build(shape.stored);
        assert.ok((await wireOf(msg)).includes(shape.key), "control: the serialization of the delivered frame spells the key");
        await assertRefused(msg, shape.key, [], [shape.key, shape.stored]);
      });
    }
  }

  // Keys the key-shape rule ACCEPTS, spelled by one string token only through the escape the serializer wrote: no decoded string holds
  // the key, and the key holds no backslash. `key` is "<tail><rest>" and `stored` is "xy<character><rest>" (the prefix holds no tail letter,
  // which the decoded check's invisible-character matching would otherwise join to the rest).
  describe("a key the rule accepts that begins in an escape tail of JSON.stringify", () => {
    const REST = "klmnopqrstuvwxyz";
    const tails: Array<[string, string, string]> = [
      ["a line feed", "n", String.fromCharCode(10)], ["a tab", "t", String.fromCharCode(9)], ["a carriage return", "r", String.fromCharCode(13)],
      ["a backspace", "b", String.fromCharCode(8)], ["a form feed", "f", String.fromCharCode(12)], ["an escape character", "u001b", String.fromCharCode(27)],
    ];
    for (const [what, tail, character] of tails) {
      for (const [where, build] of placements.slice(0, 3)) {
        it(`${what} in ${where}: no decoded string holds the key, the serialization does, and it is refused with no seq`, async () => {
          const key = tail + REST;
          const stored = "xy" + character + REST;
          assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
          assert.equal(makeTextRedactor(providerKeyForms(key))(stored), stored, "control: no decoded string holds the key");
          const msg = build(stored);
          assert.ok((await wireOf(msg)).includes(key), "control: the serialization of the delivered frame spells the key");
          await assertRefused(msg, key, [], [key, stored]);
        });
      }
    }
  });

  it("a key that spans a member name and its value: neither decoded string holds it (unit coverage; the key-shape rule refuses the key first)", async () => {
    const key = 'abcdefghij":"klmnopqrst';
    assert.notEqual(providerKeyShapeRefusal(key), undefined, "the key-shape rule refuses this key before any frame exists");
    assert.equal(["abcdefghij", "klmnopqrst"].some((s) => s.includes(key)), false, "control: neither token holds the key");
    const msg: EmittedMessage = { kind: "status", agent: "worker", payload: { abcdefghij: "klmnopqrst" } };
    assert.ok((await wireOf(msg)).includes(key), "control: the serialization of the delivered frame spells the key");
    await assertRefused(msg, key, [], [key, "abcdefghij", "klmnopqrst"]);
  });

  describe("a key the production redaction assembles with a JSON escape in it: <PAT>\", masked, is the mask and a backslash-quote", () => {
    // `<PAT>"-suffix-0123` is masked to `***REDACTED***"-suffix-0123`, whose serialization is the key `***REDACTED***\"-suffix-0123`.
    // Unit coverage: the key holds a backslash and a quote, so the runner refuses it before any frame exists.
    const reconKey = MASK + BS + MASKED_TAIL;
    const secrets = [PAT, ...providerKeyForms(reconKey)];
    for (const [where, build] of placements.slice(0, 4)) {
      it(`${where}: unguarded the serialization spells the key; guarded it is refused with no seq (unit coverage; the runner refuses the key first)`, async () => {
        assert.equal(providerKeyShapeRefusal(reconKey), "structural_character", "the key-shape rule refuses this key before any frame exists");
        const msg = build(PAT + MASKED_TAIL);
        assert.equal((MASK + MASKED_TAIL).includes(reconKey), false, "control: the decoded, masked string is not the key");
        assert.ok((await wireOf(msg, secrets)).includes(reconKey), "control: production redaction and serialization spell the key");
        await assertRefused(msg, reconKey, secrets, [PAT + MASKED_TAIL, reconKey, MASK + MASKED_TAIL]);
      });
    }
  });

  describe("the api re-encodes what it stores with Go's encoding/json", () => {
    // Go writes `<`, `>`, `&`, U+2028 and U+2029 as a backslash, a u and four lower-case hex digits; JSON.stringify writes the characters.
    // providerKeyForms registers those escapes only for a key that holds the CHARACTER, so a key that holds the escape TEXT
    // (a backslash, a u and four hex digits) is spelled in the api's output by a string that holds the character.
    const escapes: Array<[string, string, string]> = [
      ["<", "u003c", "a less-than sign"], [">", "u003e", "a greater-than sign"], ["&", "u0026", "an ampersand"],
      [String.fromCharCode(0x2028), "u2028", "a line separator"], [String.fromCharCode(0x2029), "u2029", "a paragraph separator"],
    ];
    for (const [char, escape, what] of escapes) {
      for (const [where, build] of placements.slice(0, 3)) {
        // Unit coverage: this key holds the escape's backslash, so the runner refuses it before any frame exists.
        it(`${what} in ${where}: the serialization the worker sends does not spell the key, a Go encoder's does, and it is refused (unit coverage; the runner refuses the key first)`, async () => {
          const key = `abcdefgh${BS}${escape}ijklmnop`;
          const stored = `abcdefgh${char}ijklmnop`;
          assert.equal(providerKeyShapeRefusal(key), "structural_character", "the key-shape rule refuses this key before any frame exists");
          const msg = build(stored);
          const wire = await wireOf(msg);
          assert.equal(providerKeyForms(key).some((form) => wire.includes(form)), false, "control: no registered form of the key is in what the worker sends");
          await assertRefused(msg, key, [], [key, stored]);
        });

        // The same escape, as a key the rule ACCEPTS: it holds no backslash and begins in the escape's tail (`u003c...`), so only the
        // Go-HTML half of the check can see it.
        it(`${what} in ${where}: a key that begins in the escape's tail (no backslash) is accepted by the rule and refused by the Go-HTML half`, async () => {
          const key = `${escape}ijklmnopqrstuvwx`;
          const stored = `abcdefgh${char}ijklmnopqrstuvwx`;
          assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
          assert.equal(makeTextRedactor(providerKeyForms(key))(stored), stored, "control: no decoded string holds the key");
          const msg = build(stored);
          const wire = await wireOf(msg);
          assert.equal(providerKeyForms(key).some((form) => wire.includes(form)), false, "control: no registered form of the key is in what the worker sends");
          await assertRefused(msg, key, [], [key, stored]);
        });
      }
    }

    it("a message that holds those characters and no key is delivered whole", async () => {
      const key = `abcdefgh${BS}u003cijklmnop`;
      const html = "a < b && c > d " + String.fromCharCode(0x2028) + " " + String.fromCharCode(0x2029);
      const r = rig({ forms: providerKeyForms(key) });
      r.batcher.emit(text(html));
      await r.batcher.close();
      assert.equal(r.refusals.count, 0);
      assert.equal(r.sent.length, 1);
      assert.equal((r.sent[0]!.payload as { text: string }).text, html);
    });
  });

  describe("a serialization the redaction work budget cannot cover is refused (fail closed)", () => {
    // The key spans a member name (2500 a's) and its value, so no decoded string holds it; twelve more members of 2000 a's
    // give every form of the key a candidate at each position, which charges past REDACTION_WORK_BUDGET over the whole serialization
    // while each decoded string, checked alone, stays far inside it.
    const NAME = "a".repeat(2500);
    const spanKey = `${NAME}":"b`;
    const padding = Object.fromEntries(Array.from({ length: 12 }, (_, i) => ["pad" + i, "a".repeat(2000)]));
    const forms = providerKeyForms(spanKey);
    const escapedForms = forms.map((f) => JSON.stringify(f).slice(1, -1));

    it("the over-budget serialization is refused as the within-budget one is; an unguarded batcher delivers both (unit coverage of the budget: the runner refuses this key first)", async () => {
      assert.notEqual(providerKeyShapeRefusal(spanKey), undefined, "the key-shape rule refuses this key before any frame exists");
      const bare = { [NAME]: "b" };
      const padded = { [NAME]: "b", ...padding };
      const redactRaw = makeTextRedactor([...forms, ...escapedForms]);
      const line = JSON.stringify(bare);
      assert.ok(redactRaw(line) !== line && redactRaw(line) !== REDACTION_WITHHELD, "control: within the budget the raw redactor sees the key");
      assert.equal(redactRaw(JSON.stringify(padded)), REDACTION_WITHHELD, "control: the padded serialization passes the work budget");
      for (const payload of [bare, padded]) {
        const msg: EmittedMessage = { kind: "status", agent: "worker", payload };
        await wireOf(msg);
        const r = rig({ forms });
        r.batcher.emit(msg);
        await r.batcher.close();
        assert.equal(r.sent.length, 0, "nothing was delivered");
        assert.equal(r.refusals.count, 1);
        assert.equal(r.batcher.currentSeq(), 0);
      }
    });

    it("a key the rule accepts is refused the same way when the serialization passes the budget, though each decoded string stays inside it", async () => {
      const key = "a".repeat(2500);
      assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
      const keyForms = providerKeyForms(key);
      const payload = Object.fromEntries(Array.from({ length: 16 }, (_, i) => ["pad" + i, "a".repeat(2000)]));
      const decoded = makeTextRedactor(keyForms);
      for (const value of Object.values(payload)) assert.equal(decoded(value), value, "control: each decoded string alone is inside the budget and holds no key");
      const redactRaw = makeTextRedactor([...keyForms, ...keyForms.map((f) => JSON.stringify(f).slice(1, -1))]);
      assert.equal(redactRaw(JSON.stringify(payload)), REDACTION_WITHHELD, "control: the whole serialization passes the work budget");
      const msg: EmittedMessage = { kind: "status", agent: "worker", payload };
      await wireOf(msg);
      const r = rig({ forms: keyForms });
      r.batcher.emit(msg);
      await r.batcher.close();
      assert.equal(r.sent.length, 0, "nothing was delivered");
      assert.equal(r.refusals.count, 1);
      assert.equal(r.batcher.currentSeq(), 0);
    });
  });
});

describe("the walk precedes the sanitation: a payload past the bound is read no further than the walk reads it", () => {
  /** A Proxy over `target` that counts every get, own-key and descriptor trap a reader fires. */
  function counted<T extends object>(target: T, tally: { n: number }): T {
    return new Proxy(target, {
      get(t, k, r) { tally.n++; return Reflect.get(t, k, r); },
      ownKeys(t) { tally.n++; return Reflect.ownKeys(t); },
      getOwnPropertyDescriptor(t, k) { tally.n++; return Reflect.getOwnPropertyDescriptor(t, k); },
      has(t, k) { tally.n++; return Reflect.has(t, k); },
    });
  }
  const wideObject = (n: number): Record<string, number> => Object.fromEntries(Array.from({ length: n }, (_, i) => ["k" + i, i]));

  it("an over-bound wide object is read exactly as often as a bare boundedWalk reads it, not by sanitation or redaction", async () => {
    const members = PAYLOAD_WALK_LIMITS.maxNodes * 2;
    const bare = { n: 0 };
    assert.equal(boundedWalk({ wide: counted(wideObject(members), bare) }, PAYLOAD_WALK_LIMITS).ok, false);
    assert.ok(bare.n > 0, "control: the walk does read the proxy");
    const tally = { n: 0 };
    const r = rig({ redacted: [PAT] });
    r.batcher.emit({ kind: "tool_result", agent: "lead", payload: { wide: counted(wideObject(members), tally) } });
    await r.batcher.close();
    assert.equal(r.sent.length, 0, "nothing was delivered");
    assert.equal(r.refusals.count, 1);
    assert.equal(tally.n, bare.n, "the guarded emit read the payload as the bare walk does");
  });

  it("an over-bound array is read only for its length", async () => {
    // Ten times the node budget: a sparse array costs the walk one read of its length however long it is.
    const sparse: unknown[] = [];
    sparse.length = PAYLOAD_WALK_LIMITS.maxNodes * 10;
    const reads: string[] = [];
    const proxied = new Proxy(sparse, { get(t, k, r) { reads.push(String(k)); return Reflect.get(t, k, r); } });
    const r = rig({ redacted: [PAT] });
    r.batcher.emit({ kind: "tool_result", agent: "lead", payload: { rows: proxied } });
    await r.batcher.close();
    assert.equal(r.sent.length, 0, "nothing was delivered");
    assert.equal(r.refusals.count, 1);
    assert.equal(reads.length, 1, `nothing but the length was read (first reads: ${reads.slice(0, 3).join(",")})`);
    assert.equal(reads[0], "length");
  });

  it("an in-bound proxied payload IS read further by sanitation and redaction (positive control)", async () => {
    const make = (tally: { n: number }): Record<string, unknown> => ({ text: "x", wide: counted(wideObject(50), tally) });
    const bare = { n: 0 };
    assert.equal(boundedWalk(make(bare), PAYLOAD_WALK_LIMITS).ok, true);
    const tally = { n: 0 };
    const r = rig({ redacted: [PAT] });
    r.batcher.emit({ kind: "tool_result", agent: "lead", payload: make(tally) });
    await r.batcher.close();
    assert.equal(r.sent.length, 1);
    assert.ok(tally.n > bare.n, `the engine read the payload (${tally.n}) beyond the walk alone (${bare.n})`);
  });
});

describe("the optional boundary", () => {
  const checkpoint = (extra: Record<string, unknown> = {}): EmittedMessage => ({
    kind: "status", agent: "cross-checker", optional: true,
    payload: { event: "codex_usage_checkpoint", subtype: "cross_check", modelUsage: { m: { inputTokens: 10 } }, ...extra },
  });

  it("an optional frame the guard refuses consumes no seq and leaves the optional slot free", async () => {
    const r = rig();
    r.batcher.emit(checkpoint({ leak: KEY }));
    assert.equal(r.batcher.currentSeq(), 0);
    assert.equal(r.refusals.count, 1);
    r.batcher.emit(checkpoint());
    assert.equal(r.batcher.currentSeq(), 1, "the next optional frame is admitted: the refused one was never outstanding");
    await r.batcher.close();
    assert.deepEqual(r.sent.map((m) => m.seq), [1]);
  });

  it("the optional size probe still runs for a guarded batcher, and for an unguarded one: an over-size frame is dropped with no seq", async () => {
    for (const guard of [true, false]) {
      const r = rig({ guard });
      r.batcher.emit(checkpoint({ blob: "z".repeat(OPTIONAL_MAX_BYTES + 1) }));
      assert.equal(r.batcher.currentSeq(), 0, `guard=${guard}`);
      assert.equal(records(r.lines, "optional run message too large; dropped without a seq").length, 1, `guard=${guard}`);
      assert.equal(r.refusals.count, 0, "a size drop is the probe's, not a provider refusal");
      r.batcher.emit(checkpoint());
      assert.equal(r.batcher.currentSeq(), 1);
      await r.batcher.close();
    }
  });

  it("the guard runs before the size probe: an over-size optional frame whose agent is the key is refused and counted, and the probe's warning never names it", async () => {
    const msg: EmittedMessage = { kind: "status", agent: KEY, optional: true, payload: { blob: "z".repeat(OPTIONAL_MAX_BYTES + 1) } };
    const plain = rig({ guard: false });
    plain.batcher.emit(msg);
    assert.equal(records(plain.lines, "optional run message too large; dropped without a seq").length, 1, "control: an unguarded batcher's probe drops it");
    await plain.batcher.close();
    const r = rig();
    r.batcher.emit(msg);
    assert.equal(r.refusals.count, 1, "refused by the guard");
    assert.equal(records(r.lines, "optional run message too large; dropped without a seq").length, 0, "the probe never saw it");
    assert.equal(logCarries(r.lines, KEY), false, "no log record carries the key");
    assert.equal(r.batcher.currentSeq(), 0);
    await r.batcher.close();
  });

  it("a guarded batcher refuses a key in an optional frame before the probe; an unguarded one sends it", async () => {
    const guarded = rig();
    guarded.batcher.emit(checkpoint({ leak: KEY }));
    await guarded.batcher.close();
    assert.equal(guarded.sent.length, 0, "nothing was delivered");
    const plain = rig({ guard: false });
    plain.batcher.emit(checkpoint({ leak: KEY }));
    await plain.batcher.close();
    assert.equal(plain.sent.length, 1);
  });
});

describe("a refusal never reaches the outbox", () => {
  const tmpRoots: string[] = [];
  afterEach(async () => {
    for (const r of tmpRoots.splice(0)) await fs.rm(r, { recursive: true, force: true }).catch(() => undefined);
  });

  it("a spilled stream holds the numbered frames only, contiguous, with no trace of a refused one", async () => {
    const dir = await fs.mkdtemp(path.join(os.tmpdir(), "batcher-provider-guard-"));
    tmpRoots.push(dir);
    const outbox = new Outbox({ root: path.join(dir, "outbox"), log: nullLogger(), runMaxBytes: 64 * 1024 * 1024, maxBytes: 512 * 1024 * 1024, retentionMs: 7 * 86_400_000 });
    await outbox.init();
    const client = {
      async postMessages(): Promise<void> { throw new RequestError("POST", `/api/worker/runs/${RUN}/messages`, 503, '{"error":"status 503"}'); },
    } as unknown as WorkerClient;
    let refusals = 0;
    const batcher = new MessageBatcher(client, RUN, 0, 5, nullLogger(), undefined, undefined, {
      outbox, generation: 3, transientTripMs: 40, providerKeyForms: FORMS, onProviderRefusal: () => { refusals++; },
    });
    const waitFor = async (cond: () => boolean, label: string): Promise<void> => {
      const deadline = Date.now() + 4000;
      while (!cond()) {
        if (Date.now() > deadline) assert.fail(`timed out waiting for: ${label}`);
        await sleep(10);
      }
    };
    batcher.emit(text("first"));
    await waitFor(() => batcher.isSpilled(), "the batcher spills");
    batcher.emit(text(`leak ${KEY}`));
    batcher.emit({ kind: "text", agent: "lead", payload: { rows: Object.assign([], { length: 20_000 }) } });
    batcher.emit(text("second"));
    await waitFor(() => outbox.depthFor(RUN)?.pendingMessages === 2, "both numbered frames are in the outbox");
    assert.equal(refusals, 2);
    assert.equal(batcher.currentSeq(), 2);
    await batcher.close();
    const drained: OutgoingMessage[] = [];
    await outbox.drainRun(RUN, async (batch) => { drained.push(...batch); });
    assert.deepEqual(drained.map((m) => m.seq), [1, 2]);
    assert.deepEqual(drained.map((m) => (m.payload as { text: string }).text), ["first", "second"]);
  });
});

describe("a tombstone after emit is safe: the guard has already checked everything it copies", () => {
  it("an api-rejected frame is replaced by a marker that keeps its seq, with no refusal and no key", async () => {
    const posted: OutgoingMessage[] = [];
    const client = {
      async postMessages(_runId: string, messages: OutgoingMessage[]): Promise<void> {
        if (messages.some((m) => (m.payload as { text?: string }).text === "poison")) {
          throw new RequestError("POST", `/api/worker/runs/${RUN}/messages`, 400, '{"error":"invalid request body"}');
        }
        posted.push(...messages);
      },
    } as unknown as WorkerClient;
    const { logger } = recordingLogger();
    let refusals = 0;
    const batcher = new MessageBatcher(client, RUN, 0, 1, logger, undefined, undefined, {
      providerKeyForms: FORMS, onProviderRefusal: () => { refusals++; }, onPermanentFailure: () => { assert.fail("a rejected frame must not trip the breaker"); },
    });
    batcher.emit({ kind: "text", agent: "lead", agentLabel: "lane", payload: { text: "ok one" } });
    batcher.emit({ kind: "tool_result", agent: "lead", agentLabel: "lane", payload: { text: "poison" } });
    batcher.emit({ kind: "text", agent: "lead", agentLabel: "lane", payload: { text: "ok two" } });
    await batcher.close();
    assert.deepEqual(posted.map((m) => m.seq), [1, 2, 3], "the poisoned seq is kept, as a marker");
    const marker = posted[1]!;
    assert.equal(marker.kind, "status");
    assert.equal(marker.agent_label, "lane");
    const payload = marker.payload as Record<string, unknown>;
    assert.equal(payload["event"], "message_dropped");
    assert.equal(payload["reason"], "payload rejected by the api", "a literal reason");
    assert.equal(payload["kind"], "tool_result", "the original kind, already checked");
    assert.equal(JSON.stringify(marker).includes("poison"), false, "no payload content is copied");
    assert.equal(refusals, 0);
  });

  it("an over-size message in the walk bound is tombstoned at emit under its own seq, and the guard is not told", async () => {
    // 600K two-byte characters: within the 900 KiB string budget, but 1.2 MB on the wire.
    const r = rig();
    r.batcher.emit(text("é".repeat(600_000)));
    r.batcher.emit(text("after"));
    await r.batcher.close();
    assert.deepEqual(r.sent.map((m) => m.seq), [1, 2]);
    const marker = r.sent[0]!.payload as Record<string, unknown>;
    assert.equal(marker["event"], "message_truncated");
    assert.equal(marker["reason"], "the api cannot accept a message this large");
    assert.ok((marker["bytes"] as number) > MAX_MESSAGE_BYTES);
    assert.equal(r.refusals.count, 0);
  });
});

describe("production-path reconstruction: a key the production redaction itself assembles", () => {
  // The redactors mask the PAT with `***REDACTED***` and never rescan, so `<PAT><suffix>` becomes `***REDACTED***<suffix>`,
  // which is a valid provider key. Both production redactors run with the real secret list the runner passes.
  const secrets = [PAT, ...RECON_FORMS];
  const placements: Array<[string, EmittedMessage, (m: OutgoingMessage) => string]> = [
    ["a payload value", text(PAT + SUFFIX), (m) => (m.payload as { text: string }).text],
    ["a payload member name", { kind: "status", agent: "worker", payload: { [PAT + SUFFIX]: 1 } }, (m) => Object.keys(m.payload)[0]!],
    ["the agent_label", { kind: "text", agent: "lead", agentLabel: PAT + SUFFIX, payload: { text: "clean" } }, (m) => m.agent_label!],
    ["the agent_instance", { kind: "text", agent: "lead", agentInstance: PAT + SUFFIX, payload: { text: "clean" } }, (m) => m.agent_instance!],
  ];
  for (const [name, msg, read] of placements) {
    it(`${name}: unguarded it goes out as the key; guarded it is refused with no seq and the runner is told`, async () => {
      const plain = rig({ guard: false, redacted: secrets });
      plain.batcher.emit(msg);
      await plain.batcher.close();
      assert.equal(plain.sent.length, 1);
      assert.equal(read(plain.sent[0]!), RECON_KEY, "control: production redaction turned the PAT into the provider key");
      const guarded = rig({ forms: RECON_FORMS, redacted: secrets });
      guarded.batcher.emit(msg);
      assert.equal(guarded.batcher.currentSeq(), 0, "no seq consumed");
      await guarded.batcher.close();
      assert.equal(guarded.sent.length, 0, "nothing was delivered");
      assert.equal(guarded.refusals.count, 1);
      assert.equal(logCarries(guarded.lines, RECON_KEY), false, "the log carries nothing of the message");
      assert.equal(logCarries(guarded.lines, PAT + SUFFIX), false, "nor the text that was masked into the key");
    });
  }

  it("the same value without the PAT in front is masked by production redaction and passes: only what the mask assembled is refused", async () => {
    const r = rig({ forms: RECON_FORMS, redacted: secrets });
    r.batcher.emit(text(`see ${RECON_KEY} and ${PAT}`));
    await r.batcher.close();
    assert.equal(r.sent.length, 1);
    assert.equal((r.sent[0]!.payload as { text: string }).text, `see ${MASK} and ${MASK}`);
    assert.equal(r.refusals.count, 0);
  });
});

describe("the largest legitimate cross-check frames fit the walk limits", () => {
  // Every kind the cross-check runner's batcher emits (cross-check-runner.ts): the activity recorder's start, per-call and
  // summary frames, the plan instructions status, the usage init and result frames of either engine, a codex usage
  // checkpoint (optional), and the fixed diagnostic. The code stage's coverage evidence (every path read) never rides the
  // batcher: it goes in the verdict body, so a many-paths frame is not a checker frame.
  const payloadOk = (label: string, payload: Record<string, unknown>): void => {
    const walked = boundedWalk(payload, PAYLOAD_WALK_LIMITS);
    assert.ok(walked.ok, `${label} is inside PAYLOAD_WALK_LIMITS (${JSON.stringify(walked)})`);
  };
  const longPath = Array.from({ length: 12 }, (_, i) => `dir${i}`.padEnd(40, "d")).join("/").slice(0, 500);

  it("the activity frames: start, a read, a search, a denial and the summary, at their largest", () => {
    const frames: Array<Record<string, unknown>> = [];
    const rec = new CheckActivityRecorder((p) => { frames.push(structuredClone(p)); }, { generation: 2_147_483_647, cap: 200 });
    rec.attach("/checkout", "/home");
    rec.start();
    rec.modelStarted();
    rec.begin("a", "read", longPath);
    rec.settle("a", { outcome: "ok", lines: [1, 2_147_483_647] });
    rec.begin("b", "search", longPath);
    rec.settle("b", { outcome: "ok", matches: 2_147_483_647, matchesTruncated: true });
    rec.begin("c", "read", "../outside");
    rec.settle("c", { outcome: "denied" });
    rec.summary("claude", "code", true);
    assert.equal(frames.length, 5);
    for (const frame of frames) payloadOk(String(frame["event"]), frame);
    const sizes = frames.map((f) => boundedWalk(f, PAYLOAD_WALK_LIMITS)).map((w) => (w.ok ? w.nodes : -1));
    assert.ok(Math.max(...sizes) < 64, `the largest activity frame is ${Math.max(...sizes)} nodes`);
  });

  it("the fixed diagnostics and the instructions status are a few nodes", () => {
    for (const code of ["provider_error", "checker_error_result", "transport_ended", "no_complete_verdict", "tool_budget_exceeded",
      "unknown_execution_error", "provider_redaction_withheld", "provider_key_residual", "provider_key_sink", "provider_frame_bound", "provider_stdout_refused"] as const) {
      for (const [stage, harness] of [["plan", "claude"], ["code", "codex"]] as const) {
        payloadOk(code, { ...crossCheckDiagnostic(crossCheckExecutionError(code), stage, harness) });
      }
    }
    payloadOk("instructions status", { text: "plan cross-check repository instructions read: truncated" });
  });

  it("the codex usage frames: init, a checkpoint and the result", () => {
    const entry = { inputTokens: 2_147_483_647, cacheReadInputTokens: 2_147_483_647, cacheCreationInputTokens: 2_147_483_647, outputTokens: 2_147_483_647, reasoningOutputTokens: 2_147_483_647, costStatus: "unreported" };
    const model = "m".repeat(255);
    payloadOk("init", { event: "init", model, harness: "codex" });
    payloadOk("checkpoint", { event: "codex_usage_checkpoint", subtype: "cross_check", modelUsage: { [model]: entry } });
    payloadOk("result", { event: "result", subtype: "cross_check", is_error: false, modelUsage: { [model]: entry } });
  });

  it("a Claude usage frame at the frame bound stays far inside the batcher's: the payload is a projection of a walked frame", () => {
    // The checker walks a provider-bound frame against FRAME_WALK_LIMITS before anything projects it; the projection copies
    // members of that frame and adds a few fixed ones. So the worst legitimate frame is one AT the frame bound.
    const base = { type: "result", subtype: "success", is_error: false, num_turns: 1, duration_ms: 1, total_cost_usd: 0.5, usage: {} as Record<string, number>, modelUsage: {} as Record<string, unknown> };
    const baseline = boundedWalk(base, FRAME_WALK_LIMITS);
    assert.ok(baseline.ok);
    const room = FRAME_WALK_LIMITS.maxNodes - baseline.nodes;
    // One model per 6 nodes: the model's object and five token counts.
    for (let i = 0; i < Math.floor(room / 6); i++) base.modelUsage["model-" + i] = { inputTokens: 1, outputTokens: 2, cacheReadInputTokens: 3, cacheCreationInputTokens: 4, costUSD: 0.1 };
    for (let i = 0; boundedWalk(base, FRAME_WALK_LIMITS).ok; i++) base.usage["u" + i] = i;
    delete base.usage["u" + (Object.keys(base.usage).length - 1)];
    const atBound = boundedWalk(base, FRAME_WALK_LIMITS);
    assert.ok(atBound.ok && atBound.nodes >= FRAME_WALK_LIMITS.maxNodes - 1, `control: the frame is at the frame bound (${JSON.stringify(atBound)})`);
    const mapped = mapSdkMessage({ ...base, result: "the verdict text" });
    assert.equal(mapped.length, 1);
    const projected = { ...mapped[0]!.payload, is_error: false };
    const walked = boundedWalk(projected, PAYLOAD_WALK_LIMITS);
    assert.ok(walked.ok, JSON.stringify(walked));
    assert.ok(walked.nodes <= atBound.nodes + 8, `the projection adds only fixed members (${walked.nodes} against ${atBound.nodes})`);
    // A long string at the frame's string bound, in the failed result's `errors`, is copied whole and still fits.
    const failed = mapSdkMessage({ type: "result", subtype: "error_during_execution", is_error: true, errors: ["e".repeat(FRAME_WALK_LIMITS.maxStringUnits - 100)], usage: {}, modelUsage: {} });
    payloadOk("failed result", failed[0]!.payload);
    assert.ok(FRAME_WALK_LIMITS.maxStringUnits < PAYLOAD_WALK_LIMITS.maxStringUnits);
  });

  it("a guarded batcher delivers every one of them: none is refused", async () => {
    const r = rig();
    const frames: Array<Record<string, unknown>> = [];
    const rec = new CheckActivityRecorder((p) => { frames.push(structuredClone(p)); r.batcher.emit({ kind: "status", agent: "cross-checker", payload: p }); }, { generation: 7 });
    rec.attach("/checkout", "/home");
    rec.start();
    rec.modelStarted();
    rec.begin("a", "read", "src/a.ts");
    rec.settle("a", { outcome: "ok", lines: [1, 20] });
    rec.summary("codex", "plan", true);
    r.batcher.emit({ kind: "status", agent: "worker", payload: { text: "plan cross-check repository instructions read: complete" } });
    r.batcher.emit({ kind: "status", agent: "cross-checker", payload: { event: "init", model: "gw/astra-target", harness: "codex" } });
    r.batcher.emit({ kind: "status", agent: "cross-checker", optional: true, payload: { event: "codex_usage_checkpoint", subtype: "cross_check", modelUsage: { m: { inputTokens: 1 } } } });
    r.batcher.emit({ kind: "status", agent: "cross-checker", payload: { event: "result", subtype: "cross_check", is_error: false, modelUsage: { m: { inputTokens: 1 } } } });
    r.batcher.emit({ kind: "status", agent: "cross-checker", payload: { ...crossCheckDiagnostic(crossCheckExecutionError("provider_frame_bound"), "plan", "claude") } });
    await r.batcher.close();
    assert.equal(r.refusals.count, 0);
    assert.equal(r.sent.length, frames.length + 5);
  });
});
