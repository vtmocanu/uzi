import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  CLAUDE_STDOUT_LINE_LIMITS, FRAME_WALK_LIMITS, JsonLineScanner, PAYLOAD_WALK_LIMITS, boundedWalk, scanJsonText,
  verdictScanLimits, type JsonScanOptions, type JsonScanResult, type JsonStringKind, type WalkLimits,
} from "../src/bounded-json.js";
import { MAX_MESSAGE_BYTES } from "../src/batcher.js";
import { validateCodeFindings, validateVerdict } from "../src/codex/cross-check.js";
import { CODE_COVERAGE_LIMITS } from "../src/code-cross-check-coverage.js";

const enc = (text: string): Uint8Array => Buffer.from(text, "utf8");
const NOOP = (): void => {};
const WIDE: JsonScanOptions = { maxDepth: 64, maxNodes: 1 << 20 };

/** Every string token a decode scan visits, in text order. */
function visited(text: string, options: JsonScanOptions = WIDE): Array<[string, JsonStringKind]> {
  const seen: Array<[string, JsonStringKind]> = [];
  const result = scanJsonText(text, { ...options, visit: (s, k) => { seen.push([s, k]); } });
  assert.equal(result, "ok", "scan of " + text.slice(0, 60));
  return seen;
}

/** A deterministic PRNG so a failure reproduces. */
function prng(seed: number): () => number {
  let s = seed >>> 0;
  return () => { s = (Math.imul(s, 1664525) + 1013904223) >>> 0; return s / 2 ** 32; };
}

describe("named limits", () => {
  it("carry the plan's table", () => {
    assert.deepEqual({ ...CLAUDE_STDOUT_LINE_LIMITS }, { maxDepth: 64, maxNodes: 65_536, maxBytes: 4 * 1024 * 1024 });
    assert.deepEqual({ ...FRAME_WALK_LIMITS }, { maxDepth: 16, maxNodes: 4096, maxStringUnits: 256 * 1024 });
    assert.deepEqual({ ...PAYLOAD_WALK_LIMITS }, { maxDepth: 32, maxNodes: 16_384, maxStringUnits: MAX_MESSAGE_BYTES });
    assert.deepEqual(verdictScanLimits(65536), { maxDepth: 16, maxNodes: 8192, maxBytes: 65536, maxStringUnits: 65536 });
  });
});

describe("scanJsonText grammar, differential against JSON.parse", () => {
  const valid = [
    "0", "-0", "12", "-12.5", "1e5", "1E+5", "1.5e-3", "true", "false", "null", '""', '"a"', "[]", "{}", " [ ] ", "\t\r\n{}\n",
    '{"a":1}', '{"a":[1,2,{"b":null}],"c":"d"}', '[[],[[]],{}]', '[1,2,3]', '"\\u00e9\\ud83d\\ude00"', '"\\/\\b\\f\\n\\r\\t\\\\\\""',
    '{"":1}', '{"a":{"a":{"a":1}}}', '[true,false,null,0,-1]', '"\u2028\u2029"', "\"\u00e9\u4e2d\ud83d\ude00\"", "123456789012345678901234567890",
  ];
  const invalid = [
    "", " ", "{", "}", "[", "]", "[1,]", '{"a":1,}', "[,1]", '{,"a":1}', "01", "-", "-a", "1.", ".5", "1e", "1e+", "+1", "1.e5", "0x1",
    "tru", "nul", "fals", "truee", "nulll", "True", "'a'", "{a:1}", "[1 2]", '{"a" 1}', '{"a":}', '{"a"}', '{"a":1 "b":2}', "{1:2}",
    '"\\x"', '"\\u12"', '"\\u12G4"', '"\\u"', '"a\tb"', '"a\nb"', '"a\u0000b"', '"abc', '"', "\ufeff{}", "{}x", "{} {}", "1 2", "[]]", "[1]]",
    "[[1]", '{"a":1}}', "NaN", "Infinity", "undefined", "/*c*/{}", "{}//c", '{"a":1,,"b":2}', '["a":1]', "[1:2]", "-01", "00", "1e1.5",
    // Form feed and vertical tab are not JSON whitespace; 0x1f is the last raw control byte a string refuses.
    "\f{}", "{}\f", "\v{}", "{}\v", '"a\u001fb"', '"\u001f"', '"\u0000"',
  ];
  const accepts = (text: string, options: JsonScanOptions): boolean => scanJsonText(text, options) === "ok";
  const parses = (text: string): boolean => { try { JSON.parse(text); return true; } catch { return false; } };

  for (const [name, options] of [["structural", WIDE], ["decoding", { ...WIDE, visit: NOOP }]] as const) {
    it(`${name}: accepts every valid text JSON.parse accepts`, () => {
      for (const text of valid) {
        assert.ok(parses(text), "corpus control: " + text);
        assert.ok(accepts(text, options), `${name} must accept ${JSON.stringify(text)}`);
      }
    });
    it(`${name}: rejects as syntax every invalid text JSON.parse rejects`, () => {
      for (const text of invalid) {
        assert.ok(!parses(text), "corpus control: " + JSON.stringify(text));
        assert.equal(scanJsonText(text, options), "syntax", `${name} must reject ${JSON.stringify(text)}`);
      }
    });
    it(`${name}: agrees with JSON.parse on 20000 seeded mutations of the corpus`, () => {
      const rand = prng(0x5eed);
      const alphabet = '{}[]",:\\ -+.0123456789eEtrufalsn/ux\n\t\f\v\u001f\u00e9\ud83d\ude00\ud800\u2028';
      let ok = 0;
      for (let n = 0; n < 20000; n++) {
        let text = valid[Math.floor(rand() * valid.length)]!;
        for (let edits = 1 + Math.floor(rand() * 3); edits > 0 && text.length > 0; edits--) {
          const at = Math.floor(rand() * text.length);
          const ch = alphabet[Math.floor(rand() * alphabet.length)]!;
          const kind = rand();
          text = kind < 0.4 ? text.slice(0, at) + ch + text.slice(at + 1)
            : kind < 0.7 ? text.slice(0, at) + ch + text.slice(at) : text.slice(0, at) + text.slice(at + 1);
        }
        const expected = parses(text);
        if (expected) ok++;
        assert.equal(accepts(text, options), expected, `${name} disagrees with JSON.parse on ${JSON.stringify(text)}`);
      }
      assert.ok(ok > 500 && ok < 19500, "the mutations exercise both outcomes: " + ok);
    });
  }

  it("bytes after the top-level value are syntax, whitespace is not", () => {
    for (const text of ["{}x", "{} 1", "[]\u0000", "1 2", "true false", '"a""b"']) assert.equal(scanJsonText(text, WIDE), "syntax", text);
    for (const text of ["{} ", "{}\n", " \t\r\n{}\r\n\t ", "1 "]) assert.equal(scanJsonText(text, WIDE), "ok", JSON.stringify(text));
  });

  it("every control byte below 0x20 is refused inside a string, and outside one unless it is JSON whitespace, in the structural and the decoding scan", () => {
    // Structural: a JsonLineScanner with the Claude stdout limits (no string is decoded). Decoding: scanJsonText,
    // once through the visitor and once through the string budget. Each is the grammar JSON.parse has.
    const scans: Array<[string, (text: string) => JsonScanResult]> = [
      ["structural", (text) => {
        const scanner = new JsonLineScanner({ ...CLAUDE_STDOUT_LINE_LIMITS });
        const pushed = scanner.push(enc(text));
        return pushed === "ok" ? scanner.finish() : pushed;
      }],
      ["decoding (visit)", (text) => scanJsonText(text, { ...WIDE, visit: NOOP })],
      ["decoding (string budget)", (text) => scanJsonText(text, { ...WIDE, maxStringUnits: 1024 })],
    ];
    for (let byte = 0; byte < 0x20; byte++) {
      const ch = String.fromCharCode(byte);
      const whitespace = byte === 0x09 || byte === 0x0a || byte === 0x0d;
      for (const [name, scan] of scans) {
        const label = `${name}, byte 0x${byte.toString(16).padStart(2, "0")}`;
        assert.equal(scan(`"a${ch}b"`), "syntax", `${label} inside a string`);
        assert.equal(scan(`{"a${ch}b":1}`), "syntax", `${label} inside a member name`);
        for (const text of [`${ch}{}`, `{}${ch}`, `[1,${ch}2]`, `{"a":${ch}1}`]) {
          const expected = whitespace ? "ok" : "syntax";
          assert.equal(scan(text), expected, `${label}: ${JSON.stringify(text)}`);
          assert.equal(parses(text), whitespace, `control: JSON.parse agrees on ${JSON.stringify(text)}`);
        }
      }
    }
    // The other side of each boundary: a space is legal in a string and the byte after the last control byte too.
    for (const [name, scan] of scans) {
      assert.equal(scan('"a b"'), "ok", name + ": 0x20 inside a string");
      assert.equal(scan('"a!b"'), "ok", name + ": 0x21 inside a string");
    }
  });
});

describe("scanJsonText visitor decodes exactly as JSON.parse", () => {
  /** Every spelling of `s` as a JSON string literal the tokenizer must decode to `s`. */
  function spellings(s: string, rand: () => number): string[] {
    const hex = (c: number, upper: boolean): string => {
      const h = c.toString(16).padStart(4, "0");
      return "\\u" + (upper ? h.toUpperCase() : h);
    };
    const allEscaped = (mode: "lower" | "upper" | "mixed"): string => [...Array(s.length).keys()]
      .map((i) => hex(s.charCodeAt(i), mode === "upper" ? true : mode === "lower" ? false : rand() < 0.5)).join("");
    return [
      JSON.stringify(s),
      '"' + [...s].map((c) => (c.charCodeAt(0) < 0x20 || c === '"' || c === "\\" ? hex(c.charCodeAt(0), false) : c)).join("") + '"',
      '"' + allEscaped("lower") + '"', '"' + allEscaped("upper") + '"', '"' + allEscaped("mixed") + '"',
      JSON.stringify(s).replaceAll("/", "\\/"),
      '"' + [...Array(s.length).keys()].map((i) => (rand() < 0.5 ? hex(s.charCodeAt(i), rand() < 0.5)
        : s[i] === '"' ? '\\"' : s[i] === "\\" ? "\\\\" : s.charCodeAt(i) < 0x20 ? hex(s.charCodeAt(i), false) : s[i])).join("") + '"',
    ];
  }
  const corpus = [
    "", "a", "plain text", "a/b/c", '"quoted"', "back\\slash", "tab\tnl\ncr\r\b\f", "\u0000\u001f", "caf\u00e9", "\u4e2d\u6587",
    "\ud83d\ude00", "pair \ud83d\ude00 inside", "lone high \ud800 end", "lone low \udc00 end", "low then high \udc00\ud800",
    "high at end \ud83d", "\ud83d\ud83d\ude00", "\u2028\u2029", "\u007f\u0080\u07ff\u0800\uffff", "gw/fixture/key-9f3a1c7e",
  ];

  it("a value is visited as the JSON.parse'd string, in every spelling", () => {
    const rand = prng(11);
    for (const s of corpus) for (const literal of spellings(s, rand)) {
      const text = `[${literal}]`;
      assert.equal(JSON.parse(text)[0], s, "spelling control: " + literal);
      assert.deepEqual(visited(text), [[s, "value"]], literal);
    }
  });

  it("a member name is visited as the JSON.parse'd key, in every spelling, before its value", () => {
    const rand = prng(12);
    for (const s of corpus) for (const literal of spellings(s, rand)) {
      const text = `{${literal}:${spellings("v:" + s, rand)[2]}}`;
      assert.deepEqual(Object.keys(JSON.parse(text)), [s], "spelling control: " + literal);
      assert.deepEqual(visited(text), [[s, "name"], ["v:" + s, "value"]], literal);
    }
  });

  it("matches JSON.parse over 5000 random documents of tricky units", () => {
    const rand = prng(99);
    const units = ['a', 'Z', '/', '"', '\\', '\n', '\u0000', '\u00e9', '\u4e2d', '\ud83d\ude00', '\ud800', '\udc00', ' ', '-', '\u2028'];
    const randomString = (): string => Array.from({ length: Math.floor(rand() * 8) }, () => units[Math.floor(rand() * units.length)]!).join("");
    const literal = (s: string): string => spellings(s, rand)[Math.floor(rand() * 7)]!;
    for (let n = 0; n < 5000; n++) {
      // Distinct non-numeric member names, so JSON.parse's insertion order is the text order.
      const names = new Set<string>();
      while (names.size < 1 + Math.floor(rand() * 3)) names.add("k" + randomString());
      const values = [...names].map(() => randomString());
      const members = [...names].map((name, i) => `${literal(name)}:[${literal(values[i]!)},${literal("w" + values[i])}]`);
      const text = `{${members.join(",")}}`;
      const parsed = JSON.parse(text) as Record<string, string[]>;
      const expected: Array<[string, JsonStringKind]> = [];
      for (const [key, list] of Object.entries(parsed)) { expected.push([key, "name"]); for (const v of list) expected.push([v, "value"]); }
      assert.deepEqual(visited(text), expected, text);
    }
  });

  it("decodes a raw (unescaped) lone surrogate of the input text exactly", () => {
    for (const s of ["\ud800", "\udc00", "a\ud83d", "\udc00\ud83d", "\ud83d\ude00\ud800"]) {
      assert.deepEqual(visited(`{"k${s}":"${s}"}`), [["k" + s, "name"], [s, "value"]]);
    }
  });

  it("numbers, literals and structure are not visited", () => {
    assert.deepEqual(visited('{"a":[1,true,null,"b",{"c":-2.5e3}],"d":false}'),
      [["a", "name"], ["b", "value"], ["c", "name"], ["d", "name"]]);
  });

  it("a throwing visitor aborts the scan and its exception propagates unchanged", () => {
    class Stop extends Error {}
    const seen: string[] = [];
    assert.throws(() => scanJsonText('{"a":"x","b":"y","c":"z"}', { ...WIDE, visit: (s) => { seen.push(s); if (s === "y") throw new Stop(); } }), Stop);
    assert.deepEqual(seen, ["a", "x", "b", "y"]);
  });
});

describe("scanJsonText duplicate members", () => {
  const dedupe = { ...WIDE, dedupeMembers: true } as const;
  it("a repeated plain name is duplicate_member; without dedupeMembers it is ok", () => {
    assert.equal(scanJsonText('{"a":1,"a":2}', dedupe), "duplicate_member");
    assert.equal(scanJsonText('{"a":1,"a":2}', WIDE), "ok");
  });
  it("a name with one letter written as a \\u escape collides with the plain name, whatever the hex case", () => {
    for (const [first, second] of [['"a"', '"\\u0061"'], ['"ab"', '"a\\u0062"'], ['"ab"', '"\\u0061b"'], ['"AB"', '"\\u0041\\u0042"'], ['"\\u0061"', '"a"']] as const) {
      assert.equal(scanJsonText(`{${first}:1,${second}:2}`, dedupe), "duplicate_member", second);
    }
    assert.equal(scanJsonText('{"\\u00e9":1,"\\u00E9":2}', dedupe), "duplicate_member", "mixed-case hex");
    assert.equal(scanJsonText('{"\u00e9":1,"\\u00e9":2}', dedupe), "duplicate_member", "literal and escaped");
    assert.equal(scanJsonText('{"\\ud83d\\ude00":1,"\ud83d\ude00":2}', dedupe), "duplicate_member", "surrogate pair");
    assert.equal(scanJsonText('{"a\\/b":1,"a/b":2}', dedupe), "duplicate_member", "escaped solidus");
    assert.equal(scanJsonText('{"__proto__":1,"__proto__":2}', dedupe), "duplicate_member");
  });
  it("distinct decoded names, and a name against a value of the same text, are not duplicates", () => {
    assert.equal(scanJsonText('{"a":1,"b":2,"A":3,"a ":4,"\\u0061\\u0062":5}', dedupe), "ok");
    assert.equal(scanJsonText('{"a":"a","b":"a"}', dedupe), "ok");
    assert.equal(scanJsonText('{"\\ud800":1,"\\udc00":2}', dedupe), "ok", "lone surrogates differ");
  });
  it("every object keeps its own set: siblings and parents never collide", () => {
    assert.equal(scanJsonText('{"a":{"a":1},"b":{"a":2}}', dedupe), "ok");
    assert.equal(scanJsonText('[{"a":1},{"a":2},{"a":3}]', dedupe), "ok");
    assert.equal(scanJsonText('{"a":{"b":1,"b":2}}', dedupe), "duplicate_member");
    assert.equal(scanJsonText('{"x":[{"a":1,"\\u0061":2}]}', dedupe), "duplicate_member", "nested in an array");
    assert.equal(scanJsonText('{"a":{"b":1},"a":{"b":2}}', dedupe), "duplicate_member", "the parent repeats");
    assert.equal(scanJsonText('{"a":{"a":{"a":{}}}}', dedupe), "ok");
  });
  it("is the first violation in text order that is reported", () => {
    assert.equal(scanJsonText('{"a":1,"a":2,"b":[[[[', { ...dedupe, maxDepth: 2 }), "duplicate_member");
    assert.equal(scanJsonText('{"b":[[[[,"a":1,"a":2}', { ...dedupe, maxDepth: 2 }), "over_bound");
    assert.equal(scanJsonText('{"a":1,"a" 2}', dedupe), "duplicate_member", "the repeat is seen when its name ends");
  });
});

describe("scanJsonText limits", () => {
  const scan = (text: string, limits: Partial<JsonScanOptions>): { result: JsonScanResult; reason: string | undefined } => {
    const scanner = new JsonLineScanner({ maxDepth: 1000, maxNodes: 1e6, ...limits });
    const result = scanner.push(enc(text));
    return { result: result === "ok" ? scanner.finish() : result, reason: scanner.overBound };
  };

  it("depth: maxDepth containers deep is ok, one more is over_bound", () => {
    assert.deepEqual(scan("[[[1]]]", { maxDepth: 3 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan("[[[[1]]]]", { maxDepth: 3 }), { result: "over_bound", reason: "depth" });
    assert.deepEqual(scan('{"a":{"b":{"c":1}}}', { maxDepth: 3 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan('{"a":[{"b":[1]}]}', { maxDepth: 3 }), { result: "over_bound", reason: "depth" });
    assert.deepEqual(scan("1", { maxDepth: 0 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan("[]", { maxDepth: 0 }), { result: "over_bound", reason: "depth" });
    // A sequence of siblings is not depth.
    assert.deepEqual(scan("[[1],[2],[3],[4]]", { maxDepth: 2 }), { result: "ok", reason: undefined });
  });
  it("nodes: every value counts, a member name does not", () => {
    assert.deepEqual(scan("[1,2,3]", { maxNodes: 4 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan("[1,2,3]", { maxNodes: 3 }), { result: "over_bound", reason: "nodes" });
    assert.deepEqual(scan('{"a":1,"b":2}', { maxNodes: 3 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan('{"a":1,"b":2}', { maxNodes: 2 }), { result: "over_bound", reason: "nodes" });
    assert.deepEqual(scan("[[],{},null,true,false,0,\"\"]", { maxNodes: 8 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan("[[],{},null,true,false,0,\"\"]", { maxNodes: 7 }), { result: "over_bound", reason: "nodes" });
  });
  it("string units: decoded UTF-16 units over names and values together", () => {
    assert.deepEqual(scan('"abcde"', { maxStringUnits: 5 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan('"abcdef"', { maxStringUnits: 5 }), { result: "over_bound", reason: "string" });
    assert.deepEqual(scan('{"abc":"de"}', { maxStringUnits: 5 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan('{"abc":"def"}', { maxStringUnits: 5 }), { result: "over_bound", reason: "string" });
    assert.deepEqual(scan('"\u00e9\u4e2d"', { maxStringUnits: 2 }), { result: "ok", reason: undefined }, "bytes are not units");
    assert.deepEqual(scan('"\ud83d\ude00"', { maxStringUnits: 2 }), { result: "ok", reason: undefined }, "a 4-byte character is 2 units");
    assert.deepEqual(scan('"\ud83d\ude00"', { maxStringUnits: 1 }), { result: "over_bound", reason: "string" });
    assert.deepEqual(scan('"\\ud83d\\ude00\\n"', { maxStringUnits: 3 }), { result: "ok", reason: undefined }, "escapes decode to units");
    assert.deepEqual(scan('"\\ud83d\\ude00\\n"', { maxStringUnits: 2 }), { result: "over_bound", reason: "string" });
  });
  it("bytes: a text of exactly maxBytes is ok, one byte more is over_bound after maxBytes were examined", () => {
    const scanner = new JsonLineScanner({ maxDepth: 4, maxNodes: 100, maxBytes: 10 });
    assert.equal(scanner.push(enc('[1,2,3,4,5]')), "over_bound");
    assert.equal(scanner.overBound, "bytes");
    assert.equal(scanner.bytesExamined, 10);
    assert.deepEqual(scan('[1,2,3,4]', { maxBytes: 9 }), { result: "ok", reason: undefined });
    assert.deepEqual(scan('[1,2,3,4]', { maxBytes: 8 }), { result: "over_bound", reason: "bytes" });
  });
  it("a violation that precedes the cap is the one reported", () => {
    assert.deepEqual(scan('[x]  ', { maxBytes: 3 }), { result: "syntax", reason: undefined });
  });
});

describe("JsonLineScanner", () => {
  const options = (extra: Partial<JsonScanOptions> = {}): JsonScanOptions => ({ maxDepth: 64, maxNodes: 65_536, ...extra });
  const corpus: string[] = [
    '{"a":1,"b":[true,false,null,{"c":"d\\u00e9\\n"}],"e":-1.5e+3}', '[1,2,3]', '"\u00e9\u4e2d\ud83d\ude00"', "12", "-0.5", "true", "null",
    ' {\n"a" : [ 1 , 2 ] \t}\r\n', '{"a":{"a":1,"a":2}}', "[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[1]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]]",
    '[1,2,', "{", '"abc', "tru", "01", "[1 2]", '{"a":1}x', "", "  ", "1e", "-", '"\\u12',
  ];
  const finalResult = (chunks: Uint8Array[], extra: Partial<JsonScanOptions> = {}): JsonScanResult => {
    const scanner = new JsonLineScanner(options(extra));
    for (const chunk of chunks) {
      const result = scanner.push(chunk);
      if (result !== "ok") return result;
    }
    return scanner.finish();
  };
  const pieces = (bytes: Uint8Array, size: number): Uint8Array[] => {
    const out: Uint8Array[] = [];
    for (let at = 0; at < bytes.length; at += size) out.push(bytes.subarray(at, at + size));
    return out;
  };

  it("1-byte and 7-byte chunks give the result of one push, in structural and decoding modes", () => {
    for (const extra of [{}, { visit: NOOP }, { dedupeMembers: true }, { maxDepth: 5 }, { maxNodes: 4 }]) {
      for (const text of corpus) {
        const bytes = enc(text);
        const whole = finalResult([bytes], extra);
        assert.equal(finalResult(pieces(bytes, 1), extra), whole, `1-byte chunks of ${text.slice(0, 40)} with ${JSON.stringify(extra)}`);
        assert.equal(finalResult(pieces(bytes, 7), extra), whole, `7-byte chunks of ${text.slice(0, 40)} with ${JSON.stringify(extra)}`);
      }
    }
  });

  it("a UTF-8 multibyte sequence split across chunks inside a string decodes whole, names and values", () => {
    const text = '{"k\u00e9\u4e2d\ud83d\ude00":"v\u00e9\u4e2d\ud83d\ude00\\u00e9"}';
    const bytes = enc(text);
    const expected: Array<[string, JsonStringKind]> = [["k\u00e9\u4e2d\ud83d\ude00", "name"], ["v\u00e9\u4e2d\ud83d\ude00\u00e9", "value"]];
    for (let cut = 1; cut < bytes.length; cut++) {
      const seen: Array<[string, JsonStringKind]> = [];
      const scanner = new JsonLineScanner(options({ visit: (s, k) => { seen.push([s, k]); } }));
      assert.equal(scanner.push(bytes.subarray(0, cut)), "ok", "cut " + cut);
      assert.equal(scanner.push(bytes.subarray(cut)), "ok", "cut " + cut);
      assert.equal(scanner.finish(), "ok");
      assert.deepEqual(seen, expected, "cut " + cut);
    }
    // Three pushes, each splitting a different sequence; the 4-byte one in three parts.
    const emoji = enc('"\ud83d\ude00"');
    const seen: string[] = [];
    const scanner = new JsonLineScanner(options({ visit: (s) => { seen.push(s); } }));
    for (const part of [emoji.subarray(0, 2), emoji.subarray(2, 3), emoji.subarray(3, 4), emoji.subarray(4)]) assert.equal(scanner.push(part), "ok");
    assert.equal(scanner.finish(), "ok");
    assert.deepEqual(seen, ["\ud83d\ude00"]);
  });

  it("decoding mode refuses invalid UTF-8 inside a string; structural mode skips the bytes unexamined", () => {
    const bad = (...bytes: number[]): Uint8Array => Uint8Array.from([0x22, ...bytes, 0x22]);
    for (const bytes of [[0x80], [0xc0, 0x80], [0xc3], [0xe0, 0x80, 0x80], [0xf8, 0x80, 0x80, 0x80], [0xf4, 0x90, 0x80, 0x80], [0xc3, 0x28], [0xff]]) {
      assert.equal(finalResult([bad(...bytes)], { visit: NOOP }), "syntax", JSON.stringify(bytes));
      assert.equal(finalResult([bad(...bytes)]), "ok", "structural: " + JSON.stringify(bytes));
    }
    // Bytes >= 0x80 outside a string are structural errors in both modes.
    for (const extra of [{}, { visit: NOOP }]) {
      assert.equal(finalResult([Uint8Array.from([0xc3, 0xa9])], extra), "syntax");
      assert.equal(finalResult([Uint8Array.from([0x5b, 0xc3, 0xa9, 0x5d])], extra), "syntax");
    }
  });

  it("examines each byte once: bytesExamined equals the bytes pushed, however they are chunked, and survives reset", () => {
    const line = '{"a":[1,2,{"b":"c\\u00e9"}],"d":"\u00e9\u4e2d"}';
    const bytes = enc(line);
    for (const extra of [{}, { visit: NOOP }]) for (const size of [1, 7, bytes.length]) {
      const scanner = new JsonLineScanner(options(extra));
      for (const chunk of pieces(bytes, size)) assert.equal(scanner.push(chunk), "ok");
      assert.equal(scanner.finish(), "ok");
      assert.equal(scanner.bytesExamined, bytes.length, `chunk size ${size}`);
      scanner.reset();
      for (const chunk of pieces(bytes, size)) assert.equal(scanner.push(chunk), "ok");
      assert.equal(scanner.finish(), "ok");
      assert.equal(scanner.bytesExamined, 2 * bytes.length, "the counter is cumulative over resets");
    }
  });

  it("work is linear: bytesExamined equals the input size on a large line, and stops at the violation", () => {
    const big = enc('{"k":"' + "x".repeat(4 * 1024 * 1024 - 20) + '"}');
    const scanner = new JsonLineScanner(options({ ...CLAUDE_STDOUT_LINE_LIMITS }));
    for (let at = 0; at < big.length; at += 65_536) assert.equal(scanner.push(big.subarray(at, at + 65_536)), "ok");
    assert.equal(scanner.finish(), "ok");
    assert.equal(scanner.bytesExamined, big.length);
    // A million opening brackets: refused at the 65th, the rest is never examined.
    const deep = new JsonLineScanner(options({ ...CLAUDE_STDOUT_LINE_LIMITS }));
    assert.equal(deep.push(enc("[".repeat(1_000_000))), "over_bound");
    assert.equal(deep.overBound, "depth");
    assert.equal(deep.bytesExamined, 65);
    // And once failed it examines nothing more.
    assert.equal(deep.push(enc("[".repeat(1000))), "over_bound");
    assert.equal(deep.bytesExamined, 65);
  });

  it("a line of exactly the stdout cap is ok and one more byte is over_bound", () => {
    const cap = CLAUDE_STDOUT_LINE_LIMITS.maxBytes!;
    const exact = enc('"' + "a".repeat(cap - 2) + '"');
    assert.equal(exact.length, cap);
    const ok = new JsonLineScanner(options({ ...CLAUDE_STDOUT_LINE_LIMITS }));
    assert.equal(ok.push(exact), "ok");
    assert.equal(ok.finish(), "ok");
    const over = new JsonLineScanner(options({ ...CLAUDE_STDOUT_LINE_LIMITS }));
    assert.equal(over.push(enc('"' + "a".repeat(cap - 1) + '"')), "over_bound");
    assert.equal(over.overBound, "bytes");
    assert.equal(over.bytesExamined, cap);
  });

  it("finish(): a pending top-level number is ok, a truncated value is not", () => {
    for (const text of ["12", "0", "-0", "1.5", "1e5", "1E-5", "-1.5e+10", "true", "null", '"a"', "[]", " 7 "]) {
      assert.equal(finalResult([enc(text)]), "ok", text);
    }
    for (const text of ["", " ", "-", "1.", "1e", "1e+", "-.", "tru", "nul", "fals", "[1", "[1,", "[", "{", '{"a"', '{"a":', '{"a":1', '{"a":1,',
      '"abc', '"abc\\', '"abc\\u00', "[12", '{"a":12']) {
      assert.equal(finalResult([enc(text)]), "syntax", JSON.stringify(text));
    }
    const scanner = new JsonLineScanner(options());
    scanner.push(enc("12"));
    assert.equal(scanner.finish(), "ok");
    assert.equal(scanner.finish(), "ok", "finish is repeatable");
    assert.equal(scanner.push(enc("3")), "syntax", "a value that finished cannot continue");
  });

  it("a violation is sticky until reset; reset starts a clean line", () => {
    const scanner = new JsonLineScanner(options({ dedupeMembers: true, maxDepth: 2 }));
    assert.equal(scanner.push(enc('{"a":1,"a":2}')), "duplicate_member");
    assert.equal(scanner.push(enc("{}")), "duplicate_member");
    assert.equal(scanner.finish(), "duplicate_member");
    scanner.reset();
    assert.equal(scanner.push(enc('{"a":1,"b":2}')), "ok");
    assert.equal(scanner.finish(), "ok");
    scanner.reset();
    assert.equal(scanner.push(enc("[[[")), "over_bound");
    assert.equal(scanner.overBound, "depth");
    scanner.reset();
    assert.equal(scanner.overBound, undefined);
    assert.equal(scanner.push(enc('{"a":{"a":1}}')), "ok", "a fresh line has fresh member sets");
    assert.equal(scanner.finish(), "ok");
  });

  it("blank: only an empty or space/tab line is blank, so a caller can tell it from an unfinished or failed one", () => {
    const scanner = new JsonLineScanner(options({ ...CLAUDE_STDOUT_LINE_LIMITS }));
    assert.equal(scanner.blank, true, "nothing pushed yet");
    assert.equal(scanner.push(enc("")), "ok");
    assert.equal(scanner.blank, true);
    assert.equal(scanner.push(enc("  ")), "ok");
    assert.equal(scanner.push(enc("\t ")), "ok");
    assert.equal(scanner.blank, true, "blanks across chunks");
    assert.equal(scanner.finish(), "syntax", "blank is the caller's to accept: finish() still reports empty input as no value");
    assert.equal(scanner.blank, false, "a failure is never blank");
    scanner.reset();
    assert.equal(scanner.blank, true, "reset starts a blank line");
    for (const text of ["{", "[", "1", "true", '"', "x", "{}", "12 "]) {
      scanner.reset();
      assert.equal(scanner.push(enc(" " + text)), text === "x" ? "syntax" : "ok");
      assert.equal(scanner.blank, false, `after ${JSON.stringify(text)}`);
    }
    scanner.reset();
    assert.equal(scanner.push(enc("  ")), "syntax", "a non-ASCII space is not a JSON blank");
    assert.equal(scanner.blank, false);
    const over = new JsonLineScanner(options({ ...CLAUDE_STDOUT_LINE_LIMITS }));
    assert.equal(over.push(enc(" ".repeat(CLAUDE_STDOUT_LINE_LIMITS.maxBytes! + 1))), "over_bound");
    assert.equal(over.blank, false, "a blank line over the byte cap is not blank");
  });

  it("reset after a visitor threw leaves no stale string or object state", () => {
    const scanner = new JsonLineScanner(options({ dedupeMembers: true, visit: (s) => { if (s === "boom") throw new Error("stop"); } }));
    assert.throws(() => scanner.push(enc('{"a":1,"x":"boom"}')), /stop/);
    scanner.reset();
    assert.equal(scanner.push(enc('{"a":1,"x":"fine"}')), "ok");
    assert.equal(scanner.finish(), "ok");
  });
});

describe("boundedWalk", () => {
  const limits = (extra: Partial<WalkLimits> = {}): WalkLimits => ({ maxDepth: 8, maxNodes: 64, maxStringUnits: 256, ...extra });
  const nodesOf = (value: unknown, extra: Partial<WalkLimits> = {}) => {
    const r = boundedWalk(value, limits(extra));
    assert.ok(r.ok, JSON.stringify(r));
    return r.nodes;
  };
  const reasonOf = (value: unknown, extra: Partial<WalkLimits> = {}) => {
    const r = boundedWalk(value, limits(extra));
    assert.ok(!r.ok, "expected a refusal");
    return r.reason;
  };

  it("counts every value of a JSON-shaped tree once and every string unit by length", () => {
    // 8 values (two objects, an array, 1, true, null, "xyz", "e"); units: keys a b c d (4) + "xyz" + "e".
    assert.deepEqual(boundedWalk({ a: 1, b: [true, null, "xyz"], c: { d: "e" } }, limits()), { ok: true, nodes: 8, stringUnits: 8 });
    assert.equal(nodesOf(1), 1);
    assert.equal(nodesOf(null), 1);
    assert.equal(nodesOf("a"), 1);
    assert.equal(nodesOf([]), 1);
    assert.equal(nodesOf({}), 1);
  });
  it("depth: checked as a container is pushed", () => {
    assert.equal(nodesOf([[[1]]], { maxDepth: 3 }), 4);
    assert.equal(reasonOf([[[[1]]]], { maxDepth: 3 }), "depth");
    assert.equal(reasonOf({ a: { b: { c: {} } } }, { maxDepth: 3 }), "depth");
    assert.equal(nodesOf([[1], [2], [3]], { maxDepth: 2 }), 7);
    const cycle: Record<string, unknown> = {};
    cycle.self = cycle;
    assert.equal(reasonOf(cycle, { maxDepth: 5 }), "depth", "a cycle is a depth overrun, not a hang");
  });
  it("nodes: stops at the budget", () => {
    assert.equal(nodesOf([1, 2, 3], { maxNodes: 4 }), 4);
    assert.equal(reasonOf([1, 2, 3], { maxNodes: 3 }), "nodes");
    assert.equal(reasonOf({ a: 1, b: 2, c: 3 }, { maxNodes: 3 }), "nodes");
  });
  it("strings are charged by length, names included, without reading a character", () => {
    assert.equal(nodesOf("x".repeat(256)), 1);
    assert.equal(reasonOf("x".repeat(257)), "string");
    assert.equal(reasonOf(["x".repeat(200), "y".repeat(100)]), "string");
    assert.equal(reasonOf({ ["k".repeat(300)]: 1 }), "string");
    assert.equal(reasonOf({ [("k").repeat(100)]: "v".repeat(100), [("m").repeat(100)]: "v".repeat(100) }), "string");
  });
  it("an over-length array is refused before ANY element is read (Proxy and getter instrumentation)", () => {
    const reads: string[] = [];
    const billion: number[] = [];
    billion.length = 2 ** 31;
    const sparse = new Proxy(billion, { get(target, prop, receiver) { reads.push(String(prop)); return Reflect.get(target, prop, receiver) as unknown; } });
    assert.equal(boundedWalk(sparse, limits({ maxNodes: 64 })).ok, false);
    assert.ok(reads.includes("length"), "the length was read");
    assert.deepEqual(reads.filter((k) => /^\d+$/.test(k)), [], "no element was read: " + reads.join(","));
    let getterReads = 0;
    const withGetters = Array.from({ length: 1000 }, () => 0);
    for (let i = 0; i < 1000; i++) Object.defineProperty(withGetters, i, { enumerable: true, get() { getterReads++; return i; } });
    assert.equal(reasonOf(withGetters, { maxNodes: 100 }), "nodes");
    assert.equal(getterReads, 0);
    // Within the budget the elements are read, each once.
    const fits = Array.from({ length: 5 }, () => 0);
    let fitReads = 0;
    for (let i = 0; i < 5; i++) Object.defineProperty(fits, i, { enumerable: true, get() { fitReads++; return i; } });
    assert.equal(nodesOf(fits), 6);
    assert.equal(fitReads, 5);
  });
  it("an object is read only up to the budget", () => {
    let reads = 0;
    const wide: Record<string, number> = {};
    for (let i = 0; i < 1000; i++) Object.defineProperty(wide, "k" + i, { enumerable: true, get() { reads++; return i; } });
    assert.equal(reasonOf(wide, { maxNodes: 10 }), "nodes");
    assert.ok(reads <= 10, "reads " + reads);
  });
  it("an undefined property is an omission; an undefined element or a hole counts as null", () => {
    assert.equal(nodesOf({ a: 1, b: undefined, c: undefined }), 2);
    assert.equal(nodesOf({ b: undefined }), 1);
    assert.equal(nodesOf([1, undefined, 3]), 4);
    const holes: number[] = [];
    holes.length = 3;
    assert.equal(nodesOf(holes), 4, "three holes");
    const holey: number[] = [];
    holey[0] = 1;
    holey[2] = 3;
    assert.equal(nodesOf(holey), 4, "a hole between two elements");
    assert.equal(nodesOf(undefined), 1, "a top-level undefined is a null");
    // Omitted members do not spend the node budget, but they are bounded too.
    assert.equal(nodesOf({ a: 1, b: undefined, c: undefined }, { maxNodes: 3 }), 2);
    const manyOmitted: Record<string, undefined> = {};
    for (let i = 0; i < 50; i++) manyOmitted["k" + i] = undefined;
    assert.equal(reasonOf(manyOmitted, { maxNodes: 10 }), "nodes");
  });
  it("only own enumerable string-keyed members are walked", () => {
    const inherited = Object.create({ hidden: 1 }) as Record<string, unknown>;
    assert.equal(boundedWalk(inherited, limits()).ok, false, "a prototype that is not Object.prototype is not plain");
    const plain: Record<string | symbol, unknown> = { a: 1 };
    plain[Symbol("s")] = 2;
    Object.defineProperty(plain, "hidden", { value: 3, enumerable: false });
    assert.equal(nodesOf(plain), 2);
    assert.equal(nodesOf(Object.assign(Object.create(null) as object, { a: 1, b: "x" })), 3, "a null-prototype record is plain");
    assert.equal(nodesOf(Object.assign([1, 2], { extra: 3 })), 3, "array extras are not elements");
  });
  it("refuses functions, symbols, bigints and non-plain prototypes wherever they sit", () => {
    class Box { x = 1; }
    class Sub extends Array {}
    for (const bad of [() => 1, Symbol("s"), 10n, new Date(0), new Map(), new Set(), new Box(), new Sub(), /re/, new Uint8Array(1), new Error("e"),
      Object.create({}) as object, Object.create(Array.prototype) as object, new Number(1), new String("s"), Promise.resolve(1)]) {
      assert.equal(reasonOf(bad), "unsupported", String(typeof bad));
      assert.equal(reasonOf({ a: [{ b: bad }] }), "unsupported", "nested " + String(typeof bad));
      assert.equal(reasonOf([bad]), "unsupported", "array element " + String(typeof bad));
    }
  });
  it("accepts NaN, Infinity and plain null/boolean leaves as one node each", () => {
    assert.equal(nodesOf([NaN, Infinity, -0, false, null]), 6);
  });
});

describe("the limits fit realistic traffic", () => {
  const names = (prefix: string, n: number): string[] => Array.from({ length: n }, (_, i) => `${prefix}${i}_${"abcdefghij".repeat(2)}`);
  const text = (frame: unknown): Uint8Array => enc(JSON.stringify(frame));
  const stdoutFits = (frame: unknown): void => {
    const scanner = new JsonLineScanner({ ...CLAUDE_STDOUT_LINE_LIMITS });
    assert.equal(scanner.push(text(frame)), "ok");
    assert.equal(scanner.finish(), "ok");
  };
  const usage = { input_tokens: 1234, cache_creation_input_tokens: 99, cache_read_input_tokens: 5000, output_tokens: 321,
    server_tool_use: { web_search_requests: 0, web_fetch_requests: 0 }, service_tier: "standard",
    cache_creation: { ephemeral_1h_input_tokens: 0, ephemeral_5m_input_tokens: 99 } };

  it("a large init frame passes the stdout scan and the usage-and-error walk", () => {
    const init = {
      type: "system", subtype: "init", cwd: "/data/runner/github.com+owner+repo/issue-1.attempt-20260101T000000Z-g1-0123456789abcdef",
      session_id: "01234567-89ab-cdef-0123-456789abcdef", model: "claude-sonnet-5-5", permissionMode: "bypassPermissions",
      apiKeySource: "none", claude_code_version: "2.1.200", output_style: "default", uuid: "01234567-89ab-cdef-0123-456789abcdef",
      tools: [...names("Tool", 40), ...names("mcp__uzi__tool_", 120)],
      mcp_servers: Array.from({ length: 12 }, (_, i) => ({ name: `server-${i}`, status: "connected" })),
      slash_commands: names("command-", 250), agents: names("agent-", 60), skills: names("skill-", 200),
      plugins: Array.from({ length: 10 }, (_, i) => ({ name: `plugin-${i}`, path: `/home/agent/.claude/plugins/plugin-${i}` })),
    };
    stdoutFits(init);
    const walk = boundedWalk(init, FRAME_WALK_LIMITS);
    assert.ok(walk.ok, JSON.stringify(walk));
    assert.ok(walk.nodes < FRAME_WALK_LIMITS.maxNodes / 2, "the init frame leaves headroom: " + walk.nodes);
  });

  it("assistant frames (text, thinking, a large tool_use input) pass the stdout scan", () => {
    const frame = (content: unknown[]) => ({ type: "assistant", uuid: "u", session_id: "s", parent_tool_use_id: null,
      message: { id: "msg_01", type: "message", role: "assistant", model: "claude-sonnet-5-5", content, stop_reason: "tool_use", usage } });
    stdoutFits(frame([{ type: "text", text: "Working on it.\n" + "line\n".repeat(2000) }]));
    stdoutFits(frame([{ type: "thinking", thinking: "t".repeat(200_000), signature: "s".repeat(400) }]));
    stdoutFits(frame([{ type: "tool_use", id: "toolu_1", name: "Edit", input: { file_path: "/a/b.ts", old_string: "o".repeat(300_000), new_string: "n".repeat(300_000) } }]));
    stdoutFits(frame(Array.from({ length: 300 }, (_, i) => ({ type: "tool_use", id: `toolu_${i}`, name: "Read", input: { file_path: `/a/${i}.ts`, offset: 1, limit: 200 } }))));
  });

  it("tool-result frames pass: one 3 MiB result, and a thousand text blocks", () => {
    const frame = (content: unknown) => ({ type: "user", uuid: "u", session_id: "s", parent_tool_use_id: null,
      message: { role: "user", content: [{ type: "tool_result", tool_use_id: "toolu_1", is_error: false, content }] }, tool_use_result: { stdout: "", stderr: "" } });
    stdoutFits(frame("r".repeat(3 * 1024 * 1024)));
    stdoutFits(frame(Array.from({ length: 1000 }, (_, i) => ({ type: "text", text: `block ${i}\n`.repeat(40) }))));
    const tooBig = new JsonLineScanner({ ...CLAUDE_STDOUT_LINE_LIMITS });
    assert.equal(tooBig.push(text(frame("r".repeat(4 * 1024 * 1024)))), "over_bound", "a 4 MiB result does not fit its line");
  });

  it("a result frame passes the stdout scan, and its walk fits once result and structured_output are excluded", () => {
    const verdict = { verdict: "approve", summary: "s".repeat(4000), items: Array.from({ length: 16 }, () => ({ file: "f", severity: "info", summary: "x".repeat(900), rationale: "y".repeat(1000) })) };
    const result = {
      type: "result", subtype: "success", is_error: false, duration_ms: 123456, duration_api_ms: 120000, num_turns: 31,
      result: "final text ".repeat(20_000), session_id: "s", total_cost_usd: 1.234, uuid: "u", stop_reason: "end_turn",
      usage, structured_output: verdict,
      modelUsage: Object.fromEntries(["claude-sonnet-5-5", "claude-haiku-4-5", "claude-opus-5"].map((m) => [m, { inputTokens: 1, outputTokens: 2,
        cacheReadInputTokens: 3, cacheCreationInputTokens: 4, webSearchRequests: 0, costUSD: 0.5, contextWindow: 200000, maxOutputTokens: 64000 }])),
      permission_denials: Array.from({ length: 40 }, (_, i) => ({ tool_name: "Bash", tool_use_id: `toolu_${i}`, tool_input: { command: "ls -la", description: "list" } })),
      errors: [],
    };
    stdoutFits(result);
    const { result: _r, structured_output: _s, ...rest } = result;
    const walk = boundedWalk(rest, FRAME_WALK_LIMITS);
    assert.ok(walk.ok, JSON.stringify(walk));
  });

  it("the largest legitimate plan verdict fits the verdict scan, and the validator accepts it", () => {
    // Caps of validateVerdict: summary 4096 bytes, 20 items, 2048 bytes serialized each, 32 KiB in all.
    const base = { file: "f".repeat(100), severity: "error", summary: "s", rationale: "" };
    const item = { ...base, rationale: "r".repeat(2048 - Buffer.byteLength(JSON.stringify(base))) };
    assert.equal(Buffer.byteLength(JSON.stringify(item)), 2048);
    const verdict = { verdict: "revise", summary: "s".repeat(4096), items: Array.from({ length: 16 }, () => item) };
    const body = JSON.stringify(verdict);
    validateVerdict(body);
    const result = scanJsonText(body, { ...verdictScanLimits(64 * 1024), dedupeMembers: true, visit: NOOP });
    assert.equal(result, "ok");
    assert.ok(Buffer.byteLength(body) <= 64 * 1024);
    // 20 small items (the item cap) fit too.
    const many = JSON.stringify({ verdict: "approve", summary: "ok", items: Array.from({ length: 20 }, () => ({ file: "f", severity: "info", summary: "s", rationale: "r" })) });
    validateVerdict(many);
    assert.equal(scanJsonText(many, { ...verdictScanLimits(64 * 1024), dedupeMembers: true, visit: NOOP }), "ok");
  });

  it("the largest legitimate code verdict fits the verdict scan, and the validator accepts it", () => {
    const base = { id: "F", severity: "major", path: "p".repeat(200), line: 12, title: "t", detail: "" };
    const finding = (i: number) => { const f = { ...base, id: `F${i}` }; return { ...f, detail: "d".repeat(2048 - Buffer.byteLength(JSON.stringify(f))) }; };
    const findings = Array.from({ length: 15 }, (_, i) => finding(i)); // 15 x 2 KiB under the 32 KiB array cap
    const coverage = Array.from({ length: 128 }, (_, i) => ({ path: `src/dir/file-${i}.ts`, status: "examined", reason: "r".repeat(100) }));
    const body = JSON.stringify({ findings, coverage });
    assert.ok(Buffer.byteLength(body) <= CODE_COVERAGE_LIMITS.verdictBytes);
    validateCodeFindings(body);
    const result = scanJsonText(body, { ...verdictScanLimits(CODE_COVERAGE_LIMITS.verdictBytes), dedupeMembers: true, visit: NOOP });
    assert.equal(result, "ok");
    // The same text with 4-byte characters stays inside the string-unit budget (units are fewer than bytes).
    const emoji = JSON.stringify({ findings: [{ ...base, detail: "\ud83d\ude00".repeat(400) }] });
    validateCodeFindings(emoji);
    assert.equal(scanJsonText(emoji, { ...verdictScanLimits(CODE_COVERAGE_LIMITS.verdictBytes), dedupeMembers: true, visit: NOOP }), "ok");
  });

  it("the largest deliverable message (900 KiB) fits the payload walk, and one unit over does not", () => {
    const envelope = (message: string) => ({ kind: "assistant", agent: "lead", payload: { type: "assistant", message: { role: "assistant", content: [{ type: "text", text: message }] } } });
    const empty = Buffer.byteLength(JSON.stringify(envelope("")));
    const exact = envelope("x".repeat(MAX_MESSAGE_BYTES - empty));
    assert.equal(Buffer.byteLength(JSON.stringify(exact)), MAX_MESSAGE_BYTES);
    assert.ok(boundedWalk(exact, PAYLOAD_WALK_LIMITS).ok);
    // Multi-byte text is fewer units than bytes: a deliverable message of 3-byte characters fits.
    const wide = envelope("\u4e2d".repeat(Math.floor((MAX_MESSAGE_BYTES - empty) / 3)));
    assert.ok(Buffer.byteLength(JSON.stringify(wide)) <= MAX_MESSAGE_BYTES);
    assert.ok(boundedWalk(wide, PAYLOAD_WALK_LIMITS).ok);
    const over = boundedWalk(envelope("x".repeat(MAX_MESSAGE_BYTES + 1)), PAYLOAD_WALK_LIMITS);
    assert.deepEqual(over, { ok: false, reason: "string" });
  });

  it("a realistic batcher payload (nested tool results, a few hundred blocks) fits the payload walk", () => {
    const payload = { type: "user", message: { role: "user", content: Array.from({ length: 400 }, (_, i) => ({ type: "tool_result", tool_use_id: `t${i}`,
      content: [{ type: "text", text: `result ${i}` }], is_error: false })) }, meta: { a: { b: { c: { d: [1, 2, 3] } } } } };
    const walk = boundedWalk(payload, PAYLOAD_WALK_LIMITS);
    assert.ok(walk.ok, JSON.stringify(walk));
  });
});
