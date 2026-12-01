import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { guardProviderVerdictText, makeProviderKeyCheck, type ProviderVerdictGuard } from "../src/provider-verdict-guard.js";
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

describe("the provider key guards' diagnostic codes", () => {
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
    for (const forged of [new Error("provider_key_residual"), Object.assign(new Error("x"), { code: "provider_key_sink" }), "provider_frame_bound"]) {
      assert.equal(crossCheckDiagnostic(forged, "plan", "codex").code, "unknown_execution_error");
    }
  });
});
