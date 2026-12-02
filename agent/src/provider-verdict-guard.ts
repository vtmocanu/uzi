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
//      member name and string value (duplicates the mask itself created are caught here too)
//                                                    -> a hit: key_residual
//   5. the REDACTED text is what the validators parse and what the engine returns.
//
// Step 2 precedes any rewrite on purpose: the redaction of step 3 would otherwise hide a duplicate member
// (one spelled plainly, one with a \u escape) from the duplicate check. Step 4 closes the case raw-text
// redaction cannot see, a key written with \u escapes inside a UNIQUE member name or value.
//
// Documented limit, not a regression (redact.ts, header): a key split across two string tokens, or split
// by VISIBLE characters, is not covered. Invisible (Cc/Cf) splits and ANSI sequences are.

import { REDACTION_WITHHELD, makeTextRedactor } from "./redact.js";
import { scanJsonText, verdictScanLimits } from "./bounded-json.js";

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
 * holding a quote, a backslash or a control character is spelled there by its escape, and a key that spans a member name
 * and its value is spelled across the two tokens; no decoded string holds either. A serialization is a hit when redacting it
 * changes it (a form of the key, or the JSON-escaped spelling of a form, is in it), or when the redactor withheld it (the
 * work budget was exceeded: fail closed). `forms` is providerKeyForms(credential).
 */
export function makeProviderRawCheck(forms: readonly string[]): (serialized: string) => boolean {
  const escaped = forms.map((form) => JSON.stringify(form).slice(1, -1));
  const redact = makeTextRedactor([...new Set([...forms, ...escaped])]);
  return (serialized) => {
    const out = redact(serialized);
    return out !== serialized || out === REDACTION_WITHHELD;
  };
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
