// Redacting structured logger.
//
// The primary directive is that no PAT or Anthropic token ever reaches disk or
// logs (PRD §Success Criteria). The worker never passes a secret to the logger,
// but this adds defense-in-depth: every registered secret value is scrubbed
// from the final serialized line, so an accidental `log.info("...", { url })`
// that embedded a token cannot leak it.

import { AsyncLocalStorage } from "node:async_hooks";
import { types } from "node:util";
import { PAYLOAD_WALK_LIMITS, scanJsonText } from "./bounded-json.js";
import { goHtmlEscaped, makeProviderKeyCheck, makeProviderRawCheck, makeProviderSerializationCheck } from "./provider-verdict-guard.js";
import { LiteralIndex, PER_SECRET_MAX, REDACTION_WITHHELD, replaceSpans, runWithinBudget, spansOfEach } from "./redact.js";

export type LogLevel = "debug" | "info" | "warn" | "error";

/**
 * PRD #4322 D33, the log sink of a provider-bound check. A guarded logger writes no record that carries a form of
 * the bound provider key, in any spelling a JSON parser or a terminal would join back into it, and writes no record
 * it cannot bound. See ConsoleLogger.emit for the order of the checks.
 */
export interface LogGuard {
  /** providerKeyForms(the bound credential): every form of the key a record must not carry. */
  readonly forms: readonly string[];
  /** Called once for each record withheld, whether it carried a key form or passed the record bound. */
  readonly onRefusal: () => void;
}

const LEVEL_ORDER: Record<LogLevel, number> = {
  debug: 10,
  info: 20,
  warn: 30,
  error: 40,
};

export interface Logger {
  debug(msg: string, fields?: Record<string, unknown>): void;
  info(msg: string, fields?: Record<string, unknown>): void;
  warn(msg: string, fields?: Record<string, unknown>): void;
  error(msg: string, fields?: Record<string, unknown>): void;
  /** Register a secret string so it is scrubbed from all future output. Balance
   *  every run-scoped `addSecret` with a `removeSecret` on terminal; a
   *  worker-lifetime secret (the join token) is added once and never removed. */
  addSecret(secret: string): void;
  /** Drop one registration of a run's secret when the run reaches a terminal state
   *  (PRD #42 Decision 7). Reference-counted: the string stops being scrubbed only
   *  once its LAST holder is removed, so evicting a completed run's PAT never
   *  un-scrubs it from a still-active sibling run that shares it (same user ⇒ same
   *  PAT + Anthropic token). A no-op for a never-added or worker-lifetime secret. */
  removeSecret(secret: string): void;
  /** Scrub registered secrets before a caller truncates a diagnostic. A logger
   * without this method must not be given raw diagnostic text as a fallback. */
  redactDiagnostic?(text: string): string;
  child(fields: Record<string, unknown>): Logger;
  /** PRD #4322 D33: a logger over the same secret registry and base fields that also refuses to write a record
   *  carrying a form of the provider key in `guard` (and every child of it does too). Absent on a logger that
   *  cannot enforce it: a caller must not treat such a logger as guarded. */
  guarded?(guard: LogGuard): Logger;
}

/** The msg of the fixed line written in place of a record whose redaction passed the work budget. */
const LOG_WITHHELD_MSG = "log record withheld: redaction work budget exceeded";

/** The fixed, valid JSON line written in place of a record whose redaction passed the work budget: logger-generated values only
 *  (`ts` and `level` are the logger's own, never a base or call field's), unscrubbed by design. */
function redactionWithheldLine(ts: string, level: LogLevel): string {
  return JSON.stringify({ ts, level, msg: LOG_WITHHELD_MSG });
}

/** The msg of the fixed line written in place of a record a LogGuard refused: it held a key form, or it could not be bounded. */
const LOG_KEY_WITHHELD_MSG = "log record withheld: provider key form";

/** The limits of the final scan of a written line. The record passed PAYLOAD_WALK_LIMITS before it was serialized, and
 *  scrubbing swaps a secret of at least 8 units for the 14-unit mask, which grows a string by less than a factor of
 *  two, so twice the string budget leaves a record that fit the walk room to spare. A line over any of them is
 *  refused, never written. */
const LINE_SCAN_LIMITS = Object.freeze({ ...PAYLOAD_WALK_LIMITS, maxStringUnits: 2 * PAYLOAD_WALK_LIMITS.maxStringUnits });

/** A LogGuard and the checks built from it once, shared by every logger derived from it. */
interface GuardState {
  readonly guard: LogGuard;
  /** A hit on the serialized line's raw characters: the key forms and their JSON-escaped spellings. */
  readonly rawHit: (line: string) => boolean;
  /** A hit on one decoded string token: escaped forms, and invisible (Cc, Cf) splits the serialization escaped. */
  readonly stringHit: (decoded: string) => boolean;
}

/** Thrown by the line scan's visitor to stop at the first hit. Never leaves this module. */
class KeyFound extends Error {}

function guardState(guard: LogGuard): GuardState {
  return { guard, rawHit: makeProviderRawCheck(guard.forms), stringHit: makeProviderKeyCheck(guard.forms) };
}

const NON_ASCII_UNIT = new RegExp(`[${String.fromCharCode(0x80)}-${String.fromCharCode(0xffff)}]`, "g");

/** `line` with every UTF-16 code unit past U+007F written as a backslash, a u and four lower-case hex digits (a surrogate pair as two
 *  escapes, as JSON.stringify writes a lone surrogate). A non-ASCII code unit occurs only inside a JSON string literal, so the result is
 *  valid JSON that decodes to the same values. The escape text it writes can complete a registered secret that starts with a lower-case
 *  hex digit or with the escape's `u` (the last characters of an escape, then the text after it), or hold a registered secret that holds
 *  a whole escape (the backslash too), which the scrub before it never saw: the guarded logger scrubs the result again
 *  (ConsoleLogger.scrubbedAsciiLines). */
function asciiOnly(line: string): string {
  return line.replace(NON_ASCII_UNIT, (c) => "\\u" + c.charCodeAt(0).toString(16).padStart(4, "0"));
}

/** Whether a serialized, scrubbed, ASCII-only (asciiOnly) log line, or that line scrubbed again, carries a key form: in its raw
 *  characters, in those characters with Go's HTML escapes written out, or in one of its decoded string tokens; a line the scan
 *  cannot decode or bound counts as carrying one (fail closed). Docker's json-file driver re-encodes each line a container writes with Go's encoder, which writes `<`, `>`, `&`,
 *  U+2028 and U+2029 as a backslash-u escape (so a key that holds the escape text, like `u003c...`, is spelled in the stored line by a
 *  string that does not hold it), and which cuts a line longer than 16 KiB at a raw BYTE boundary (moby daemon/logger/copier.go,
 *  defaultBufSize) and writes each broken UTF-8 byte as the text backslash-ufffd (so a key that begins with a suffix of `ufffd` is spelled
 *  by the end of that escape and the text after a multibyte character the cut split). The line the guarded logger writes has no
 *  multibyte character for a cut to break, and every json-file entry of it is a byte substring of the line this function checks, with
 *  only `"`, a backslash, a control character, `<`, `>` and `&` written differently. The driver writes `"` and a backslash as an escape
 *  whose tail is that character, which a key never holds. It writes `<`, `>` and `&` as a `\u00XX`-style escape whose tail a key can
 *  start with, which the Go-HTML variant reads. It writes a control character as `\n`, `\r` or `\u00XX`, whose tail is visible ASCII a
 *  key can also start with; that is safe because the line holds no raw character below U+0020 (JSON.stringify escapes them) and the
 *  one newline the driver appends is followed by the `"` that closes the log string, which a key never holds. So the raw checks over
 *  the whole line read anything a split entry can spell (log.test.ts models the driver and asserts on every entry). The checks are
 *  per line and per token: the cross-check runner refuses a key that could span tokens up front (providerKeyShapeRefusal), but the
 *  provider-bound lane job (job-runner.ts) does not apply that rule, so for a key of a shape it refuses (one holding a quote or a
 *  backslash, or otherwise able to span tokens) these checks are best-effort there. */
function lineCarriesKey(line: string, state: GuardState): boolean {
  if (state.rawHit(line)) return true;
  const served = goHtmlEscaped(line);
  if (served !== line && state.rawHit(served)) return true;
  try {
    return scanJsonText(line, { ...LINE_SCAN_LIMITS, visit: (decoded) => { if (state.stringHit(decoded)) throw new KeyFound(); } }) !== "ok";
  } catch (error) {
    if (error instanceof KeyFound) return true;
    throw error;
  }
}

/** Secrets are shared by reference across child loggers so a secret registered
 *  from a claim is scrubbed everywhere, not just on the logger that saw it.
 *
 *  Run-scoped eviction (PRD #42 Decision 7) makes this reference-counted rather
 *  than a plain Set: two concurrent runs of the same user register the identical
 *  PAT/token, so a string must stay scrubbed until BOTH have evicted it. All three
 *  operations are synchronous with no `await` between a mutate and a read, so on
 *  Node's single thread no concurrent run can observe a half-updated registry. */
class SecretRegistry {
  private readonly counts = new Map<string, number>();

  /** Every registered string and its JSON-escaped form, built when the registry first passes PER_SECRET_MAX
   *  strings and kept current by every add and remove after that. Its own reference counts keep a form that
   *  two registered strings share (the escaped form of one can equal another). */
  private index: LiteralIndex | undefined;

  add(secret: string): void {
    // Guard against short/empty values whose blanket replacement would corrupt
    // unrelated output.
    if (secret && secret.length >= 8) {
      const held = this.counts.get(secret);
      this.counts.set(secret, (held ?? 0) + 1);
      if (held === undefined) this.indexForms(secret, (form) => this.index?.add(form));
    }
  }

  remove(secret: string): void {
    const n = this.counts.get(secret);
    if (n === undefined) return; // never added, or already fully evicted
    if (n <= 1) {
      this.counts.delete(secret);
      this.indexForms(secret, (form) => this.index?.remove(form));
    } else this.counts.set(secret, n - 1);
  }

  /** Applies `apply` to the secret and, when it differs, its JSON-escaped form. */
  private indexForms(secret: string, apply: (form: string) => void): void {
    apply(secret);
    const escaped = JSON.stringify(secret).slice(1, -1);
    if (escaped !== secret) apply(escaped);
  }

  /** `line` with every registered secret (and its JSON-escaped form) masked; undefined when the matching passed the
   *  redaction work budget, so the caller must withhold the whole line rather than emit it. */
  scrub(line: string): string | undefined {
    return runWithinBudget((work) => {
      if (this.counts.size > PER_SECRET_MAX) {
        if (this.index === undefined) {
          const index = new LiteralIndex();
          for (const s of this.counts.keys()) this.indexForms(s, (form) => index.add(form));
          this.index = index;
        }
        return replaceSpans(line, this.index.find(line, work));
      }
      // A JSON-serialized line carries a secret containing `"` or `\` in its escaped form.
      const forms = new Set<string>();
      for (const s of this.counts.keys()) this.indexForms(s, (form) => forms.add(form));
      return replaceSpans(line, spansOfEach([...forms])(line, work));
    });
  }
}

/**
 * Copy only bounded, inert data into a guarded record. Reading descriptors avoids evaluating getters.
 * The copy has no prototypes or callable members, so serialization cannot run caller code or reread it.
 */
function snapshotLogRecord(...sources: Record<string, unknown>[]): Record<string, unknown> | undefined {
  const { maxDepth, maxNodes, maxStringUnits } = PAYLOAD_WALK_LIMITS;
  const refused = Symbol("log snapshot refused");
  const ancestors = new WeakSet<object>();
  let nodes = 1;
  let stringUnits = 0;

  const charge = (text: string): string => {
    stringUnits += text.length;
    if (stringUnits > maxStringUnits) throw refused;
    return text;
  };

  const copyValue = (value: unknown, depth: number): unknown => {
    if (++nodes > maxNodes) throw refused;
    switch (typeof value) {
      case "string": return charge(value);
      case "bigint": return charge("[BigInt]");
      case "symbol": return charge("[Symbol]");
      case "function": return charge("[Function]");
      case "object": break;
      default: return value;
    }
    if (value === null) return null;
    if (depth >= maxDepth || types.isProxy(value)) throw refused;
    if (ancestors.has(value)) return charge("[Circular]");

    const prototype: unknown = Object.getPrototypeOf(value);
    const isArray = Array.isArray(value);
    const isError = types.isNativeError(value);
    if (!isError && prototype !== null && prototype !== (isArray ? Array.prototype : Object.prototype)) throw refused;
    rejectSerializer(value);

    ancestors.add(value);
    let result: unknown;
    if (isArray) {
      const length = value.length;
      if (length > maxNodes - nodes) throw refused;
      const array: unknown[] = [];
      Object.setPrototypeOf(array, null);
      for (let i = 0; i < length; i++) {
        const element = Object.getOwnPropertyDescriptor(value, i);
        if (element && !("value" in element)) throw refused;
        array[i] = copyValue(element?.value, depth + 1);
      }
      result = array;
    } else {
      const record = Object.create(null) as Record<string, unknown>;
      if (isError) {
        const name = errorText(value, "name") ?? (
          prototype && typeof prototype === "object" && !types.isProxy(prototype) ? errorText(prototype, "name") : undefined
        );
        record[charge("name")] = copyValue(name ?? "Error", depth + 1);
        record[charge("message")] = copyValue(errorText(value, "message") ?? "", depth + 1);
        record[charge("stack")] = copyValue(errorText(value, "stack") ?? "[Stack unavailable]", depth + 1);
      }
      copyFields(value, record, depth + 1, isError);
      result = record;
    }
    ancestors.delete(value);
    return result;
  };

  function copyFields(source: object, target: Record<string, unknown>, depth: number, isError = false): void {
    if (isError) {
      // An Error subclass may have an arbitrary prototype, including a proxy.
      for (const key of Object.keys(source)) {
        if (key !== "name" && key !== "message" && key !== "stack") copyField(key);
      }
    } else {
      for (const key in source) copyField(key);
    }

    function copyField(key: string): void {
      const field = Object.getOwnPropertyDescriptor(source, key);
      if (!field) return;
      if (!("value" in field)) throw refused;
      target[charge(key)] = copyValue(field.value, depth);
    }
  }

  function rejectSerializer(source: object): void {
    const serializer = Object.getOwnPropertyDescriptor(source, "toJSON");
    if (serializer && (!("value" in serializer) || typeof serializer.value === "function")) throw refused;
  }

  function errorText(error: object, key: string): string | undefined {
    const field = Object.getOwnPropertyDescriptor(error, key);
    return field && typeof field.value === "string" ? field.value : undefined;
  }

  try {
    const record = Object.create(null) as Record<string, unknown>;
    for (const source of sources) {
      if (types.isProxy(source)) return undefined;
      const prototype: unknown = Object.getPrototypeOf(source);
      if (prototype !== Object.prototype && prototype !== null) return undefined;
      rejectSerializer(source);
      ancestors.add(source);
      copyFields(source, record, 1);
      ancestors.delete(source);
    }
    return record;
  } catch {
    return undefined;
  }
}

/**
 * The logger of one provider-bound claim: `base.guarded` when it has one (the real logger checks every record it writes, after its own
 * scrub), else a wrapper that does the same over the fields it is handed. A logger that cannot guard is never used bare.
 */
export function guardedClaimLog(base: Logger, guard: LogGuard): Logger {
  return base.guarded?.(guard) ?? fieldGuardedLogger(base, guard, {}, base);
}

/**
 * The guard for a logger with no `guarded` of its own. Check inert snapshots of the call and child
 * fields, and give the base logger the same data. The fixed refusal goes through the root logger
 * without any child fields. This wrapper cannot check the base logger's own later transformations.
 */
function fieldGuardedLogger(base: Logger, guard: LogGuard, bound: Record<string, unknown> | null, root: Logger): Logger {
  const hit = makeProviderSerializationCheck(guard.forms);
  const write = (level: "debug" | "info" | "warn" | "error", msg: string, fields?: Record<string, unknown>): void => {
    const snapshot = fields === undefined ? undefined : snapshotLogRecord(fields);
    const record = bound === null || (fields !== undefined && snapshot === undefined)
      ? undefined : snapshotLogRecord({ msg }, bound, snapshot ?? {});
    if (record !== undefined && !hit(record)) base[level](msg, snapshot);
    else { guard.onRefusal(); root[level](LOG_KEY_WITHHELD_MSG); }
  };
  return {
    debug: (msg, fields) => { write("debug", msg, fields); },
    info: (msg, fields) => { write("info", msg, fields); },
    warn: (msg, fields) => { write("warn", msg, fields); },
    error: (msg, fields) => { write("error", msg, fields); },
    addSecret: (secret) => { base.addSecret(secret); },
    removeSecret: (secret) => { base.removeSecret(secret); },
    child: (fields) => {
      const snapshot = snapshotLogRecord(fields);
      const combined = bound === null || snapshot === undefined ? undefined : snapshotLogRecord(bound, snapshot);
      return fieldGuardedLogger(base.child(snapshot ?? {}), guard, combined ?? null, root);
    },
    guarded: (extra) => fieldGuardedLogger(base, { forms: [...guard.forms, ...extra.forms], onRefusal: () => { guard.onRefusal(); extra.onRefusal(); } }, bound, root),
  };
}

const scopedLogGuard = new AsyncLocalStorage<GuardState>();

export function withLogGuard<T>(guard: LogGuard, action: () => T): T {
  return scopedLogGuard.run(guardState(guard), action);
}

class ConsoleLogger implements Logger {
  constructor(
    private readonly minLevel: number,
    private readonly registry: SecretRegistry,
    private readonly base: Record<string, unknown> | undefined,
    private readonly guard?: GuardState,
  ) {}

  private emit(level: LogLevel, msg: string, fields?: Record<string, unknown>): void {
    if (LEVEL_ORDER[level] < this.minLevel) return;
    const ts = new Date().toISOString();
    // Over the redaction work budget the whole record is withheld: a fixed, valid JSON line with no base or fields
    // (redactionWithheldLine, which takes the logger's own `ts`: `record.ts` is not used because a base or call-field `ts` overrides it).
    // PRD #4322 D33: a guarded logger bounds the complete record BEFORE anything serializes it, scrubs the line, writes it
    // ASCII-only (asciiOnly, after that scrub so a registered secret that holds a non-ASCII character still matches), scrubs the
    // ASCII line again (the escape text asciiOnly writes can complete a registered secret the first scrub never saw), then
    // checks the ASCII line the first scrub left and, when the second scrub changed it, the line it is about to write, so the
    // check sees what the registry's own scrubs left, including a key a scrub itself assembled (replaceSpans does not rescan:
    // another secret's mask followed by a suffix can spell a key, and the second scrub masks that key when the registry holds it,
    // which still counts as a record that carried it). A record past PAYLOAD_WALK_LIMITS, or a line that carries a key form or no
    // longer parses (a mask can land inside an escape), is replaced by a fixed, valid JSON line that holds only logger-generated
    // values, and the guard is told. A record either scrub withheld for the work budget is the fixed line above, which goes
    // through the same checks. When only the second scrub runs over budget, the line the first scrub left is still checked, and a key
    // there writes the key-withheld line, not the budget line.
    const scoped = scopedLogGuard.getStore();
    const guard = this.guard ?? scoped;
    const extra = this.guard && scoped?.guard.forms !== this.guard.guard.forms ? scoped : undefined;
    const line = guard === undefined
      ? this.registry.scrub(JSON.stringify({ ts, level, msg, ...this.base, ...fields })) ?? redactionWithheldLine(ts, level)
      : this.guardedLine(guard, this.base && snapshotLogRecord({ ts, level, msg }, this.base, fields ?? {}), ts, level, extra);
    // stderr for warn/error, stdout otherwise — keeps machine-readable logs
    // greppable and lets a supervisor split streams.
    if (level === "warn" || level === "error") process.stderr.write(line + "\n");
    else process.stdout.write(line + "\n");
  }

  /** The line to write for `record` under `state`; the withheld lines carry the logger's own `ts` and `level`, never the record's. */
  private guardedLine(state: GuardState, record: object | undefined, ts: string, level: LogLevel, extra?: GuardState): string {
    const lines = record === undefined ? undefined : this.scrubbedAsciiLines(record, ts, level);
    // The raw characters (as written, and with Go's HTML escapes written out) and the decoded string tokens are all checked: the
    // registry's scrub and the raw check read the serialization, in which a control character inside a key is an escape sequence (a
    // backslash-u-0000), so a split key reads as no key at all; the tokens are decoded first.
    const safe = (guard: GuardState) => lines !== undefined && !lineCarriesKey(lines.once, guard) &&
      (lines.twice === lines.once || !lineCarriesKey(lines.twice, guard));
    if (lines !== undefined && safe(state) && (!extra || safe(extra))) return lines.twice;
    state.guard.onRefusal();
    extra?.guard.onRefusal();
    return JSON.stringify({ ts, level, msg: LOG_KEY_WITHHELD_MSG });
  }

  /** `record` serialized, scrubbed, and written ASCII-only (`once`), and that line scrubbed again (`twice`, the line to write); both are
   *  the fixed work-budget line (redactionWithheldLine) when the scrub that makes them passed the redaction work budget. The first scrub
   *  comes before asciiOnly so a registered secret that holds a non-ASCII character still matches; the second reads the ASCII line, where
   *  the escapes asciiOnly wrote can complete a registered secret. */
  private scrubbedAsciiLines(record: object, ts: string, level: LogLevel): { once: string; twice: string } {
    const withheld = redactionWithheldLine(ts, level);
    const first = this.registry.scrub(JSON.stringify(record));
    if (first === undefined) return { once: withheld, twice: withheld };
    const once = asciiOnly(first);
    return { once, twice: this.registry.scrub(once) ?? withheld };
  }

  debug(msg: string, fields?: Record<string, unknown>): void { this.emit("debug", msg, fields); }
  info(msg: string, fields?: Record<string, unknown>): void { this.emit("info", msg, fields); }
  warn(msg: string, fields?: Record<string, unknown>): void { this.emit("warn", msg, fields); }
  error(msg: string, fields?: Record<string, unknown>): void { this.emit("error", msg, fields); }

  addSecret(secret: string): void { this.registry.add(secret); }
  removeSecret(secret: string): void { this.registry.remove(secret); }
  redactDiagnostic(text: string): string { return this.registry.scrub(text) ?? REDACTION_WITHHELD; }

  child(fields: Record<string, unknown>): Logger {
    const base = this.guard === undefined ? { ...this.base, ...fields } : this.base && snapshotLogRecord(this.base, fields);
    return new ConsoleLogger(this.minLevel, this.registry, base, this.guard);
  }

  /** A guard added to one this logger already has covers both: either key refuses the record and both are told, so a
   *  second guard can never replace the first. */
  guarded(guard: LogGuard): Logger {
    const held = this.guard?.guard;
    const merged: LogGuard = held === undefined ? guard : {
      forms: [...held.forms, ...guard.forms],
      onRefusal: () => { held.onRefusal(); guard.onRefusal(); },
    };
    return new ConsoleLogger(this.minLevel, this.registry, this.base, guardState(merged));
  }
}

export function createLogger(level: LogLevel = "info"): Logger {
  return new ConsoleLogger(LEVEL_ORDER[level], new SecretRegistry(), {});
}
