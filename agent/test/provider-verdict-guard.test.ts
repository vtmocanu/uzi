import { describe, it } from "node:test";
import assert from "node:assert/strict";
import {
  goHtmlEscaped, guardProviderVerdictText, makeProviderKeyCheck, makeProviderRawCheck, makeProviderSerializationCheck,
  providerKeyShapeRefusal, type ProviderVerdictGuard,
} from "../src/provider-verdict-guard.js";
import { scanJsonText } from "../src/bounded-json.js";
import { REDACTION_WITHHELD, makeTextRedactor, providerKeyForms } from "../src/redact.js";
import { crossCheckDiagnostic, crossCheckExecutionError } from "../src/cross-check-diagnostic.js";

// The key is assembled at runtime and carries a "/" so its JSON-slash and percent forms differ from the raw one.
const KEY = "gw-" + "k".repeat(20) + "-" + "9f3a1c7e/x";
const FORMS = providerKeyForms(KEY);
const MASK = "***REDACTED***";
const CAP = 64 * 1024;
const escaped = (s: string): string => [...s].map((c) => "\\u" + c.charCodeAt(0).toString(16).padStart(4, "0")).join("");
const PCT = FORMS.find((f) => f.includes("%2F"))!;
const SLASH = FORMS.find((f) => f.includes("\\/"))!;
const guard = (text: string, cap = CAP, forms: readonly string[] = FORMS): ProviderVerdictGuard => guardProviderVerdictText(text, cap, forms);
const refusal = (text: string, cap = CAP, forms: readonly string[] = FORMS): string => {
  const r = guard(text, cap, forms);
  assert.ok(!r.ok, "expected a refusal for " + text.slice(0, 80));
  return r.refusal;
};
const plan = (summary: string, extra = ""): string => `{"verdict":"approve","summary":${summary},"items":[]${extra}}`;

describe("makeProviderKeyCheck", () => {
  const hit = makeProviderKeyCheck(FORMS);
  it("hits every form of the key, alone or inside other text", () => {
    assert.ok(FORMS.length >= 4);
    for (const form of FORMS) {
      assert.equal(hit(form), true, form);
      assert.equal(hit(`before ${form} after`), true, form);
    }
  });
  it("hits a key split by invisible, control or ANSI characters, which a terminal would re-join", () => {
    for (const gap of ["​", "­", "\r", "\b", "‮", "\x1b[0m", "\x1b[38;5;196m", "​​"]) {
      const split = KEY.slice(0, 9) + gap + KEY.slice(9);
      assert.equal(hit(split), true, JSON.stringify(gap));
    }
  });
  it("does not hit ordinary text, a prefix of the key, or a key split by a visible character", () => {
    for (const text of ["", "plain text", KEY.slice(0, 12), "gw-kkkk", "a/b/c.ts:12", KEY.slice(0, 9) + "-" + KEY.slice(9), KEY.slice(0, 9) + " " + KEY.slice(9)]) {
      assert.equal(hit(text), false, JSON.stringify(text));
    }
  });
  it("documented limit: a key split across two string tokens is not seen by a per-string check", () => {
    assert.equal(hit(KEY.slice(0, 11)), false);
    assert.equal(hit(KEY.slice(11)), false);
  });
  it("documented limit: a spelling only a markdown renderer would turn into the key (a backslash escape, a character reference, an emphasis split) is not seen", () => {
    const withUnderscore = "gw_" + "k".repeat(20) + "_9f3a1c7e";
    const underscoreHit = makeProviderKeyCheck(providerKeyForms(withUnderscore));
    assert.equal(underscoreHit(withUnderscore), true, "control: the literal key is a hit");
    for (const rendered of ["gw\\_" + "k".repeat(20) + "_9f3a1c7e", "gw&#95;" + "k".repeat(20) + "_9f3a1c7e", "gw*_*" + "k".repeat(20) + "_9f3a1c7e"]) {
      assert.equal(underscoreHit(rendered), false, JSON.stringify(rendered));
    }
  });
  it("counts a withheld redaction as a hit (the work budget is exceeded: fail closed)", () => {
    const long = "a".repeat(4096);
    const heavy = makeProviderKeyCheck([long]);
    const text = "a".repeat(300_000);
    assert.equal(makeTextRedactor([long])(text), REDACTION_WITHHELD, "control: this input exhausts the redaction budget");
    assert.equal(heavy(text), true);
    assert.equal(heavy("short unrelated text"), false);
    // The marker itself never passes as a clean string.
    assert.equal(hit(REDACTION_WITHHELD), true);
  });
});

describe("guardProviderVerdictText", () => {
  it("a clean verdict is returned as the same text", () => {
    const text = plan('"Anchors checked"');
    assert.deepEqual(guard(text), { ok: true, text });
  });

  it("step 5: a key in a value or a name is returned MASKED, and the masked text still parses", () => {
    const text = plan(`"raw ${KEY} esc ${SLASH} pct ${PCT}"`, `,"n ${KEY}":1`);
    const r = guard(text);
    assert.ok(r.ok);
    assert.equal(r.text, makeTextRedactor([...FORMS])(text));
    assert.ok(r.text.includes(MASK));
    assert.deepEqual(FORMS.filter((f) => r.text.includes(f)), []);
    const parsed = JSON.parse(r.text) as Record<string, unknown>;
    assert.equal(parsed.summary, `raw ${MASK} esc ${MASK} pct ${MASK}`);
    assert.equal(parsed[`n ${MASK}`], 1);
  });

  it("step 1: the byte cap, ahead of every parse", () => {
    assert.equal(refusal("x".repeat(CAP + 1)), "result_cap", "not even JSON, but over the cap first");
    assert.equal(refusal(plan('"' + "é".repeat(CAP / 2) + '"')), "result_cap", "the cap counts bytes, not characters");
    const pad = CAP - Buffer.byteLength(plan('""'));
    const exact = plan('"' + "s".repeat(pad) + '"');
    assert.equal(Buffer.byteLength(exact), CAP);
    assert.ok(guard(exact).ok);
  });

  it("step 2: syntax errors and bytes after the value are invalid_json", () => {
    for (const text of ["", "   ", "{", "[1,]", "{broken", plan('"x"') + " 1", plan('"x"') + "}", "﻿" + plan('"x"'), "```json\n" + plan('"x"') + "\n```"]) {
      assert.equal(refusal(text), "invalid_json", JSON.stringify(text.slice(0, 40)));
    }
  });

  it("step 2: depth and node bounds are result_cap, before any rewrite", () => {
    const deep = (n: number): string => "[".repeat(n) + "]".repeat(n);
    assert.ok(guard(plan('"x"', `,"z":${deep(15)}`)).ok, "16 containers deep (the top object is one) fits");
    assert.equal(refusal(plan('"x"', `,"z":${deep(16)}`)), "result_cap");
    const many = (n: number): string => `[${Array(n).fill("1").join(",")}]`;
    assert.ok(guard(plan('"x"', `,"z":${many(8000)}`)).ok, "8004 values fit");
    assert.equal(refusal(plan('"x"', `,"z":${many(8200)}`)), "result_cap");
  });

  it("step 2: a duplicate member in the ORIGINAL text is invalid_json, spelled plainly or with escapes, at any depth", () => {
    assert.equal(refusal('{"a":1,"a":2}'), "invalid_json");
    assert.equal(refusal('{"a":1,"\\u0061":2}'), "invalid_json");
    assert.equal(refusal('{"x":[{"a":{"b":1,"\\u0062":2}}]}'), "invalid_json");
    assert.ok(guard('{"a":{"b":1},"c":{"b":2}}').ok, "separate objects keep separate name sets");
  });

  it("step 2 runs before the redaction: duplicates that redaction would hide are caught", () => {
    // The plain key as one name and the same key written with escapes as another: decoded they collide.
    const twoSpellings = `{"${KEY}":1,"${escaped(KEY)}":2}`;
    assert.equal(scanJsonText(makeTextRedactor([...FORMS])(twoSpellings), { maxDepth: 4, maxNodes: 8, dedupeMembers: true }), "ok",
      "control: after the mask the two names no longer collide, so a scan of the masked text alone would miss them");
    assert.equal(refusal(twoSpellings), "invalid_json");
    // An earlier duplicate value carrying the escaped key: a last-wins parse would drop it, a first-wins one would keep it.
    assert.equal(refusal(`{"summary":"${escaped(KEY)}","summary":"clean"}`), "invalid_json");
  });

  it("step 3: a redaction that exceeds its work budget is withheld, not delivered", () => {
    const long = "a".repeat(4096);
    const text = `{"findings":[],"coverage":"${"a".repeat(250_000)}"}`;
    assert.equal(refusal(text, 256 * 1024, [long]), "redaction_withheld");
  });

  it("step 4: a key spelled with \\u escapes in a UNIQUE value or name is key_residual, never delivered", () => {
    const esc = escaped(KEY);
    assert.ok(!FORMS.some((f) => esc.includes(f)), "control: raw-text redaction cannot see the escaped spelling");
    assert.equal(refusal(plan(`"${esc}"`)), "key_residual");
    assert.equal(refusal(plan('"x"', `,"${esc}":1`)), "key_residual");
    assert.equal(refusal(plan('"x"', `,"z":[[{"deep":["${esc}"]}]]`)), "key_residual");
    assert.equal(refusal(plan(`"see ${esc} here"`)), "key_residual", "inside longer text");
    assert.equal(refusal(plan(`"${escaped(KEY.slice(0, 8))}${KEY.slice(8)}"`)), "key_residual", "half escaped, half literal");
    assert.equal(refusal(plan(`"${KEY.slice(0, 9)}\\u200b${KEY.slice(9)}"`)), "key_residual", "split by an escaped zero-width space");
    assert.equal(refusal(plan(`"${KEY.slice(0, 9)}\\u001b[0m${KEY.slice(9)}"`)), "key_residual", "split by an escaped ANSI sequence");
  });

  it("step 4 catches a duplicate the mask itself creates, as invalid_json", () => {
    // Raw names differ ("n"+key vs "n"+percent form) but both become "n***REDACTED***".
    const text = plan('"x"', `,"n${KEY}":1,"n${PCT}":2`);
    assert.equal(Object.keys(JSON.parse(text) as object).filter((k) => k.startsWith("n")).length, 2, "control: the original has two distinct names");
    assert.equal(refusal(text), "invalid_json");
  });

  it("the first violation in text order wins", () => {
    const esc = escaped(KEY);
    const collide = `,"n${KEY}":1,"n${PCT}":2`;
    assert.equal(refusal(plan(`"${esc}"`, collide)), "key_residual", "the residual key comes first");
    assert.equal(refusal(plan('"x"', `${collide},"late":"${esc}"`)), "invalid_json", "the collision comes first");
  });

  it("documented limit: a key split across two string tokens, or by visible characters, is delivered", () => {
    assert.ok(guard(plan(`"${KEY.slice(0, 11)}"`, `,"b":"${KEY.slice(11)}"`)).ok);
    assert.ok(guard(plan(`"${KEY.slice(0, 11)} ${KEY.slice(11)}"`)).ok);
  });

  it("with no provider forms the steps still bound and parse-check the text", () => {
    assert.deepEqual(guard(plan('"x"'), CAP, []), { ok: true, text: plan('"x"') });
    assert.equal(refusal("{bad", CAP, []), "invalid_json");
  });
});

/** Every key below is assembled at run time. */
describe("providerKeyShapeRefusal: the key-shape rule (PRD #4322 D38)", () => {
  const BODY = "9f3a1c7e";
  const withChar = (c: string): string => "gw-fixture-key" + c + BODY;
  const ASCII_REFUSED = ['"', "\\", ",", ":", "[", "]", "{", "}"];

  it("(a) length: 15 is refused, 16 and 4096 are accepted, 4097 is refused, and so is the empty key", () => {
    assert.equal(providerKeyShapeRefusal("k".repeat(15)), "length");
    assert.equal(providerKeyShapeRefusal("k".repeat(16)), undefined);
    assert.equal(providerKeyShapeRefusal("k".repeat(4096)), undefined);
    assert.equal(providerKeyShapeRefusal("k".repeat(4097)), "length");
    assert.equal(providerKeyShapeRefusal(""), "length");
  });

  it("(a) characters: a space, DEL, a control character and a character past ASCII are refused; 0x21 and 0x7e are accepted", () => {
    for (const refused of [" ", String.fromCharCode(0x7f), String.fromCharCode(0x1f), String.fromCharCode(0), "\t", "\n", "\r", "é", String.fromCharCode(0x200b), "\u{1f511}"]) {
      assert.equal(providerKeyShapeRefusal(withChar(refused)), "character", JSON.stringify(refused));
    }
    assert.equal(providerKeyShapeRefusal(" " + "k".repeat(16)), "character", "a leading space");
    assert.equal(providerKeyShapeRefusal("k".repeat(16) + " "), "character", "a trailing space");
    assert.equal(providerKeyShapeRefusal(withChar("!")), undefined, "0x21");
    assert.equal(providerKeyShapeRefusal(withChar("~")), undefined, "0x7e");
  });

  it("(a) a value that is not a string is refused: a missing, null, numeric or object credential", () => {
    for (const unusable of [undefined, null, 1234567890123456, {}, ["k".repeat(20)], true]) {
      assert.equal(providerKeyShapeRefusal(unusable), "not_a_string", String(unusable));
    }
  });

  it("(b) each of the eight characters is refused, at the start, in the middle and at the end", () => {
    assert.equal(ASCII_REFUSED.length, 8);
    for (const c of ASCII_REFUSED) {
      for (const key of [c + "k".repeat(16), withChar(c), "k".repeat(16) + c]) {
        assert.equal(providerKeyShapeRefusal(key), "structural_character", JSON.stringify(key));
      }
    }
  });

  it("(b) the other printable punctuation is accepted: the rule names eight characters, not punctuation", () => {
    for (const c of "!#$%&'()*+-./;<=>?@^_`|~") assert.equal(providerKeyShapeRefusal(withChar(c)), undefined, c);
  });

  it("(c) a key of only JSON number characters is refused", () => {
    for (const key of ["1234567890123456", "1.5e+10000000000", "-0000000000000001", "0.00000000000001", "eeeeeeeeeeeeeeee", "+.+.+.+.+.+.+.+.", "1E5555555555555555"]) {
      assert.equal(providerKeyShapeRefusal(key), "number_only", key);
    }
  });

  it("(c) one character outside [0-9.eE+-] makes a digit key acceptable", () => {
    for (const key of ["123456789012345a", "1234567890123456_", "x234567890123456", "1.5e+1000000000f", "0123456789abcdef0123456789abcdef"]) {
      assert.equal(providerKeyShapeRefusal(key), undefined, key);
    }
  });

  it("ordinary keys are accepted: an sk-ant-like key, base64url, a UUID, hex with a letter outside e and E", () => {
    const anthropicLike = ["sk", "ant", "fixture-" + "ab12".repeat(10)].join("-");
    const base64url = "dGhpcy1pcy1hLWJhc2U2NHVybC1rZXk_-Zm9vYmFy";
    const uuid = ["123e4567", "e89b", "12d3", "a456", "426614174000"].join("-");
    const hex = "0123456789abcdef".repeat(2);
    for (const key of [anthropicLike, base64url, uuid, hex, "gw/fixture/key-9f3a1c7e", ["gw", "fixture", "key-9f3a1c7e", "x/y"].join("-")]) {
      assert.equal(providerKeyShapeRefusal(key), undefined, key.length + " characters");
    }
  });

  it("the result is a fixed word, never a part of the key", () => {
    const secret = "secret-" + "k".repeat(12) + ",tail";
    const words = new Set([providerKeyShapeRefusal(secret), providerKeyShapeRefusal("short"), providerKeyShapeRefusal(" " + secret), providerKeyShapeRefusal("1".repeat(20))]);
    assert.deepEqual([...words].sort(), ["character", "length", "number_only", "structural_character"]);
  });
});

describe("goHtmlEscaped: Go's HTML escapes written out", () => {
  it("each of the five characters becomes a backslash, a u and four lower-case hex digits, and nothing else changes", () => {
    const LS = String.fromCharCode(0x2028);
    const PS = String.fromCharCode(0x2029);
    assert.equal(goHtmlEscaped(`a<b>c&d${LS}e${PS}f`), "a\\u003cb\\u003ec\\u0026d\\u2028e\\u2029f");
    assert.equal(goHtmlEscaped('{"a":"plain \\n text / é"}'), '{"a":"plain \\n text / é"}');
  });
});

describe("makeProviderSerializationCheck: the three halves, each needed (PRD #4322 D38)", () => {
  /** A key that begins in the escape tail Go writes for `&`: no backslash, so the key-shape rule accepts it. */
  const AMP_KEY = ["u0026", "key-9f3a1c7e"].join("");
  /** A key that begins in the escape tail JSON.stringify writes for a line feed. */
  const LF_KEY = ["nkey", "9f3a1c7e", "xyz"].join("-");
  const LF = String.fromCharCode(10);

  it("the Go-HTML half only: a value whose HTML-escaped serialization spells the key", () => {
    const forms = providerKeyForms(AMP_KEY);
    const value = { note: "gw-fixture&key-9f3a1c7e" };
    assert.equal(providerKeyShapeRefusal(AMP_KEY), undefined, "control: the rule accepts the key");
    assert.equal(someDecoded(forms, value), false, "control: no decoded string holds it");
    assert.equal(makeProviderRawCheck(forms)(JSON.stringify(value)), false, "control: JSON.stringify does not spell it");
    assert.equal(makeProviderRawCheck(forms)(goHtmlEscaped(JSON.stringify(value))), true, "control: the escaped serialization does");
    assert.equal(makeProviderSerializationCheck(forms)(value), true);
  });

  it("the raw JSON half only: a value whose serialization spells the key in an escape tail", () => {
    const forms = providerKeyForms(LF_KEY);
    const value = { note: "gw" + LF + "key-9f3a1c7e-xyz" };
    assert.equal(providerKeyShapeRefusal(LF_KEY), undefined, "control: the rule accepts the key");
    assert.equal(someDecoded(forms, value), false, "control: no decoded string holds it");
    assert.equal(makeProviderRawCheck(forms)(JSON.stringify(value)), true, "control: JSON.stringify spells it");
    assert.equal(makeProviderSerializationCheck(forms)(value), true);
  });

  it("the decoded half only: a key split by a NUL serializes as an escape the raw checks never join", () => {
    const forms = providerKeyForms(KEY);
    const value = { note: KEY.slice(0, 9) + String.fromCharCode(0) + KEY.slice(9) };
    assert.equal(makeProviderRawCheck(forms)(JSON.stringify(value)), false, "control: the raw check reads the six-character escape");
    assert.equal(makeProviderRawCheck(forms)(goHtmlEscaped(JSON.stringify(value))), false);
    assert.equal(makeProviderSerializationCheck(forms)(value), true);
  });

  it("a member name is read like a value, and a clean value is not a hit", () => {
    const forms = providerKeyForms(KEY);
    assert.equal(makeProviderSerializationCheck(forms)({ [KEY]: 1 }), true);
    assert.equal(makeProviderSerializationCheck(forms)({ a: [{ b: "clean", c: 1, d: null, e: true }] }), false);
    assert.equal(makeProviderSerializationCheck(forms)(undefined), false, "a value with no serialization holds nothing");
  });

  it("a value that cannot be serialized is a hit (fail closed); the caller bounds the value first, as the walk does", () => {
    const check = makeProviderSerializationCheck(providerKeyForms(KEY));
    assert.equal(check({ n: BigInt(1) }), true);
    assert.equal(check({ toJSON() { throw new Error("no"); } }), true);
  });

  /** The decoded half alone, over every string and member name of `value`. */
  function someDecoded(forms: readonly string[], value: Record<string, unknown>): boolean {
    const hit = makeProviderKeyCheck(forms);
    return Object.entries(value).some(([name, v]) => hit(name) || (typeof v === "string" && hit(v)));
  }
});

describe("the provider key guards' diagnostic codes", () => {
  it("provider_key_shape is a fixed worker-authored text that is checker_unavailable, not a model error", () => {
    for (const [stage, harness] of [["plan", "claude"], ["code", "codex"]] as const) {
      const d = crossCheckDiagnostic(crossCheckExecutionError("provider_key_shape"), stage, harness);
      assert.deepEqual({ ...d }, { event: "cross_check_diagnostic", stage, harness, reason_class: "checker_unavailable", code: "provider_key_shape", text: d.text });
      assert.match(d.text, /^Cross-check incomplete: .+\.$/);
    }
    assert.equal(crossCheckDiagnostic(new Error("provider_key_shape"), "plan", "codex").code, "unknown_execution_error", "a forged error never carries it");
  });
  // `uzi run logs` cuts a diagnostic's text at 200 runes (api/cmd/uzi/run_render.go, capCell(..., 200)): a longer text loses its last clause.
  it("provider_key_shape is short enough for the 200-rune cell `uzi run logs` renders", () => {
    const { text } = crossCheckDiagnostic(crossCheckExecutionError("provider_key_shape"), "plan", "claude");
    assert.ok([...text].length <= 200, `the text is ${[...text].length} runes`);
  });
  const codes = ["provider_redaction_withheld", "provider_key_residual", "provider_key_sink", "provider_frame_bound", "provider_stdout_refused"] as const;
  it("each is a fixed worker-authored model_error with its own text, distinct from every older code", () => {
    const older = ["provider_error", "checker_error_result", "transport_ended", "no_complete_verdict", "tool_budget_exceeded", "unknown_execution_error"] as const;
    const texts = new Map<string, string>();
    for (const code of [...older, ...codes]) {
      const d = crossCheckDiagnostic(crossCheckExecutionError(code), "code", "claude");
      assert.deepEqual({ ...d }, { event: "cross_check_diagnostic", stage: "code", harness: "claude", reason_class: "model_error", code, text: d.text });
      assert.match(d.text, /^Cross-check incomplete: .+\.$/);
      assert.ok(!texts.has(d.text), `${code} repeats the text of ${texts.get(d.text)}`);
      texts.set(d.text, code);
    }
    assert.equal(texts.size, older.length + codes.length);
  });
  it("a thrown value that is not worker-created never carries one of them", () => {
    const text = "untrusted diagnostic fixture";
    for (const forged of [new Error("provider_key_residual"), Object.assign(new Error(text), { code: "provider_key_sink" }), "provider_frame_bound"]) {
      const diagnostic = crossCheckDiagnostic(forged, "plan", "codex");
      assert.equal(diagnostic.code, "unknown_execution_error");
      assert.equal(diagnostic.text, "Cross-check incomplete: execution error; specific cause not recorded.");
    }
  });
});
