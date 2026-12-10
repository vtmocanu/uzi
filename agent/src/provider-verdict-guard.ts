// The pre-parse guard of a provider-bound checker's verdict text (PRD #4322 M2/M2b).
//
// A provider-bound check runs against a customer gateway with the customer's key in the worker, so the
// model's verdict must not carry that key out, in any spelling a JSON parser would decode back to it.
// A provider-bound engine runs the same five steps before the FIRST verdict parse, so no validator sees
// an unscreened text:
//
//   1. byte cap                                      -> result_cap
//   2. scan the ORIGINAL text (verdict limits, decoded-name duplicates)
//                                                    -> over_bound: result_cap; duplicate or syntax: invalid_json
//   3. provider text redaction                       -> withheld (budget exceeded): redaction_withheld
//   4. scan the REDACTED text with a visitor that applies the per-string key check to every decoded
//      member name and string value
//                                                    -> a hit: key_residual; a duplicate the mask itself
//                                                       created: invalid_json
//   5. the REDACTED text is what the validators parse and what the engine returns.
//
// Step 2 precedes any rewrite on purpose: the redaction of step 3 would otherwise hide a duplicate member
// (one spelled plainly, one with a \u escape) from the duplicate check. Step 4 closes the case raw-text
// redaction cannot see, a key written with \u escapes inside a UNIQUE member name or value.
//
// Documented limit, not a regression (redact.ts, header): a key split across two string tokens, or split
// by VISIBLE characters, is not covered. Invisible (Cc/Cf) splits and ANSI sequences are.
//
// Documented limit of the same class: text that a consumer RENDERS (the web's react-markdown) is not what these checks see. The
// renderer decodes a backslash escape (`\_` shows `_`), a character reference (`&#45;` shows `-`) and drops emphasis markers, so
// text that holds no form of the key can be shown as one, for instance by emphasis that splits the key in two. Like a visible split,
// that is a spelling made by the reader of the text, not a form the worker can enumerate; it is not covered.
//
// KEY SHAPE (providerKeyShapeRefusal). Every check below reads ONE serialization or ONE string token at a time: a decoded string, the
// serialization of one envelope, one verdict or one log line. A key that holds a JSON structural character could be spelled ACROSS
// tokens in serializations the worker never sees: the same message with its real seq in place of a placeholder, two messages batched in
// one POST, the api's field order for a message, Postgres jsonb with its members reordered, a map re-sorted by Go, or text the api's
// own secret scrub rewrote. A key that is only number characters could be spelled by a number the api expands (`1.5e+3` stored as
// `1500`). Compact JSON separates tokens with nothing but a quote and `,:[]{}`, so a key without those characters (and not a number)
// can only ever be spelled INSIDE one string token. Within that token it is either a substring of the decoded string (the per-string
// check sees it) or it starts in an escape tail the serializer wrote (a backslash-n, Go's backslash-u0026): the raw checks over
// JSON.stringify and over its Go-HTML rewrite see that. So both checks are needed for each token, whatever the member order, the seq,
// the batching or the order of messages.
//
// A LOG line has one more serializer, docker's json-file driver, and its escape tail is not one of those. The driver cuts a container
// line longer than 16 KiB at a raw BYTE boundary (moby daemon/logger/copier.go, defaultBufSize) and writes each broken UTF-8 byte of a
// multibyte character the cut splits as the text backslash-ufffd, so a key that begins with a suffix of `ufffd` (`d`, `fd`, `ffd`, `fffd`,
// `ufffd`) is spelled across such a cut by the escape's tail and the text that follows. The guarded logger therefore writes its line
// ASCII-only (log.ts asciiOnly: every UTF-16 code unit past U+007F as a backslash-u escape, between two registry scrubs and before the
// checks), so no multibyte character exists to be split, and it checks that line. Every json-file entry is then a byte substring of the
// checked line, written differently only for `"`, a backslash, a control character, `<`, `>` and `&`. The driver writes `"` and a
// backslash as an escape whose tail is that character, which a key never holds. It writes `<`, `>` and `&` as a `\u00XX`-style escape
// whose tail a key can start with, which the Go-HTML rewrite reads. It writes a control character as `\n`, `\r` or `\u00XX`, whose tail is
// visible ASCII a key can also start with; that is safe because the line holds no raw character below U+0020 (JSON.stringify escapes
// them) and the one newline the driver appends is followed by the `"` that closes the log string, which a key never holds. So the raw
// checks over the whole line read anything a split entry can spell (test/log.test.ts models the driver and asserts on every entry).
//
// The cross-check runner and marked Codex organization evals refuse a bound key of any other shape before a model or gateway
// request (the batcher does not apply the rule). The provider-bound job on the isolated lane (job-runner.ts) uses these checks (the guarded
// run logger, the batcher's envelope check, and a check of every text its text redactor returns) WITHOUT the rule: D38 keeps a key of
// any shape working for a job. For a key of a shape the rule refuses (one that holds a quote or a backslash, or is otherwise able to
// span tokens) those checks are best-effort. The judge, chat and main-run lanes and the ordinary (non-lane) job do not apply the
// rule and do not use these checks.
// Terminal-outbox, GitCache and the vendor-only operation scope log through the runner's base logger and carry no model text; they are
// outside this argument.

import { REDACTION_WITHHELD, makeTextRedactor } from "./redact.js";
import { scanJsonText, someString, verdictScanLimits } from "./bounded-json.js";

/** The refusal a guarded verdict text earned. The engines map each onto its error class. */
export type ProviderVerdictRefusal = "result_cap" | "invalid_json" | "redaction_withheld" | "key_residual";

export type ProviderVerdictGuard =
  | { readonly ok: true; readonly text: string }
  | { readonly ok: false; readonly refusal: ProviderVerdictRefusal };

/**
 * The per-string key check. A decoded string is a hit when redacting it changes it, or when the
 * redactor withheld it (REDACTION_WITHHELD, the work budget was exceeded: fail closed). `forms` is
 * providerKeyForms(credential). It covers escaped forms and invisible/Cc/Cf splits within the string.
 */
export function makeProviderKeyCheck(forms: readonly string[]): (decoded: string) => boolean {
  const redact = makeTextRedactor([...forms]);
  return (decoded) => {
    const out = redact(decoded);
    return out !== decoded || out === REDACTION_WITHHELD;
  };
}

/**
 * The per-serialization key check: the log sink's line and the batcher's wire envelope. `serialized` is JSON TEXT, so a key
 * that starts in an escape the serializer wrote (a backslash-n, a backslash-u001b) is spelled there by a string that does not hold
 * it, and a key a caller handed over with a quote, a backslash or a control character is spelled by its escape; no decoded
 * string holds either. A serialization is a hit when redacting it changes it (a form of the key, or the JSON-escaped spelling
 * of a form, is in it), or when the redactor withheld it (the work budget was exceeded: fail closed). `forms` is
 * providerKeyForms(credential). It reads one serialization, so a key that spans tokens needs the key-shape rule
 * (providerKeyShapeRefusal) to be refused before it is used.
 */
export function makeProviderRawCheck(forms: readonly string[]): (serialized: string) => boolean {
  const escaped = forms.map((form) => JSON.stringify(form).slice(1, -1));
  const redact = makeTextRedactor([...new Set([...forms, ...escaped])]);
  return (serialized) => {
    const out = redact(serialized);
    return out !== serialized || out === REDACTION_WITHHELD;
  };
}

/** What Go's encoding/json writes for the characters it HTML-escapes, which JSON.stringify writes as the characters themselves. */
const GO_HTML_ESCAPES: Readonly<Record<string, string>> = Object.freeze({
  "<": "\\u003c", ">": "\\u003e", "&": "\\u0026",
  [String.fromCharCode(0x2028)]: "\\u2028", [String.fromCharCode(0x2029)]: "\\u2029",
});
const GO_HTML_UNSAFE = new RegExp(`[<>&${String.fromCharCode(0x2028, 0x2029)}]`, "g");

/**
 * `serialized` as a Go encoder that escapes HTML writes it: `<`, `>`, `&`, U+2028 and U+2029 are each a backslash, a u and four
 * lower-case hex digits where JSON.stringify writes the character itself. The api stores each string decoded and writes it back
 * that way, and the docker json-file log driver re-encodes a line the same way, so a key that holds the escape TEXT (a key
 * `u0026key...`, which holds no backslash) is spelled in that output by a string that does not hold it. providerKeyForms covers a
 * key that holds the CHARACTER (its htmlSafe forms), not one that holds the escape text. The same string, by identity, when it holds
 * none of the five.
 */
export function goHtmlEscaped(serialized: string): string {
  return serialized.replace(GO_HTML_UNSAFE, (c) => GO_HTML_ESCAPES[c]!);
}

/**
 * The key check of a provider-bound value that is about to leave the worker (a batcher envelope, a verdict body, a usage
 * checkpoint, a log record the runner's fallback logger writes). It is a hit when any decoded string or member name of `value` holds a
 * form of the key (makeProviderKeyCheck), or when the value's JSON.stringify holds one (makeProviderRawCheck), or when that
 * serialization with Go's HTML escapes written out (goHtmlEscaped) holds one. The three are separate: each catches a spelling the other two
 * read as no key. A value that cannot be serialized is a hit: fail closed. It reads the value a caller has already bounded (a
 * boundedWalk pass), and it reads one string token at a time, which is why a bound key is refused up front when it could span
 * tokens (providerKeyShapeRefusal). `forms` is providerKeyForms(credential).
 */
export function makeProviderSerializationCheck(forms: readonly string[]): (value: unknown) => boolean {
  const decoded = makeProviderKeyCheck(forms);
  const serialized = makeProviderRawCheck(forms);
  return (value) => {
    if (someString(value, decoded)) return true;
    let wire: string | undefined;
    try { wire = JSON.stringify(value); } catch { return true; }
    if (wire === undefined) return false;
    if (serialized(wire)) return true;
    const served = goHtmlEscaped(wire);
    return served !== wire && serialized(served);
  };
}

/** The reasons providerKeyShapeRefusal gives: a fixed vocabulary, never any of the key. */
export type ProviderKeyShapeRefusal = "not_a_string" | "length" | "character" | "structural_character" | "number_only";

/** A provider key's length in UTF-16 units: the bounds decodeProviderBinding enforces. */
const KEY_MIN_LENGTH = 16;
const KEY_MAX_LENGTH = 4096;
/** Printable ASCII with no space: 0x21 to 0x7e. */
const KEY_CHARACTERS = /^[\x21-\x7e]+$/;
/** The characters compact JSON separates tokens with, besides the quote that opens and closes a string: `"`, a backslash (it begins every escape), `,`, `:`, `[`, `]`, `{`, `}`. */
const KEY_STRUCTURAL = /["\\,:[\]{}]/;
/** A key that is nothing but the characters of a JSON number: the api can spell such a key by a number it expands. */
const KEY_NUMBER_ONLY = /^[0-9.eE+-]+$/;

/**
 * PRD #4322 D38: why the worker will not use `key` as a provider key, or undefined when it will. A provider key is refused when
 *   (a) it is not a string, its length is outside 16..4096, or it holds a character outside printable ASCII (0x21 to 0x7e: no
 *       space, no control character, no DEL, nothing past ASCII);
 *   (b) it holds any of the eight characters `"` `\` `,` `:` `[` `]` `{` `}`; or
 *   (c) it is only JSON number characters (`[0-9.eE+-]`).
 * (a) repeats what decodeProviderBinding enforces, so this predicate stands alone. See the KEY SHAPE note in this file's header for
 * why (b) and (c), with the guarded logger's ASCII-only line (so that a docker json-file entry of a line over 16 KiB is a byte substring
 * of the line the raw checks read), let the checks cover every place such a key could be spelled. The result carries no part of the key.
 */
export function providerKeyShapeRefusal(key: unknown): ProviderKeyShapeRefusal | undefined {
  if (typeof key !== "string") return "not_a_string";
  if (key.length < KEY_MIN_LENGTH || key.length > KEY_MAX_LENGTH) return "length";
  if (!KEY_CHARACTERS.test(key)) return "character";
  if (KEY_STRUCTURAL.test(key)) return "structural_character";
  if (KEY_NUMBER_ONLY.test(key)) return "number_only";
  return undefined;
}

/** Thrown by the step-4 visitor to stop the scan at the first residual key. Never leaves this module. */
class KeyResidual extends Error {}

/**
 * Run steps 1 to 4 over a candidate verdict `text` and return the text the validators must parse (step
 * 5), or the refusal. `byteCap` is the engine's existing verdict byte cap; `forms` is
 * providerKeyForms(the bound credential).
 */
export function guardProviderVerdictText(text: string, byteCap: number, forms: readonly string[]): ProviderVerdictGuard {
  const refuse = (refusal: ProviderVerdictRefusal): ProviderVerdictGuard => ({ ok: false, refusal });
  if (Buffer.byteLength(text) > byteCap) return refuse("result_cap");
  const limits = verdictScanLimits(byteCap);
  const original = scanJsonText(text, { ...limits, dedupeMembers: true });
  if (original === "over_bound") return refuse("result_cap");
  if (original !== "ok") return refuse("invalid_json");
  const redacted = makeTextRedactor([...forms])(text);
  if (redacted === REDACTION_WITHHELD) return refuse("redaction_withheld");
  const isHit = makeProviderKeyCheck(forms);
  let rescanned;
  try {
    rescanned = scanJsonText(redacted, {
      ...limits, dedupeMembers: true,
      visit: (decoded) => { if (isHit(decoded)) throw new KeyResidual(); },
    });
  } catch (error) {
    if (error instanceof KeyResidual) return refuse("key_residual");
    throw error;
  }
  if (rescanned === "over_bound") return refuse("result_cap");
  if (rescanned !== "ok") return refuse("invalid_json");
  return { ok: true, text: redacted };
}
