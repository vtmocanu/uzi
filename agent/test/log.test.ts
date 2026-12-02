import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { scanJsonText } from "../src/bounded-json.js";
import { createLogger, type Logger } from "../src/log.js";
import { goHtmlEscaped, makeProviderKeyCheck, makeProviderRawCheck, providerKeyShapeRefusal } from "../src/provider-verdict-guard.js";
import { REDACTION_WITHHELD, makeTextRedactor, providerKeyForms } from "../src/redact.js";

/** Capture everything the logger writes to stdout+stderr while `fn` runs, so a
 *  test can assert what the real SecretRegistry scrubs (its scrub() is internal —
 *  the serialized line is the only public observation point). */
function capture(fn: () => void): string {
  const chunks: string[] = [];
  const origOut = process.stdout.write;
  const origErr = process.stderr.write;
  const grab = (c: unknown): boolean => {
    chunks.push(typeof c === "string" ? c : String(c));
    return true;
  };
  process.stdout.write = grab as unknown as typeof process.stdout.write;
  process.stderr.write = grab as unknown as typeof process.stderr.write;
  try {
    fn();
  } finally {
    process.stdout.write = origOut;
    process.stderr.write = origErr;
  }
  return chunks.join("");
}

describe("SecretRegistry — run-scoped, reference-counted eviction (PRD #42 Decision 7)", () => {
  it("keeps a shared secret scrubbed until its LAST holder is evicted", () => {
    const log = createLogger("info");
    // Same user ⇒ two concurrent runs register the identical PAT.
    const PAT = "shared-user-pat-00000000";
    log.addSecret(PAT); // run A
    log.addSecret(PAT); // run B (concurrent, same user)

    // Run A terminates and evicts its copy. Run B is still active, so the PAT MUST
    // stay scrubbed — this is the concurrency-safety property that a plain Set (or a
    // non-counted remove) would violate by un-scrubbing B's live credential.
    log.removeSecret(PAT);
    const whileBActive = capture(() => log.info("op", { header: PAT }));
    assert.ok(!whileBActive.includes(PAT), "PAT must stay scrubbed while a sibling run still holds it");
    assert.ok(whileBActive.includes("***REDACTED***"));

    // Run B terminates and evicts the last copy — only now is the string dropped.
    log.removeSecret(PAT);
    const afterBoth = capture(() => log.info("op", { header: PAT }));
    assert.ok(afterBoth.includes(PAT), "a fully-evicted secret is no longer scrubbed");
  });

  it("treats removeSecret of a never-added / worker-lifetime secret safely", () => {
    const log = createLogger("info");
    const JOIN = "worker-join-token-000000"; // added once in main(), never removed
    log.addSecret(JOIN);
    // A spurious evict for a value that was never added is a harmless no-op and must
    // not disturb the join token, which stays scrubbed for the whole process life.
    log.removeSecret("never-added-value-000000");
    log.removeSecret("never-added-value-000000");
    const line = capture(() => log.error("boom", { token: JOIN }));
    assert.ok(!line.includes(JOIN) && line.includes("***REDACTED***"), "join token stays scrubbed");
  });

  it("shares one registry across child loggers (evict on the parent scrubs on a child)", () => {
    const log = createLogger("info");
    const child = log.child({ run_id: "r1" });
    const SECRET = "run-scoped-secret-000000";
    log.addSecret(SECRET);
    const before = capture(() => child.info("x", { s: SECRET }));
    assert.ok(!before.includes(SECRET), "a child scrubs a secret registered on the parent");
    log.removeSecret(SECRET);
    const after = capture(() => child.info("x", { s: SECRET }));
    assert.ok(after.includes(SECRET), "the child stops scrubbing once the shared registry evicts it");
  });

  it("ignores too-short secrets (guard against corrupting unrelated output)", () => {
    const log = createLogger("info");
    log.addSecret("short"); // < 8 chars, must be ignored by both add and remove
    log.removeSecret("short");
    const line = capture(() => log.info("x", { s: "short and sweet" }));
    assert.ok(line.includes("short and sweet"), "a too-short value is never scrubbed");
  });
});

describe("SecretRegistry: JSON-escaped secrets (PRD #4320)", () => {
  it("redacts a secret containing a quote and a backslash even though JSON.stringify escapes both", () => {
    const log = createLogger("info");
    // Assembled at runtime: no provider-token-shaped literal in source.
    const secret = ["gw", 'key"with', "back\\slash", "tail-abcdefgh"].join("-");
    assert.ok(JSON.stringify(secret).slice(1, -1) !== secret, "the fixture really is escaped by JSON");
    log.addSecret(secret);
    const out = capture(() => log.info("failed", { detail: `gateway said ${secret}`, nested: { s: secret } }));
    assert.ok(!out.includes(secret), "raw form absent");
    assert.ok(!out.includes(JSON.stringify(secret).slice(1, -1)), "escaped form absent");
    assert.ok(out.includes("***REDACTED***"));
  });
});

describe("SecretRegistry indexed path (past 64 registered strings)", () => {
  const fill = (log: ReturnType<typeof createLogger>, n: number, tag: string): string[] => {
    const all = Array.from({ length: n }, (_, i) => `${tag}-filler-secret-${String(i).padStart(4, "0")}`);
    for (const s of all) log.addSecret(s);
    return all;
  };

  it("keeps a secret registered twice until it is removed twice", () => {
    const log = createLogger("info");
    fill(log, 70, "a");
    capture(() => log.info("warm", {}));
    const S = "twice-registered-secret-00";
    log.addSecret(S);
    log.addSecret(S);
    log.removeSecret(S);
    assert.ok(!capture(() => log.info("x", { v: S })).includes(S), "still masked after one removal");
    log.removeSecret(S);
    assert.ok(capture(() => log.info("x", { v: S })).includes(S), "unmasked after the last removal");
  });

  it("a secret added after the index exists is masked, and a removed one is not", () => {
    const log = createLogger("info");
    const all = fill(log, 70, "b");
    capture(() => log.info("warm", {}));
    const late = "late-secret-value-000000";
    log.addSecret(late);
    assert.ok(!capture(() => log.info("x", { v: late })).includes(late));
    log.removeSecret(all[3]!);
    assert.ok(capture(() => log.info("x", { v: all[3] })).includes(all[3]!));
    assert.ok(!capture(() => log.info("x", { v: all[4] })).includes(all[4]!));
  });

  it("the escaped form of one secret equal to another secret survives removing the first", () => {
    const log = createLogger("info");
    fill(log, 70, "c");
    const B = 'a\\"b-collision-0000'; // the JSON-escaped form of A below
    const A = 'a"b-collision-0000';
    assert.equal(JSON.stringify(A).slice(1, -1), B);
    log.addSecret(A);
    log.addSecret(B);
    capture(() => log.info("warm", {}));
    log.removeSecret(A);
    assert.ok(!capture(() => log.info("x", { v: B })).includes(B), "B stays masked");
    log.removeSecret(B);
    assert.equal(log.redactDiagnostic!(`z ${B} z`), `z ${B} z`, "B is unmasked once its own holder is gone");
  });

  it("crosses the 64-string threshold in both directions without changing what is masked", () => {
    const log = createLogger("info");
    const base = fill(log, 60, "d");
    const extra = Array.from({ length: 10 }, (_, i) => `extra-secret-number-${i}-0000`);
    for (const s of extra) log.addSecret(s); // 70: indexed
    assert.equal(log.redactDiagnostic!(`p ${extra[9]} ${base[0]} q`), "p ***REDACTED*** ***REDACTED*** q");
    for (const s of extra) log.removeSecret(s); // 60: per-string
    assert.equal(log.redactDiagnostic!(`p ${extra[9]} ${base[0]} q`), `p ${extra[9]} ***REDACTED*** q`);
    for (const s of extra) log.addSecret(s); // 70 again: indexed, kept current
    assert.equal(log.redactDiagnostic!(`p ${extra[9]} q`), "p ***REDACTED*** q");
    log.removeSecret(extra[9]!);
    assert.equal(log.redactDiagnostic!(`p ${extra[9]} ${extra[8]} q`), `p ${extra[9]} ***REDACTED*** q`);
  });
});

// ── PRD #4322 D33: the guarded logger, the log sink of a provider-bound check ──────────────────────────────────────
// Every key and token below is assembled from fragments at run time.

describe("a guarded logger (PRD #4322 D33)", () => {
  const WITHHELD = "log record withheld: provider key form";
  const MASK = "***REDACTED***";
  // A key with a "/" so its JSON-slash form differs from the raw one.
  const KEY = ["gw", "fixture", "key-9f3a1c7e", "x/y"].join("-");
  const FORMS = providerKeyForms(KEY);
  const PAT = ["forge", "pat", "fixture", "0001"].join("-");
  // A key that is the mask followed by a suffix: what the registry's own scrub makes of `<PAT><suffix>`.
  const SUFFIX = ["-reconstructed", "0123456789"].join("-");
  const RECON_KEY = MASK + SUFFIX;
  const RECON_FORMS = providerKeyForms(RECON_KEY);
  // A key whose raw spelling spans a member name and its value in a serialized record: `"<a>":"<b>"` holds `<a>":"<b>`.
  const SPAN_KEY = ["aaaaaaaa", "bbbbbbbb"].join('":"');
  const SPAN_FORMS = providerKeyForms(SPAN_KEY);

  function guardedLogger(forms: readonly string[] = FORMS, root: Logger = createLogger("debug")): { root: Logger; log: Logger; refusals: { count: number } } {
    const refusals = { count: 0 };
    const log = root.guarded!({ forms, onRefusal: () => { refusals.count++; } });
    return { root, log, refusals };
  }
  /** The one record a capture holds. */
  function only(output: string): Record<string, unknown> {
    const lines = output.split("\n").filter((l) => l !== "");
    assert.equal(lines.length, 1, "exactly one line: " + output.slice(0, 300));
    return JSON.parse(lines[0]!) as Record<string, unknown>;
  }
  const withheldRecord = (output: string): void => {
    const record = only(output);
    assert.deepEqual(Object.keys(record), ["ts", "level", "msg"], "a fixed line with nothing of the record");
    assert.equal(record["msg"], WITHHELD);
  };

  it("an unguarded logger writes the same lines as before, and a guarded one writes them too when no key is in them", () => {
    const run = (log: Logger): string => capture(() => {
      log.info("plain", { n: 1, ok: true, list: [1, "two", null], nested: { a: { b: "c" } } });
      log.child({ run_id: "r1" }).warn("child", { detail: "d\u0000e", ts: "override" });
      log.error("scrubbed", { s: "tok-0123456789" });
    }).replace(/"ts":"\d{4}-[^"]+"/g, '"ts":"T"');
    const plain = createLogger("info");
    plain.addSecret("tok-0123456789");
    const root = createLogger("info");
    root.addSecret("tok-0123456789");
    const expected = [
      '{"ts":"T","level":"info","msg":"plain","n":1,"ok":true,"list":[1,"two",null],"nested":{"a":{"b":"c"}}}',
      '{"ts":"override","level":"warn","msg":"child","run_id":"r1","detail":"d\\u0000e"}',
      '{"ts":"T","level":"error","msg":"scrubbed","s":"***REDACTED***"}',
    ].join("\n") + "\n";
    assert.equal(run(plain), expected);
    assert.equal(run(guardedLogger(FORMS, root).log), expected);
  });

  it("a call field carrying the key is withheld: one fixed line, the guard told once", () => {
    const { log, refusals } = guardedLogger();
    const out = capture(() => log.info("leak", { detail: "gateway said " + KEY, other: "kept?" }));
    withheldRecord(out);
    assert.equal(out.includes(KEY), false);
    assert.equal(out.includes("kept?"), false, "nothing of the record is written");
    assert.equal(refusals.count, 1);
    // Control: the same record on an unguarded logger carries the key.
    assert.ok(capture(() => createLogger("info").info("leak", { detail: "gateway said " + KEY })).includes(KEY));
  });

  it("every form of the key is withheld", () => {
    for (const form of FORMS) {
      const { log, refusals } = guardedLogger();
      withheldRecord(capture(() => log.info("leak", { v: form })));
      assert.equal(refusals.count, 1, form);
    }
  });

  it("an inherited field (the base of a child, and of a child of a child) carrying the key is withheld", () => {
    const { log, refusals } = guardedLogger();
    withheldRecord(capture(() => log.child({ run_id: "r1", ctx: KEY }).info("later")));
    withheldRecord(capture(() => log.child({ ctx: KEY }).child({ more: 1 }).warn("deeper")));
    assert.equal(refusals.count, 2);
  });

  it("the withheld line carries the logger's own ts and level, not a field's", () => {
    const { log } = guardedLogger();
    const record = only(capture(() => log.warn("x", { ts: "not-a-timestamp", level: "error", leak: KEY })));
    assert.equal(record["level"], "warn");
    assert.ok(!Number.isNaN(Date.parse(record["ts"] as string)));
    assert.notEqual(record["ts"], "not-a-timestamp");
  });

  it("child() propagates the guard to every descendant, and guarding a child leaves its parent unguarded", () => {
    const { root, log, refusals } = guardedLogger();
    withheldRecord(capture(() => log.child({ a: 1 }).child({ b: 2 }).info("x", { leak: KEY })));
    assert.equal(refusals.count, 1);
    assert.ok(capture(() => root.info("x", { leak: KEY })).includes(KEY), "the parent logger it was derived from is unchanged");
    assert.equal(refusals.count, 1);
  });

  it("a guarded logger shares the registry of the one it was derived from", () => {
    const { root, log } = guardedLogger();
    log.addSecret("shared-registry-secret-00");
    assert.equal(only(capture(() => root.info("x", { s: "shared-registry-secret-00" })))["s"], MASK);
  });

  it("guarding a guarded logger adds a guard: either key refuses, and both guards are told", () => {
    const { log: first, refusals: a } = guardedLogger();
    const b = { count: 0 };
    const both = first.guarded!({ forms: RECON_FORMS, onRefusal: () => { b.count++; } });
    withheldRecord(capture(() => both.info("x", { leak: KEY })));
    withheldRecord(capture(() => both.info("x", { leak: RECON_KEY })));
    assert.deepEqual([a.count, b.count], [2, 2]);
    assert.equal(only(capture(() => both.info("x", { fine: 1 })))["msg"], "x");
  });

  describe("the final line is checked after the registry's scrub", () => {
    it("a registry that holds the key masks it first, and the line is written masked with no refusal", () => {
      const root = createLogger("info");
      for (const form of FORMS) root.addSecret(form);
      const { log, refusals } = guardedLogger(FORMS, root);
      const out = capture(() => log.info("x", { detail: KEY }));
      assert.equal(only(out)["detail"], MASK);
      assert.equal(refusals.count, 0);
    });

    it("a key the scrub assembled itself is withheld: <registered secret><suffix> becomes the mask and the suffix, which spells the key", () => {
      const root = createLogger("info");
      root.addSecret(PAT);
      const unguarded = capture(() => root.info("x", { v: PAT + SUFFIX }));
      assert.equal(only(unguarded)["v"], RECON_KEY, "control: the registry's own scrub makes the key");
      const { log, refusals } = guardedLogger(RECON_FORMS, root);
      const out = capture(() => log.info("x", { v: PAT + SUFFIX }));
      withheldRecord(out);
      assert.equal(out.includes(RECON_KEY), false);
      assert.equal(refusals.count, 1);
    });

    it("a key the first scrub assembled is withheld and counted even when the registry holds it too, so the second scrub would mask it", () => {
      const root = createLogger("info");
      root.addSecret(PAT);
      for (const form of RECON_FORMS) root.addSecret(form);
      assert.equal(only(capture(() => root.info("x", { v: PAT + SUFFIX })))["v"], RECON_KEY, "control: one scrub makes the key");
      assert.equal(root.redactDiagnostic!(RECON_KEY), MASK, "control: and a second scrub masks it, the registry holding it");
      const { log, refusals } = guardedLogger(RECON_FORMS, root);
      const out = capture(() => log.info("x", { v: PAT + SUFFIX }));
      withheldRecord(out);
      assert.equal(out.includes(RECON_KEY), false);
      assert.equal(refusals.count, 1);
    });
  });

  describe("the raw characters and the decoded string tokens are each enough, and each is needed", () => {
    it("RAW only: a key that spans a member name and its value reads as a key in the line and in neither token", () => {
      const record = { aaaaaaaa: "bbbbbbbb" };
      const line = JSON.stringify(record);
      const redactRaw = makeTextRedactor([...SPAN_FORMS]);
      assert.notEqual(redactRaw(line), line, "control: the serialized line carries the key");
      const isHit = makeProviderKeyCheck(SPAN_FORMS);
      const tokens: string[] = [];
      assert.equal(scanJsonText(line, { maxDepth: 8, maxNodes: 64, visit: (s) => { tokens.push(s); } }), "ok");
      assert.deepEqual(tokens, ["aaaaaaaa", "bbbbbbbb"]);
      assert.equal(tokens.some(isHit), false, "control: neither decoded string carries the key");
      const { log, refusals } = guardedLogger(SPAN_FORMS);
      withheldRecord(capture(() => log.info("x", record)));
      assert.equal(refusals.count, 1);
    });

    it("DECODED only: a key split by a NUL serializes as an escape sequence the raw characters never join", () => {
      const split = KEY.slice(0, 7) + "\u0000" + KEY.slice(7);
      const line = JSON.stringify({ v: split });
      assert.ok(line.includes("\\u0000"), "control: the NUL is written as a six-character escape");
      const escaped = FORMS.map((f) => JSON.stringify(f).slice(1, -1));
      assert.equal(makeTextRedactor([...FORMS, ...escaped])(line), line, "control: the raw characters hold no key, even with the escaped forms");
      assert.ok(makeProviderKeyCheck(FORMS)(split), "control: the decoded string is a key (a Cc split)");
      const { log, refusals } = guardedLogger();
      const out = capture(() => log.info("x", { v: split }));
      withheldRecord(out);
      assert.equal(refusals.count, 1);
      // Control: the registry does not mask it either, and an unguarded logger writes the pieces.
      const root = createLogger("info");
      for (const form of FORMS) root.addSecret(form);
      assert.ok(capture(() => root.info("x", { v: split })).includes("\\u0000"));
    });

    it("DECODED only: a key split by a bell, which the serialization escapes, in a member name", () => {
      const split = KEY.slice(0, 5) + "\u0007" + KEY.slice(5);
      const line = JSON.stringify({ [split]: 1 });
      assert.ok(line.includes("\\u0007"), "control: the bell is written as a six-character escape");
      const escaped = FORMS.map((f) => JSON.stringify(f).slice(1, -1));
      assert.equal(makeTextRedactor([...FORMS, ...escaped])(line), line, "control: the raw characters hold no key, even with the escaped forms");
      assert.ok(makeProviderKeyCheck(FORMS)(split), "control: the decoded name is a key (a Cc split)");
      const { log, refusals } = guardedLogger();
      withheldRecord(capture(() => log.info("x", { [split]: 1 })));
      assert.equal(refusals.count, 1);
    });

    it("GO-HTML only: a key that begins in the escape Go writes for `<` is spelled by the line a json-file driver stores, not by the line written", () => {
      // The key holds no backslash (the key-shape rule accepts it); a record field holds the character the escape stands for.
      const letters = ["abcdefgh", "ijklmnop"].join("");
      const key = "u003c" + letters;
      const forms = providerKeyForms(key);
      const record = { v: "<" + letters };
      const line = JSON.stringify(record);
      const redactRaw = makeProviderRawCheck(forms);
      assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
      assert.equal(redactRaw(line), false, "control: the line as written holds no key");
      const tokens: string[] = [];
      assert.equal(scanJsonText(line, { maxDepth: 8, maxNodes: 64, visit: (s) => { tokens.push(s); } }), "ok");
      assert.equal(tokens.some(makeProviderKeyCheck(forms)), false, "control: and neither does a decoded string");
      assert.equal(redactRaw(goHtmlEscaped(line)), true, "control: the line with Go's escapes written out does");
      const { log, refusals } = guardedLogger(forms);
      const out = capture(() => log.info("x", record));
      withheldRecord(out);
      assert.equal(out.includes(letters), false, "nothing of the record is written");
      assert.equal(refusals.count, 1);
      // Control: the same record on an unguarded logger is written, as the characters.
      assert.ok(capture(() => createLogger("info").info("x", record)).includes("<" + letters));
    });

    it("a record that holds the HTML-unsafe characters and no key is written whole", () => {
      const { log, refusals } = guardedLogger(providerKeyForms("u003c" + "abcdefghijklmnop"));
      const out = capture(() => log.info("x", { v: "a < b && c > d " + String.fromCharCode(0x2028) + String.fromCharCode(0x2029) }));
      assert.equal(only(out)["msg"], "x");
      assert.equal(refusals.count, 0);
    });

    it("a raw check that passes the redaction work budget withholds the record, on a key the decoded check cannot see", () => {
      // The key spans a member name (2500 a's) and its value, so no decoded string holds it. Twelve more members of 2000 a's give
      // every form of the key a candidate at each position, which charges past REDACTION_WORK_BUDGET over the whole line while each
      // decoded string, checked alone, stays far inside it.
      const name = "a".repeat(2500);
      const spanKey = `${name}":"b`;
      const forms = providerKeyForms(spanKey);
      const fields = { [name]: "b", ...Object.fromEntries(Array.from({ length: 12 }, (_, i) => ["pad" + i, "a".repeat(2000)])) };
      const line = JSON.stringify(fields);
      const redactRaw = makeTextRedactor([...forms, ...forms.map((f) => JSON.stringify(f).slice(1, -1))]);
      assert.equal(redactRaw(line), REDACTION_WITHHELD, "control: the raw redactor passes its work budget on this line");
      const isHit = makeProviderKeyCheck(forms);
      const tokens: string[] = [];
      assert.equal(scanJsonText(line, { maxDepth: 8, maxNodes: 64, visit: (s) => { tokens.push(s); } }), "ok");
      assert.equal(tokens.some((t) => t.includes(spanKey)), false, "control: no decoded string holds the key");
      assert.equal(tokens.some(isHit), false, "control: and the decoded check, string by string, finds nothing and withholds none");
      const { log, refusals } = guardedLogger(forms);
      const out = capture(() => log.info("x", fields));
      withheldRecord(out);
      assert.equal(out.includes(spanKey), false);
      assert.equal(refusals.count, 1);
    });
  });

  describe("a record the guard cannot bound is withheld", () => {
    it("past each walk limit: nodes, depth and string units", () => {
      let deep: unknown = 1;
      for (let i = 0; i < 40; i++) deep = [deep];
      for (const fields of [
        { rows: Object.assign([], { length: 20_000 }) },
        { deep },
        { text: "x".repeat(1024 * 1024) },
      ]) {
        const { log, refusals } = guardedLogger();
        withheldRecord(capture(() => log.info("big", fields)));
        assert.equal(refusals.count, 1);
      }
    });

    it("bounds a sparse array before reading elements and refuses proxies without invoking them", () => {
      const sparse: unknown[] = [];
      sparse.length = 16_384 * 10;
      let reads = 0;
      Object.defineProperty(sparse, "0", { get() { reads++; return 0; } });
      const proxy = new Proxy(sparse, { get(target, key, receiver) {
        reads++;
        return Reflect.get(target, key, receiver);
      } });
      const { log, refusals } = guardedLogger();
      withheldRecord(capture(() => log.info("big", { rows: sparse })));
      withheldRecord(capture(() => log.info("proxy", { rows: proxy })));
      assert.equal(reads, 0);
      assert.equal(refusals.count, 2);
    });

    it("uses a circular marker for a guarded record and keeps the unguarded behavior", () => {
      const cyclic: Record<string, unknown> = {};
      cyclic["self"] = cyclic;
      assert.throws(() => capture(() => createLogger("info").info("x", { cyclic })), TypeError);
      const { log, refusals } = guardedLogger();
      assert.deepEqual(only(capture(() => log.info("x", { cyclic })))["cyclic"], { self: "[Circular]" });
      assert.equal(refusals.count, 0);
    });

    it("withholds instances outside the supported guarded log shapes", () => {
      for (const value of [new Date(0), new (class Holder { v = 1; })()]) {
        const { log, refusals } = guardedLogger();
        withheldRecord(capture(() => log.info("x", { value })));
        assert.equal(refusals.count, 1);
      }
    });

    it("withholds guarded serializer hooks and accessors without invoking them", () => {
      const { log, refusals } = guardedLogger();
      let calls = 0;
      const serializer = Object.defineProperty({ detail: "fixture" }, "toJSON", {
        value: () => { calls++; return { replacement: "fixture" }; },
      });
      const accessor = { get detail() { calls++; return "fixture"; } };
      withheldRecord(capture(() => log.info("nested serializer", { serializer })));
      withheldRecord(capture(() => log.info("top-level accessor", accessor)));
      withheldRecord(capture(() => log.child(accessor).info("child accessor")));
      assert.equal(calls, 0);
      assert.equal(refusals.count, 3);
    });

    it("keeps safe Error fields and nested data in the guarded snapshot", () => {
      const { log, refusals } = guardedLogger();
      const secret = "guarded-error-fixture-secret";
      log.addSecret(secret);
      const error = new TypeError(secret);
      Object.defineProperty(error, "stack", { value: "stack fixture", configurable: true });
      const nested = Object.assign(Object.create(null), { value: { expected: true } });
      const data = only(capture(() => log.child({ scope: "old" }).info("record", {
        scope: "new", error, nested, values: [undefined, 1n, Symbol("fixture"), () => "unused"],
      })));
      assert.equal(data["scope"], "new");
      assert.deepEqual(data["error"], { name: "TypeError", message: MASK, stack: "stack fixture" });
      assert.deepEqual(data["nested"], { value: { expected: true } });
      assert.deepEqual(data["values"], [null, "[BigInt]", "[Symbol]", "[Function]"]);
      assert.equal(refusals.count, 0);
    });

    it("keeps Error name and message without invoking a lazy stack accessor", () => {
      const error = new Error("fixture");
      let calls = 0;
      Object.defineProperty(error, "stack", { get: () => { calls++; return "lazy stack"; } });
      const { log, refusals } = guardedLogger();
      const data = only(capture(() => log.info("record", { error })));
      assert.deepEqual(data["error"], { name: "Error", message: "fixture", stack: "[Stack unavailable]" });
      assert.equal(calls, 0);
      assert.equal(refusals.count, 0);
    });

    it("a scrubbed line that no longer parses is withheld: it cannot be decoded, so it is not trusted", () => {
      const root = createLogger("info");
      root.addSecret('","level":"info"'); // a registered secret that matches the record's own structure
      const unguarded = capture(() => root.info("x", { text: "v" }));
      assert.throws(() => JSON.parse(unguarded.trim()), "control: the registry's scrub corrupted the line");
      const { log, refusals } = guardedLogger(FORMS, root);
      withheldRecord(capture(() => log.info("x", { text: "v" })));
      assert.equal(refusals.count, 1);
    });
  });

  // PRD #4322 D33, the line is ASCII-only. Docker's json-file driver cuts a container line longer than 16 KiB at a raw BYTE boundary
  // (moby daemon/logger/copier.go, defaultBufSize) and writes each broken UTF-8 byte as the text backslash-ufffd; the entry that
  // follows a cut inside a multibyte character begins with that escape, so a key that begins with a suffix of `ufffd` is spelled
  // across it (`d`, `fd`, `ffd`, `fffd`, `ufffd`, then the text after the character). The helpers port the driver's split-and-encode.
  describe("the line is ASCII-only, so a docker json-file cut inside a character spells no key", () => {
    const E = String.fromCharCode(0xe9);
    const LS = String.fromCharCode(0x2028);
    const PS = String.fromCharCode(0x2029);
    const PAIR = String.fromCharCode(0xd83d, 0xde00);
    const DEL = String.fromCharCode(0x7f);
    const C80 = String.fromCharCode(0x80);
    const REST = ["Q7xk2Lm9", "Pz4Rt8Vw3Yb6Hn"].join("");
    const SUFFIXES = ["d", "fd", "ffd", "fffd", "ufffd"];
    const DOCKER_CUT = 16 * 1024;
    const HEX = "0123456789abcdef";

    /** The `log` string docker's json-file driver stores for `bytes`: ASCII as Go's HTML-escaping encoder writes it, a whole multibyte
     *  character as itself (U+2028 and U+2029 escaped), and every byte of a character the cut broke as the text backslash-ufffd. */
    function dockerEscape(bytes: Buffer): string {
      let out = "";
      let i = 0;
      while (i < bytes.length) {
        const b = bytes[i]!;
        if (b < 0x80) {
          if (b >= 0x20 && b !== 0x5c && b !== 0x22 && b !== 0x3c && b !== 0x3e && b !== 0x26) out += String.fromCharCode(b);
          else if (b === 0x5c || b === 0x22) out += "\\" + String.fromCharCode(b);
          else if (b === 0x0a) out += "\\n";
          else if (b === 0x0d) out += "\\r";
          else if (b === 0x09) out += "\\t";
          else out += "\\u00" + HEX[b >> 4] + HEX[b & 15];
          i++;
          continue;
        }
        let size = 0;
        if (b >= 0xc2 && b <= 0xdf) size = 2; else if (b >= 0xe0 && b <= 0xef) size = 3; else if (b >= 0xf0 && b <= 0xf4) size = 4;
        let whole = size > 0 && i + size <= bytes.length;
        for (let k = 1; whole && k < size; k++) if ((bytes[i + k]! & 0xc0) !== 0x80) whole = false;
        if (!whole) { out += "\\ufffd"; i++; continue; }
        const character = bytes.subarray(i, i + size).toString("utf8");
        out += character === LS || character === PS ? "\\u202" + HEX[character.charCodeAt(0) & 15] : character;
        i += size;
      }
      return out;
    }
    /** The json-file entries docker stores for one line the container wrote: the line and its newline, cut every 16 KiB of raw bytes. */
    function dockerEntries(line: string): string[] {
      const bytes = Buffer.from(line + "\n", "utf8");
      const entries: string[] = [];
      for (let at = 0; at < bytes.length; at += DOCKER_CUT) {
        entries.push('{"log":"' + dockerEscape(bytes.subarray(at, at + DOCKER_CUT)) + '","stream":"stderr","time":"2026-12-02T00:00:00Z"}');
      }
      return entries;
    }
    const isAscii = (s: string): boolean => { for (let i = 0; i < s.length; i++) if (s.charCodeAt(i) > 0x7f) return false; return true; };
    const lineOf = (output: string): string => { assert.ok(output.endsWith("\n")); return output.slice(0, -1); };
    /** Whether an entry spells the key: literally, or in any form the guard registers. */
    const spells = (entry: string, key: string): boolean => entry.includes(key) || makeProviderRawCheck(providerKeyForms(key))(entry);

    /** A record whose first byte of E sits at index 16383 of an unguarded line: a cut every 16 KiB falls between the two bytes of E. */
    const record = (pad: number): Record<string, unknown> => ({ pad: "A".repeat(pad), v: E + REST });
    const padToBoundary = (): number => {
      const first = lineOf(capture(() => createLogger("info").info("x", record(0))));
      return 16383 - Buffer.from(first).indexOf(Buffer.from([0xc3, 0xa9]));
    };

    it("control: the unguarded line is cut inside E, and for each suffix of `ufffd` an entry spells the key the shape rule accepts", () => {
      const pad = padToBoundary();
      const line = lineOf(capture(() => createLogger("info").info("x", record(pad))));
      assert.equal(Buffer.from(line).indexOf(Buffer.from([0xc3, 0xa9])), 16383, "the cut falls between the two bytes of E");
      const entries = dockerEntries(line);
      for (const suffix of SUFFIXES) {
        const key = suffix + REST;
        assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
        assert.equal(line.includes(key), false, "control: the line holds no key");
        assert.equal(entries.some((entry) => entry.includes(key)), true, `an entry spells the key that begins with ${suffix}`);
      }
    });

    it("a guarded line is written whole, ASCII-only, and no docker entry of it spells the key, for each suffix of `ufffd`", () => {
      const pad = padToBoundary();
      for (const suffix of SUFFIXES) {
        const key = suffix + REST;
        const { log, refusals } = guardedLogger(providerKeyForms(key));
        const line = lineOf(capture(() => log.info("x", record(pad))));
        assert.equal(isAscii(line), true, "the written line has no multibyte character to cut");
        assert.ok(Buffer.byteLength(line) > 16 * 1024, "the line is long enough for docker to cut it");
        const entries = dockerEntries(line);
        assert.ok(entries.length >= 2, "docker stores it as more than one entry");
        assert.equal(entries.some((entry) => spells(entry, key)), false, `no entry spells the key that begins with ${suffix}`);
        const parsed = JSON.parse(line) as Record<string, unknown>;
        assert.equal(parsed["v"], E + REST, "the record is written whole, with the same decoded value");
        assert.equal(refusals.count, 0);
      }
    });

    it("the checks read the ASCII line that is written: a key that begins in the escape written for E is withheld", () => {
      const key = "u00e9" + REST;
      assert.equal(providerKeyShapeRefusal(key), undefined, "control: the key-shape rule accepts the key");
      assert.equal(capture(() => createLogger("info").info("x", { v: E + REST })).includes(key), false, "control: the unguarded line does not spell it");
      const { log, refusals } = guardedLogger(providerKeyForms(key));
      const out = capture(() => log.info("x", { v: E + REST }));
      withheldRecord(out);
      assert.equal(out.includes(REST), false, "nothing of the record is written");
      assert.equal(refusals.count, 1);
    });

    // Both lines below are written out in full: one member name and the values are each non-ASCII, a surrogate pair and a lone
    // surrogate, U+2028 and U+2029, and the two units at the edge (U+007F stays, U+0080 is escaped).
    const fields = { ts: "T", name: E, [E]: 1, pair: PAIR, lone: String.fromCharCode(0xd800), sep: LS + PS, edge: DEL + C80 };
    const asciiLine = '{"ts":"T","level":"info","msg":"x","name":"\\u00e9","\\u00e9":1,"pair":"\\ud83d\\ude00","lone":"\\ud800","sep":"\\u2028\\u2029","edge":"'
      + DEL + '\\u0080"}';
    const rawLine = '{"ts":"T","level":"info","msg":"x","name":"' + E + '","' + E + '":1,"pair":"' + PAIR + '","lone":"\\ud800","sep":"' + LS + PS
      + '","edge":"' + DEL + C80 + '"}';

    it("the guarded line has every code unit past U+007F as a lower-case backslash-u escape and nothing else changed", () => {
      const out = capture(() => guardedLogger().log.info("x", fields));
      assert.equal(lineOf(out), asciiLine);
      assert.equal(isAscii(lineOf(out)), true);
    });

    it("an unguarded logger still writes the raw non-ASCII characters", () => {
      const out = capture(() => createLogger("info").info("x", fields));
      assert.equal(lineOf(out), rawLine);
    });

    it("the ASCII line decodes to the same values as the raw one", () => {
      assert.deepEqual(JSON.parse(asciiLine), JSON.parse(rawLine));
      const guarded = JSON.parse(lineOf(capture(() => guardedLogger().log.info("x", fields)))) as Record<string, unknown>;
      const unguarded = JSON.parse(lineOf(capture(() => createLogger("info").info("x", fields)))) as Record<string, unknown>;
      assert.deepEqual(guarded, unguarded);
      assert.equal(guarded["pair"], PAIR);
      assert.equal(guarded[E], 1);
    });
  });

  // PRD #4322 D33, the registry scrubs twice. asciiOnly writes the text of an escape (a backslash, a u, four hex digits) where a
  // character stood, after the registry's first scrub, so the text it writes can complete a registered secret that starts with
  // lower-case hex digits (the last digits of the escape, then the text after it), or hold a registered secret whole. The first scrub
  // stays before asciiOnly so a registered secret that holds a non-ASCII character still matches.
  describe("the registry scrubs the line again after it is written ASCII-only", () => {
    const HEX_SECRET = ["4e2d9c1f77abe0d4", "run", "env", "value"].join("-");
    const registered = (secret: string): Logger => {
      const root = createLogger("debug");
      root.addSecret(secret);
      return root;
    };
    /** A character past U+007F whose escape ends in the first `k` characters of HEX_SECRET (padded on the left with f). */
    const lead = (k: number): string => String.fromCharCode(parseInt(HEX_SECRET.slice(0, k).padStart(4, "f"), 16));

    for (const k of [1, 2, 3, 4]) {
      it(`a hex-leading registered secret whose first ${k} character(s) an escape supplies is never written, whole or in part`, () => {
        const value = lead(k) + HEX_SECRET.slice(k);
        const spelled = "\\u" + "f".repeat(4 - k) + HEX_SECRET;
        assert.equal(value.includes(HEX_SECRET), false, "control: the logged value does not hold the secret");
        assert.equal(JSON.parse(`"${spelled}"`), value, "control: the escape text the ASCII line holds decodes to the logged value");
        assert.equal(spelled.includes(HEX_SECRET), true, "control: and that text holds the secret");
        const unguarded = capture(() => registered(HEX_SECRET).info("x", { v: value }));
        assert.equal(unguarded.includes(HEX_SECRET), false, "control: the unguarded line holds no secret");
        const { log, refusals } = guardedLogger(FORMS, registered(HEX_SECRET));
        const out = capture(() => log.info("x", { v: value }));
        assert.equal(out.includes(HEX_SECRET), false, "the written line never holds the secret");
        // The second scrub masks the secret inside the escape, which leaves a line that no longer parses: the existing fail-closed path.
        withheldRecord(out);
        assert.equal(refusals.count, 1);
      });
    }

    it("a registered secret that holds an escape whole is masked in the ASCII line, which is then written", () => {
      const secret = ["\\u00e9", "run", "env", "value"].join("-");
      const value = String.fromCharCode(0xe9) + "-run-env-value";
      assert.ok(capture(() => registered(secret).info("x", { v: value })).includes(value), "control: the unguarded line writes the character, unmasked");
      const { log, refusals } = guardedLogger(FORMS, registered(secret));
      const out = capture(() => log.info("x", { v: value }));
      assert.equal(only(out)["v"], MASK);
      assert.equal(out.includes(secret), false);
      assert.equal(refusals.count, 0);
    });

    it("a key the second scrub assembled is withheld and counted: the mask it writes over the escape text, then a suffix, spells the key", () => {
      const secret = "\\" + "u00e9" + "-run-env-value";
      const value = String.fromCharCode(0xe9) + "-run-env-value" + SUFFIX;
      const spelled = "\\" + "u00e9" + "-run-env-value" + SUFFIX;
      assert.equal(JSON.parse(`"${spelled}"`), value, "control: the escape text the ASCII line holds decodes to the logged value");
      assert.equal(registered(secret).redactDiagnostic!(spelled), RECON_KEY, "control: the second scrub of the ASCII line makes the key");
      const unguarded = capture(() => registered(secret).info("x", { v: value }));
      assert.equal(only(unguarded)["v"], value, "control: the unguarded line holds the character, so the first scrub masked nothing");
      // Control: a guard that does not hold the key writes the line the second scrub made, which parses and spells the key.
      const other = guardedLogger(FORMS, registered(secret));
      assert.equal(only(capture(() => other.log.info("x", { v: value })))["v"], RECON_KEY, "control: the line written holds the key");
      assert.equal(other.refusals.count, 0);
      const { log, refusals } = guardedLogger(RECON_FORMS, registered(secret));
      const out = capture(() => log.info("x", { v: value }));
      withheldRecord(out);
      assert.equal(out.includes(RECON_KEY), false, "no written line holds the key");
      assert.equal(out.includes(MASK), false);
      assert.equal(refusals.count, 1);
    });

    it("a record whose second scrub passes the redaction work budget is the fixed budget line, never the ASCII line holding the secret", () => {
      // 140000 U+00E9 are 140000 units in the record and 840000 in the ASCII line. The secret is 100 escapes. The controls below pin
      // the case: the first scrub (the raw characters) passes the budget and the second (the escape text) does not.
      const secret = ("\\" + "u00e9").repeat(100);
      const value = String.fromCharCode(0xe9).repeat(140_000);
      assert.equal(registered(secret).redactDiagnostic!("x-" + secret + "-y"), "x-" + MASK + "-y", "control: a short ASCII line holding the secret is masked");
      assert.equal(registered(secret).redactDiagnostic!(("\\" + "u00e9").repeat(140_000)), REDACTION_WITHHELD, "control: the second scrub of the whole ASCII line passes its budget");
      const unguarded = capture(() => registered(secret).info("x", { v: value }));
      assert.ok(unguarded.length > 140_000 && unguarded.length < 141_000, `control: the first scrub passed its budget and the unguarded line holds the character (length ${unguarded.length})`);
      const { log, refusals } = guardedLogger(FORMS, registered(secret));
      const out = capture(() => log.info("x", { v: value }));
      assert.ok(out.length < 1000, `a short line is written, not the 840000-unit ASCII line (length ${out.length})`);
      assert.equal(out.includes(secret), false, "no written line holds the secret");
      const record = only(out);
      assert.deepEqual(Object.keys(record), ["ts", "level", "msg"], "a fixed line with nothing of the record");
      assert.equal(record["msg"], "log record withheld: redaction work budget exceeded");
      assert.equal(refusals.count, 0, "the budget line is not a key refusal");
    });

    it("a record whose second scrub passes the budget but whose first-scrub line carries the key is the key-withheld line, counted", () => {
      // The same over-budget second scrub as above, with the provider key in another field: the line the first scrub left is still
      // checked, so the record is a key refusal (counted) and not the budget line.
      const secret = ("\\" + "u00e9").repeat(100);
      const value = String.fromCharCode(0xe9).repeat(140_000);
      const { log, refusals } = guardedLogger(FORMS, registered(secret));
      const out = capture(() => log.info("x", { v: value, k: KEY }));
      assert.ok(out.length < 1000, `a short line is written (length ${out.length})`);
      assert.equal(out.includes(KEY), false, "no written line holds the key");
      assert.equal(out.includes(secret), false, "no written line holds the secret");
      withheldRecord(out);
      assert.equal(refusals.count, 1, "a record carrying the key is counted even when the second scrub passes its budget");
    });

    it("a registered secret that holds non-ASCII characters is masked, never written as its escaped spelling (the first scrub is before asciiOnly)", () => {
      const secret = "p" + String.fromCharCode(0xe4) + "ssw" + String.fromCharCode(0xf6) + "rt-geheim-123";
      const escapedSpelling = "p\\u00e4ssw\\u00f6rt-geheim-123";
      assert.ok(capture(() => createLogger("info").info("x", { v: secret })).includes(secret), "control: unregistered, the unguarded line writes the secret");
      const { log, refusals } = guardedLogger(FORMS, registered(secret));
      const out = capture(() => log.info("x", { v: secret, nested: { s: `said ${secret}` } }));
      assert.equal(out.includes(escapedSpelling), false, "the escaped spelling is not written");
      const record = only(out);
      assert.equal(record["v"], MASK);
      assert.deepEqual(record["nested"], { s: `said ${MASK}` });
      assert.equal(refusals.count, 0);
    });
  });

  it("a level below the logger's minimum is dropped before the guard looks at it", () => {
    const refusals = { count: 0 };
    const log = createLogger("error").guarded!({ forms: FORMS, onRefusal: () => { refusals.count++; } });
    assert.equal(capture(() => log.info("x", { leak: KEY })), "");
    assert.equal(refusals.count, 0);
  });
});
