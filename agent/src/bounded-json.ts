// Bounded JSON primitives for the provider-bound cross-check lanes (PRD #4322).
//
// Two shapes of input need a bound BEFORE any whole-value work (JSON.parse, JSON.stringify, a
// redaction pass or a recursive copy):
//
//   - a JSON TEXT (a checker verdict, or one line of the Claude CLI's stdout): `scanJsonText` and the
//     incremental `JsonLineScanner` tokenise it iteratively on an explicit stack, never build a value,
//     and stop at the first violated limit;
//   - an in-memory VALUE (a frame, a batcher payload, a log record): `boundedWalk` walks it
//     iteratively and stops at the budget.
//
// The limits are named constants below, one per use in the plan's table. The one exception is the eval
// grade carrier's (EVAL_GRADE_CARRIER_LIMITS), which lives beside the grade schema in eval-grade-contract.ts.

/** The limits of a `boundedWalk`. */
export interface WalkLimits {
  /** Deepest container nesting: `[[1]]` is depth 2, a scalar depth 0. A container is refused when it would pass this. */
  readonly maxDepth: number;
  /** JSON values visited: containers, strings, numbers, booleans and nulls. A member name is not a value. */
  readonly maxNodes: number;
  /** UTF-16 units of string content, summed over every string value and member name. */
  readonly maxStringUnits: number;
}

/** The limits of a text scan. `maxDepth` and `maxNodes` mean what they do in WalkLimits. */
export interface ScanLimits {
  readonly maxDepth: number;
  readonly maxNodes: number;
  /** Bytes examined since the last `reset()`. A structural line scan caps one stdout line with it. */
  readonly maxBytes?: number;
  /** Decoded UTF-16 units over every string token, member names included. Setting it makes the scan decode strings. */
  readonly maxStringUnits?: number;
}

/** The Claude CLI's stdout, one line, structural scan before the SDK parses it (4 MiB, byte-counted). */
export const CLAUDE_STDOUT_LINE_LIMITS: ScanLimits = Object.freeze({
  maxDepth: 64, maxNodes: 65_536, maxBytes: 4 * 1024 * 1024,
});

/** The init/result usage-and-error walk of a Claude frame (the walk excludes result and structured_output). */
export const FRAME_WALK_LIMITS: WalkLimits = Object.freeze({
  maxDepth: 16, maxNodes: 4096, maxStringUnits: 256 * 1024,
});

/** The batcher payload/envelope walk and the log record walk. The string budget is the batcher's MAX_MESSAGE_BYTES (900 KiB). */
export const PAYLOAD_WALK_LIMITS: WalkLimits = Object.freeze({
  maxDepth: 32, maxNodes: 16_384, maxStringUnits: 900 * 1024,
});

/** The verdict text scan; `byteCap` is the engine's existing verdict byte cap, which is also its string budget. */
export function verdictScanLimits(byteCap: number): ScanLimits {
  return { maxDepth: 16, maxNodes: 8192, maxBytes: byteCap, maxStringUnits: byteCap };
}

// ── boundedWalk ───────────────────────────────────────────────────────────────────────────────────

export type WalkResult =
  | { readonly ok: true; readonly nodes: number; readonly stringUnits: number }
  | { readonly ok: false; readonly reason: "depth" | "nodes" | "string" | "unsupported" };

interface WalkFrame {
  readonly items: ArrayLike<unknown>;
  readonly length: number;
  i: number;
}

/**
 * Walk `root` iteratively against `limits` and say whether it fits, reading no more than the limits
 * allow. Depth is checked when a container is pushed, nodes as values are visited, strings by `length`.
 * An array's `length` is checked against the remaining node budget before ANY element is read, so a
 * sparse array of a billion holes costs one read. An object is enumerated with `for...in` and
 * `Object.hasOwn`; a member whose value is `undefined` is an omission (as JSON.stringify), while an
 * `undefined` array element or a hole counts as `null`. Functions, symbols, bigints and any value
 * whose prototype is not Array.prototype / Object.prototype / null (a Date, a Map, a class instance)
 * are refused as `unsupported`. Omitted members are bounded by `maxNodes` too, so a million
 * `undefined` properties cannot stall the walk.
 */
export function boundedWalk(root: unknown, limits: WalkLimits): WalkResult {
  let nodes = 0;
  let omitted = 0;
  let units = 0;
  const stack: WalkFrame[] = [];
  const refuse = (reason: "depth" | "nodes" | "string" | "unsupported"): WalkResult => ({ ok: false, reason });
  let next: unknown = root;
  for (let have = true; have;) {
    const value = next;
    if (++nodes > limits.maxNodes) return refuse("nodes");
    const type = typeof value;
    if (type === "string") {
      units += (value as string).length;
      if (units > limits.maxStringUnits) return refuse("string");
    } else if (type === "function" || type === "symbol" || type === "bigint") {
      return refuse("unsupported");
    } else if (type === "object" && value !== null) {
      const proto: unknown = Object.getPrototypeOf(value);
      if (Array.isArray(value)) {
        if (proto !== Array.prototype) return refuse("unsupported");
        if (stack.length >= limits.maxDepth) return refuse("depth");
        const length = value.length;
        // Every element is at least one node (a hole or undefined counts as null): refuse before reading any.
        if (length > limits.maxNodes - nodes) return refuse("nodes");
        stack.push({ items: value, length, i: 0 });
      } else {
        if (proto !== Object.prototype && proto !== null) return refuse("unsupported");
        if (stack.length >= limits.maxDepth) return refuse("depth");
        const record = value as Record<string, unknown>;
        const room = limits.maxNodes - nodes;
        const members: unknown[] = [];
        for (const key in record) {
          if (!Object.hasOwn(record, key)) continue;
          units += key.length;
          if (units > limits.maxStringUnits) return refuse("string");
          const member = record[key];
          if (member === undefined) {
            if (++omitted > limits.maxNodes) return refuse("nodes");
            continue;
          }
          if (members.length >= room) return refuse("nodes");
          members.push(member);
        }
        stack.push({ items: members, length: members.length, i: 0 });
      }
    }
    have = false;
    while (stack.length > 0) {
      const top = stack[stack.length - 1]!;
      if (top.i < top.length) {
        next = top.items[top.i++];
        have = true;
        break;
      }
      stack.pop();
    }
  }
  return { ok: true, nodes, stringUnits: units };
}

/**
 * Whether `test` holds for any string VALUE or member NAME of `root`, visiting iteratively (an explicit stack, so
 * a deep value cannot overflow the call stack) and stopping at the first hit. It applies no limit of its own: the
 * caller passes a value `boundedWalk` has admitted, or a copy built from one (a sanitized and redacted batcher
 * envelope). An array is visited by index and an object by its own enumerable string keys, which is what
 * JSON.stringify serialises; anything else (numbers, booleans, null, undefined) holds no string and is skipped.
 */
export function someString(root: unknown, test: (s: string) => boolean): boolean {
  const stack: unknown[] = [root];
  while (stack.length > 0) {
    const value = stack.pop();
    if (typeof value === "string") {
      if (test(value)) return true;
    } else if (Array.isArray(value)) {
      for (let i = 0; i < value.length; i++) stack.push(value[i]);
    } else if (value !== null && typeof value === "object") {
      const record = value as Record<string, unknown>;
      for (const key of Object.keys(record)) {
        if (test(key)) return true;
        stack.push(record[key]);
      }
    }
  }
  return false;
}

// ── the tokenizer ─────────────────────────────────────────────────────────────────────────────────

/** `ok` means no violation so far, not a complete value (see JsonLineScanner.finish). */
export type JsonScanResult = "ok" | "over_bound" | "duplicate_member" | "syntax";
/** Which limit an `over_bound` result passed. */
export type JsonOverBound = "depth" | "nodes" | "string" | "bytes";
export type JsonStringKind = "name" | "value";

export interface JsonScanOptions extends ScanLimits {
  /** Keep a set of DECODED member names per object; a repeat is `duplicate_member`. Makes the scan decode. */
  readonly dedupeMembers?: boolean;
  /**
   * Called with every decoded string token in text order, member names and string values alike, decoded
   * exactly as JSON.parse decodes it. Makes the scan decode. It may throw to abort the scan; the exception
   * propagates unchanged and the scanner must be reset() before it is reused.
   */
  readonly visit?: (decoded: string, kind: JsonStringKind) => void;
}

const TOP = 0, AFTER_TOP = 1, ARR_FIRST = 2, ARR_NEXT = 3, ARR_ELEM = 4, OBJ_FIRST = 5, OBJ_NAME = 6,
  OBJ_COLON = 7, OBJ_VALUE = 8, OBJ_NEXT = 9, STR = 10, STR_ESC = 11, STR_HEX = 12,
  NUM_MINUS = 13, NUM_ZERO = 14, NUM_INT = 15, NUM_DOT = 16, NUM_FRAC = 17, NUM_E = 18, NUM_ESIGN = 19, NUM_EXP = 20,
  LIT = 21;
const KIND_ARRAY = 1, KIND_OBJECT = 2;

/**
 * The incremental JSON tokenizer: a state machine over BYTES with an explicit container stack, so its
 * work is linear in the input and its container state is bounded by `maxDepth`. `push(chunk)` examines each byte
 * once and carries its state across chunks (a UTF-8 sequence split between two chunks included);
 * `finish()` completes the state at end of input. It never splits lines: the caller does, and calls
 * `finish()` then `reset()` between lines. It validates the JSON grammar exactly as JSON.parse does
 * (no leading zeros, no trailing commas, no raw control characters in a string, no bytes after the
 * top-level value, no BOM).
 *
 * Without `dedupeMembers`, `visit` or `maxStringUnits` the scan is STRUCTURAL: bytes >= 0x80 occur only
 * inside strings and are skipped unexamined, and no string is decoded. With any of them it decodes
 * strings (UTF-8, and surrogate code points written as 3-byte sequences, which is how a lone surrogate
 * of a JS string is fed) and validates the UTF-8.
 *
 * A violation is sticky: once `push` or `finish` returns anything but "ok" the scanner examines no more
 * bytes until `reset()`.
 */
export class JsonLineScanner {
  private state = TOP;
  private depth = 0;
  private nodes = 0;
  private units = 0;
  private lineBytes = 0;
  private examined = 0;
  private failed: JsonScanResult | undefined;
  private reason: JsonOverBound | undefined;
  private readonly kinds: Uint8Array;
  private readonly names: Array<Set<string> | undefined>;
  private readonly decode: boolean;
  private readonly dedupe: boolean;
  private readonly visit: ((decoded: string, kind: JsonStringKind) => void) | undefined;
  private readonly maxDepth: number;
  private readonly maxNodes: number;
  private readonly maxBytes: number;
  private readonly maxUnits: number;
  // the string being read
  private strIsName = false;
  private strWant = false;
  private hex = 0;
  private hexLeft = 0;
  private need = 0;
  private cp = 0;
  private min = 0;
  private buf = new Uint16Array(256);
  private bufLen = 0;
  // the literal being read
  private lit = "";
  private litAt = 0;

  constructor(options: JsonScanOptions) {
    this.maxDepth = options.maxDepth;
    this.maxNodes = options.maxNodes;
    this.maxBytes = options.maxBytes ?? Infinity;
    this.maxUnits = options.maxStringUnits ?? Infinity;
    this.dedupe = options.dedupeMembers === true;
    this.visit = options.visit;
    this.decode = this.dedupe || this.visit !== undefined || options.maxStringUnits !== undefined;
    this.kinds = new Uint8Array(options.maxDepth);
    this.names = this.dedupe ? Array.from({ length: options.maxDepth }, (): Set<string> | undefined => undefined) : [];
  }

  /** Bytes examined over the scanner's whole life; `reset()` does not clear it. The work counter of a linear-work test. */
  get bytesExamined(): number {
    return this.examined;
  }

  /** The limit an `over_bound` result passed; undefined otherwise. */
  get overBound(): JsonOverBound | undefined {
    return this.reason;
  }

  /**
   * Nothing but JSON whitespace (space and tab; a caller that splits lines never feeds a terminator) has
   * been pushed since the last `reset()`, and nothing has failed: an empty line or a blank one. Whether
   * such a line is acceptable is the caller's call, because `finish()` reports it as `syntax` (empty input
   * is no value). Any other byte moves the scanner off its start state or fails it, so this stays false.
   */
  get blank(): boolean {
    return this.failed === undefined && this.state === TOP;
  }

  /** Start a new line: clears the value state and the per-line counters, keeps `bytesExamined`. */
  reset(): void {
    this.state = TOP;
    this.depth = 0;
    this.nodes = 0;
    this.units = 0;
    this.lineBytes = 0;
    this.failed = undefined;
    this.reason = undefined;
    this.need = 0;
    this.bufLen = 0;
    if (this.dedupe) this.names.fill(undefined);
  }

  private after(): number {
    return this.depth === 0 ? AFTER_TOP : this.kinds[this.depth - 1] === KIND_ARRAY ? ARR_NEXT : OBJ_NEXT;
  }

  /** Append one decoded UTF-16 unit; false once the string budget is spent. */
  private put(unit: number): boolean {
    if (++this.units > this.maxUnits) return false;
    if (this.strWant) {
      if (this.bufLen === this.buf.length) {
        const grown = new Uint16Array(this.buf.length * 2);
        grown.set(this.buf);
        this.buf = grown;
      }
      this.buf[this.bufLen++] = unit;
    }
    return true;
  }

  private text(): string {
    let out = "";
    for (let at = 0; at < this.bufLen; at += 4096) {
      out += String.fromCharCode.apply(null, this.buf.subarray(at, Math.min(at + 4096, this.bufLen)) as unknown as number[]);
    }
    return out;
  }

  private startString(isName: boolean): void {
    this.state = STR;
    this.strIsName = isName;
    this.strWant = this.decode && (this.visit !== undefined || (isName && this.dedupe));
    this.bufLen = 0;
    this.need = 0;
  }

  /** A string token ended; returns the violation it caused, if any, and the state after it. */
  private endString(): JsonScanResult {
    const isName = this.strIsName;
    if (this.strWant) {
      const decoded = this.text();
      this.visit?.(decoded, isName ? "name" : "value");
      if (isName && this.dedupe) {
        const seen = this.names[this.depth - 1]!;
        if (seen.has(decoded)) return "duplicate_member";
        seen.add(decoded);
      }
    }
    this.state = isName ? OBJ_COLON : this.after();
    return "ok";
  }

  private fail(result: JsonScanResult, reason?: JsonOverBound): JsonScanResult {
    this.failed = result;
    this.reason = reason;
    return result;
  }

  /**
   * Examine one chunk. Returns "ok" while no limit, duplicate or syntax violation has been seen; a
   * violation is returned (and stays returned) at the first byte that causes it. "ok" is NOT a
   * complete value: call `finish()` at end of input.
   */
  push(chunk: Uint8Array): JsonScanResult {
    if (this.failed !== undefined) return this.failed;
    let n = chunk.length;
    let capped = false;
    if (n > this.maxBytes - this.lineBytes) {
      n = Math.max(0, this.maxBytes - this.lineBytes);
      capped = true;
    }
    let i = 0;
    let state = this.state;
    let result: JsonScanResult = "ok";
    let over: JsonOverBound | undefined;
    try {
      while (i < n) {
        if (state === STR) {
          if (!this.decode) {
            while (i < n) {
              const c = chunk[i]!;
              if (c === 0x22 || c === 0x5c || c < 0x20) break;
              i++;
            }
            if (i >= n) break;
            const c = chunk[i++]!;
            if (c === 0x5c) state = STR_ESC;
            else if (c === 0x22) {
              state = this.strIsName ? OBJ_COLON : this.after();
            } else { result = "syntax"; break; }
            continue;
          }
          const c = chunk[i++]!;
          if (this.need > 0) {
            if ((c & 0xc0) !== 0x80) { result = "syntax"; break; }
            this.cp = (this.cp << 6) | (c & 0x3f);
            if (--this.need === 0) {
              const cp = this.cp;
              if (cp < this.min || cp > 0x10ffff) { result = "syntax"; break; }
              if (cp >= 0x10000) {
                const v = cp - 0x10000;
                if (!this.put(0xd800 + (v >> 10)) || !this.put(0xdc00 + (v & 0x3ff))) { result = "over_bound"; over = "string"; break; }
              } else if (!this.put(cp)) { result = "over_bound"; over = "string"; break; }
            }
            continue;
          }
          if (c === 0x22) {
            result = this.endString();
            if (result !== "ok") break;
            state = this.state;
          } else if (c === 0x5c) state = STR_ESC;
          else if (c < 0x20) { result = "syntax"; break; }
          else if (c < 0x80) {
            if (!this.put(c)) { result = "over_bound"; over = "string"; break; }
          } else if (c >= 0xc2 && c <= 0xdf) { this.need = 1; this.cp = c & 0x1f; this.min = 0x80; }
          else if (c >= 0xe0 && c <= 0xef) { this.need = 2; this.cp = c & 0x0f; this.min = 0x800; }
          else if (c >= 0xf0 && c <= 0xf4) { this.need = 3; this.cp = c & 0x07; this.min = 0x10000; }
          else { result = "syntax"; break; }
          continue;
        }
        const b = chunk[i]!;
        if (state === STR_ESC) {
          i++;
          let unit = -1;
          if (b === 0x22 || b === 0x5c || b === 0x2f) unit = b;
          else if (b === 0x62) unit = 8;
          else if (b === 0x66) unit = 12;
          else if (b === 0x6e) unit = 10;
          else if (b === 0x72) unit = 13;
          else if (b === 0x74) unit = 9;
          else if (b === 0x75) { state = STR_HEX; this.hex = 0; this.hexLeft = 4; continue; }
          else { result = "syntax"; break; }
          state = STR;
          if (this.decode && !this.put(unit)) { result = "over_bound"; over = "string"; break; }
          continue;
        }
        if (state === STR_HEX) {
          i++;
          let d: number;
          if (b >= 0x30 && b <= 0x39) d = b - 0x30;
          else if (b >= 0x61 && b <= 0x66) d = b - 0x57;
          else if (b >= 0x41 && b <= 0x46) d = b - 0x37;
          else { result = "syntax"; break; }
          this.hex = (this.hex << 4) | d;
          if (--this.hexLeft === 0) {
            state = STR;
            if (this.decode && !this.put(this.hex)) { result = "over_bound"; over = "string"; break; }
          }
          continue;
        }
        if (state >= NUM_MINUS && state <= NUM_EXP) {
          const digit = b >= 0x30 && b <= 0x39;
          const exp = b === 0x65 || b === 0x45;
          if (state === NUM_MINUS) {
            if (!digit) { i++; result = "syntax"; break; }
            state = b === 0x30 ? NUM_ZERO : NUM_INT;
          } else if (state === NUM_DOT) {
            if (!digit) { i++; result = "syntax"; break; }
            state = NUM_FRAC;
          } else if (state === NUM_E) {
            if (b === 0x2b || b === 0x2d) state = NUM_ESIGN;
            else if (digit) state = NUM_EXP;
            else { i++; result = "syntax"; break; }
          } else if (state === NUM_ESIGN) {
            if (!digit) { i++; result = "syntax"; break; }
            state = NUM_EXP;
          } else if (state === NUM_ZERO && digit) {
            i++; result = "syntax"; break;
          } else if (state !== NUM_EXP && state !== NUM_FRAC && b === 0x2e) {
            state = NUM_DOT;
          } else if (state !== NUM_EXP && exp) {
            state = NUM_E;
          } else if (digit && state !== NUM_ZERO) {
            // more digits of the integer, fraction or exponent
          } else {
            // The number ended; this same byte is dispatched again in the state after a value.
            state = this.after();
            continue;
          }
          i++;
          continue;
        }
        if (state === LIT) {
          i++;
          if (b !== this.lit.charCodeAt(this.litAt)) { result = "syntax"; break; }
          if (++this.litAt === this.lit.length) state = this.after();
          continue;
        }
        i++;
        if (b === 0x20 || b === 0x0a || b === 0x0d || b === 0x09) continue;
        if (state === TOP || state === ARR_FIRST || state === ARR_ELEM || state === OBJ_VALUE) {
          if (b === 0x5d && state === ARR_FIRST) {
            this.depth--;
            state = this.after();
            continue;
          }
          if (++this.nodes > this.maxNodes) { result = "over_bound"; over = "nodes"; break; }
          if (b === 0x7b || b === 0x5b) {
            if (this.depth >= this.maxDepth) { result = "over_bound"; over = "depth"; break; }
            const object = b === 0x7b;
            this.kinds[this.depth] = object ? KIND_OBJECT : KIND_ARRAY;
            if (object && this.dedupe) this.names[this.depth] = new Set();
            this.depth++;
            state = object ? OBJ_FIRST : ARR_FIRST;
          } else if (b === 0x22) {
            this.startString(false);
            state = STR;
          } else if (b === 0x2d) state = NUM_MINUS;
          else if (b >= 0x30 && b <= 0x39) state = b === 0x30 ? NUM_ZERO : NUM_INT;
          else if (b === 0x74) { this.lit = "true"; this.litAt = 1; state = LIT; }
          else if (b === 0x66) { this.lit = "false"; this.litAt = 1; state = LIT; }
          else if (b === 0x6e) { this.lit = "null"; this.litAt = 1; state = LIT; }
          else { result = "syntax"; break; }
          continue;
        }
        if (state === OBJ_FIRST || state === OBJ_NAME) {
          if (b === 0x22) { this.startString(true); state = STR; continue; }
          if (b === 0x7d && state === OBJ_FIRST) {
            this.depth--;
            if (this.dedupe) this.names[this.depth] = undefined;
            state = this.after();
            continue;
          }
          result = "syntax";
          break;
        }
        if (state === OBJ_COLON) {
          if (b !== 0x3a) { result = "syntax"; break; }
          state = OBJ_VALUE;
          continue;
        }
        if (state === ARR_NEXT || state === OBJ_NEXT) {
          if (b === 0x2c) state = state === ARR_NEXT ? ARR_ELEM : OBJ_NAME;
          else if (b === (state === ARR_NEXT ? 0x5d : 0x7d)) {
            this.depth--;
            if (this.dedupe) this.names[this.depth] = undefined;
            state = this.after();
          } else { result = "syntax"; break; }
          continue;
        }
        // AFTER_TOP: only whitespace may follow the top-level value.
        result = "syntax";
        break;
      }
    } finally {
      this.state = state;
      this.examined += i;
      this.lineBytes += i;
    }
    if (result !== "ok") return this.fail(result, over);
    if (capped) return this.fail("over_bound", "bytes");
    return "ok";
  }

  /**
   * End of input. A pending top-level number is complete (`12` at EOF is a value); a literal completes
   * on its last byte, so a pending literal is a truncation; an unclosed container, a dangling comma or
   * colon, an open string and empty input are `syntax`.
   */
  finish(): JsonScanResult {
    if (this.failed !== undefined) return this.failed;
    const s = this.state;
    if (this.depth === 0 && (s === NUM_ZERO || s === NUM_INT || s === NUM_FRAC || s === NUM_EXP)) {
      this.state = AFTER_TOP;
      return "ok";
    }
    return s === AFTER_TOP ? "ok" : this.fail("syntax");
  }
}

/** A JS string that holds an unpaired surrogate, which Buffer.from(…, "utf8") would replace. */
const LONE_SURROGATE = /[\ud800-\udbff](?![\udc00-\udfff])|(?<![\ud800-\udbff])[\udc00-\udfff]/;

/** UTF-8 of `text`, with an unpaired surrogate written as its own 3-byte sequence so that decoding it returns the same unit. */
function textBytes(text: string): Uint8Array {
  if (!LONE_SURROGATE.test(text)) return Buffer.from(text, "utf8");
  const out = new Uint8Array(text.length * 3);
  let n = 0;
  for (let i = 0; i < text.length; i++) {
    let c = text.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff && i + 1 < text.length) {
      const d = text.charCodeAt(i + 1);
      if (d >= 0xdc00 && d <= 0xdfff) { c = 0x10000 + ((c - 0xd800) << 10) + (d - 0xdc00); i++; }
    }
    if (c < 0x80) out[n++] = c;
    else if (c < 0x800) { out[n++] = 0xc0 | (c >> 6); out[n++] = 0x80 | (c & 0x3f); }
    else if (c < 0x10000) { out[n++] = 0xe0 | (c >> 12); out[n++] = 0x80 | ((c >> 6) & 0x3f); out[n++] = 0x80 | (c & 0x3f); }
    else {
      out[n++] = 0xf0 | (c >> 18); out[n++] = 0x80 | ((c >> 12) & 0x3f);
      out[n++] = 0x80 | ((c >> 6) & 0x3f); out[n++] = 0x80 | (c & 0x3f);
    }
  }
  return out.subarray(0, n);
}

/**
 * Scan a whole JSON text with a fresh JsonLineScanner. It never builds a value. Returns `ok` only for
 * exactly one JSON value (surrounding whitespace allowed) within the limits and, with `dedupeMembers`,
 * with no repeated decoded member name in any one object; bytes after the value are `syntax`.
 */
export function scanJsonText(text: string, options: JsonScanOptions): JsonScanResult {
  const scanner = new JsonLineScanner(options);
  const result = scanner.push(textBytes(text));
  return result === "ok" ? scanner.finish() : result;
}
