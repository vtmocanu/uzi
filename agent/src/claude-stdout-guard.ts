// PRD #4322 D33 (M2b): the structural bound on the provider-bound Claude checker's RAW stdout, applied
// before the Claude Agent SDK decodes a single byte of it.
//
// What the SDK does with the child's stdout (ProcessTransport.readMessages, sdk.mjs): it reads
// `process.stdout` once, right after `spawnClaudeCodeProcess` returns, wraps it in
// `readline.createInterface({ input })`, skips every line whose `trim()` is empty, and JSON.parses the
// rest. Readline splits on LF, CRLF, a lone CR, and also on U+2028 and U+2029 (Node's readline line-ending
// pattern, pinned by a test), delivers a final unterminated line at 'end', closes
// when the child emits 'error', and drops its input listeners when it closes. A line that fails JSON.parse
// is logged ("Non-JSON stdout") and skipped. Neither the length of a line nor the nesting of a value is
// bounded anywhere on that path, so one hostile line is a memory and CPU cost paid before any frame check.
//
// ClaudeStdoutGuard sits between the child's stdout and that reader. It is a Transform that cuts the byte
// stream into lines at LF, CRLF and a lone CR, runs every line through the structural JsonLineScanner
// (CLAUDE_STDOUT_LINE_LIMITS: depth, node count and a 4 MiB line cap, no decoding), and forwards a line
// only when its scan is `ok`. Anything else (a syntax error, bytes after the top-level value, a violated
// limit, a truncated final line) is REFUSED, never forwarded, and destroys the guard.
//
// The guard does NOT cut at U+2028 and U+2029, where readline does: the scanner would take those bytes
// (E2 80 A8 and E2 80 A9) for the inside of a string, and readline would then split that one scanned line
// into several, each parsed with no bound. So a line holding either raw sequence anywhere, split across
// chunks or not, is refused as `line_separator`. The CLI escapes both characters in the JSON it writes, so
// no frame of the CLI is refused for this.
//
//   - Linear work. The scanner examines each byte of a line once, across chunks, and the line splitter
//     finds terminators with native searches that never rescan: work does not depend on how the child's
//     stdout is chunked.
//   - Bounded memory. A line that has not ended yet is copied into ONE growable buffer that doubles up to
//     the cap, so memory does not depend on the chunk count. A chunk is scanned before it is copied, so
//     the scanner refuses inside the chunk that crosses the cap and at most the cap is ever held. A line
//     that spanned chunks is handed on as a right-sized COPY and the buffer is reused for the next line
//     (one that grew past RETAIN_CAPACITY is dropped), so what a paused consumer pins is about the bytes
//     it was handed, not a buffer per line; for the instant of the copy a line near the cap exists twice.
//     A line that sits whole in one chunk is handed on as a slice of that chunk, uncopied: what it pins is
//     the chunk.
//   - Backpressure. `_transform` finishes only after `push`, under the default high-water marks, so `pipe`
//     pauses the child's stdout while a consumer that PAUSES is not reading, and the guard then holds about
//     a high-water mark on each side. A consumer that drains eagerly into a queue of its own (the real SDK
//     does) is not slowed by this: the guard bounds each line, not the number of frames that queue holds.
//   - Lifecycle. The guard keeps its OWN 'error' listener for its whole life (readline drops its own when
//     it closes), so no error it raises can be unhandled. It is destroyed with an error ONLY for a refusal,
//     a child stdout 'error' or the owner's abort, and on every exit path it unpipes the child, removes
//     every listener it attached to the abort signal and to the child's stdout (but for the 'close' recorder
//     described below), and releases its buffer.
//     The child's stdout outlives the guard until the child exits and drains, so the guard leaves a no-op
//     'error' listener on it until it has EMITTED 'close' (a listener added in the constructor records that):
//     a late stdout error is then not an uncaught exception. The stream's own `closed` flag cannot stand in for
//     that record: Node sets it when the stream is destroyed, one tick BEFORE it emits the destroy error, so a
//     stdout destroyed with an error and a guard destroyed in the same synchronous segment would leave that
//     error with no listener at all.
//     It never kills anything and never aborts anything itself: the owner's `onRefusal` does that.
//
// Terminated lines are forwarded with a single LF whatever terminator they arrived with, and none holds a
// U+2028 or U+2029, so the reader downstream splits exactly where this guard did. An unterminated final
// line is forwarded as it is, and only at the end of the child's stdout, when its scan is `ok`: readline
// delivers it at 'end', and a destroyed guard emits no 'end', so an unscanned or invalid partial line never
// reaches the SDK.

import { Transform, type Readable, type TransformCallback } from "node:stream";
import { CLAUDE_STDOUT_LINE_LIMITS, JsonLineScanner, type JsonOverBound, type JsonScanResult } from "./bounded-json.js";

const LF = 0x0a;
const CR = 0x0d;
/** The smallest line buffer: a short line costs one small allocation, a long one doubles from here. */
const MIN_LINE_CAPACITY = 1024;
/** A line buffer larger than this is dropped once its line is out, so an idle guard keeps at most this much. */
const RETAIN_CAPACITY = 64 * 1024;
/** The scanner's line cap. The buffer holds at most this many bytes of a line, plus the LF of a forwarded one. */
const LINE_CAP = CLAUDE_STDOUT_LINE_LIMITS.maxBytes!;

/** Why a line was refused. A fixed vocabulary: never any of the line. */
export type StdoutRefusal = "syntax" | "line_separator" | `over_bound:${JsonOverBound}`;

/** Counters of one guard, for the TEST-ONLY hook of ClaudeCrossCheck (`stdoutGuardForTest`). */
export interface StdoutGuardStats {
  /** Bytes received from the child's stdout. */
  readonly bytesIn: number;
  /** Bytes the scanner examined. Line terminators are not scanned, so this is `bytesIn` minus them. */
  readonly bytesExamined: number;
  /** Bytes of the unfinished line the guard holds right now, and the most it ever held. */
  readonly heldBytes: number;
  readonly heldBytesMax: number;
  /** Capacity of the line buffer right now (0 when none is held), and the largest it ever was. */
  readonly capacity: number;
  readonly capacityMax: number;
  /** Line buffers held right now (0 or 1), and the most it ever held at once. */
  readonly lineBuffers: number;
  readonly lineBuffersMax: number;
  /** Line buffers allocated in all: a doubling buffer allocates about log2(cap) of them for one long line. */
  readonly allocations: number;
  /** Bytes the native LF and CR searches covered, from where each began to where it stopped: work is linear when this stays within twice `bytesIn`. */
  readonly searchedBytes: number;
}

const refusalOf = (result: JsonScanResult, over: JsonOverBound | undefined): StdoutRefusal =>
  result === "over_bound" && over !== undefined ? `over_bound:${over}` : "syntax";

export class ClaudeStdoutGuard extends Transform {
  private readonly scanner = new JsonLineScanner(CLAUDE_STDOUT_LINE_LIMITS);
  private line: Buffer | undefined;
  private lineLen = 0;
  /** The previous chunk ended with a CR: an LF at the start of this one belongs to that CRLF. */
  private sawCR = false;
  private bytesIn = 0;
  private heldMax = 0;
  private capacityMax = 0;
  private buffersMax = 0;
  private allocated = 0;
  private searched = 0;
  /** Of the line so far: 0 none, 1 the last byte is E2, 2 the last two are E2 80. The head of a U+2028 or U+2029 split across chunks. */
  private separatorState = 0;

  private readonly onSourceError = (error: unknown): void => { this.destroy(error instanceof Error ? error : new Error("cross-check stdout stream failed")); };
  private readonly onAbort = (): void => { this.destroy(new Error("cross-check stdout stream aborted")); };
  /** Parked on the child's stdout after the guard is gone, until that stdout has emitted 'close'. */
  private readonly parkedError = (): void => {};
  /** The child's stdout has EMITTED 'close'. Not its `closed` flag: that is set when the stream is destroyed, one tick before a destroy error and 'close' are emitted. */
  private sourceClosed = false;
  /** On the child's stdout from the constructor: records the 'close' and, if the guard parked its no-op 'error' listener by then, takes it off again. */
  private readonly onSourceClose = (): void => {
    this.sourceClosed = true;
    this.source.off("error", this.parkedError);
    this.source.off("close", this.onSourceClose);
  };

  /**
   * @param source The child's stdout. The guard pipes it and, on every exit path, unpipes it again.
   * @param signal The checker's LOCAL abort signal: aborting it destroys the guard.
   * @param onRefusal Called once, after the guard is destroyed, with the reason a line was refused. It is
   *   the owner's to record the refusal and abort; the guard does neither itself.
   */
  constructor(private readonly source: Readable, private readonly signal: AbortSignal, private readonly onRefusal: (reason: StdoutRefusal) => void) {
    super();
    // For the guard's whole life: the reader's own listener goes away when it closes, and an 'error' with
    // no listener at all would be an uncaught exception.
    this.on("error", () => {});
    source.on("error", this.onSourceError);
    source.on("close", this.onSourceClose);
    signal.addEventListener("abort", this.onAbort, { once: true });
    source.pipe(this);
    if (signal.aborted) this.onAbort();
  }

  get stats(): StdoutGuardStats {
    return {
      bytesIn: this.bytesIn, bytesExamined: this.scanner.bytesExamined, heldBytes: this.lineLen, heldBytesMax: this.heldMax,
      capacity: this.line?.length ?? 0, capacityMax: this.capacityMax, lineBuffers: this.line ? 1 : 0,
      lineBuffersMax: this.buffersMax, allocations: this.allocated, searchedBytes: this.searched,
    };
  }

  override _transform(chunk: Buffer, _encoding: BufferEncoding, callback: TransformCallback): void {
    this.bytesIn += chunk.length;
    const refusal = this.consume(chunk);
    if (refusal !== undefined) this.refuse(refusal);
    callback();
  }

  /** The end of the child's stdout: readline emits an unterminated final line, so does the guard, once it has scanned it. */
  override _flush(callback: TransformCallback): void {
    if (this.lineLen > 0) {
      const verdict = this.scanner.blank ? "ok" : this.scanner.finish();
      if (verdict !== "ok") this.refuse(refusalOf(verdict, this.scanner.overBound));
      else this.push(this.takeLine(false));
    }
    callback();
  }

  /**
   * Every exit path: the buffer is released, the child is unpiped and none of the guard's listeners stays on the signal. The
   * child's stdout is live until the child exits, so it keeps a no-op 'error' listener, in place of the guard's own, until it has
   * EMITTED 'close' (`onSourceClose`, listening since the constructor, takes it off then). It is parked unless that 'close' has been
   * seen: a stdout destroyed with an error is already `closed` in the same synchronous segment, one tick before it emits that error.
   * A stdout whose 'close' was emitted before the guard was constructed keeps the 'error' and 'close' listeners for good: both are idle, on a stream that emits nothing more.
   */
  override _destroy(error: Error | null, callback: (error?: Error | null) => void): void {
    this.line = undefined;
    this.lineLen = 0;
    this.source.unpipe(this);
    this.source.off("error", this.onSourceError);
    if (!this.sourceClosed) this.source.on("error", this.parkedError);
    this.signal.removeEventListener("abort", this.onAbort);
    callback(error);
  }

  private refuse(reason: StdoutRefusal): void {
    this.destroy(new Error(`cross-check stdout refused: ${reason}`));
    try { this.onRefusal(reason); } catch { /* the owner's bookkeeping must not undo the destroy */ }
  }

  /** Split `chunk` into lines the way readline does, scan each, and forward the ones that pass. Undefined, or why a line was refused. */
  private consume(chunk: Buffer): StdoutRefusal | undefined {
    const n = chunk.length;
    // The next LF and CR at or after `pos`: -2 not looked for yet, -1 none left in this chunk. Each is
    // searched again only once `pos` has passed it, so a chunk of many lines costs one pass per terminator.
    let lf = -2;
    let cr = -2;
    let pos = 0;
    while (pos < n) {
      if (this.sawCR) {
        this.sawCR = false;
        if (chunk[pos] === LF) { pos++; continue; }
      }
      if (lf !== -1 && lf < pos) lf = this.searchFrom(chunk, LF, pos);
      if (cr !== -1 && cr < pos) cr = this.searchFrom(chunk, CR, pos);
      const end = lf === -1 ? cr : cr === -1 ? lf : Math.min(lf, cr);
      if (end === -1) return this.hold(chunk.subarray(pos));
      let next = end + 1;
      if (chunk[end] === CR) {
        if (next < n) { if (chunk[next] === LF) next++; } else this.sawCR = true;
      }
      const refusal = this.endLine(chunk, pos, end);
      if (refusal !== undefined) return refusal;
      pos = next;
    }
    return undefined;
  }

  /** The native search for `byte` from `from`, counted: the work counter of a linear-work test. */
  private searchFrom(chunk: Buffer, byte: number, from: number): number {
    const at = chunk.indexOf(byte, from);
    this.searched += (at === -1 ? chunk.length : at + 1) - from;
    return at;
  }

  /** Part of a line, with no terminator in it: scan it, then keep it. */
  private hold(segment: Buffer): StdoutRefusal | undefined {
    const refusal = this.scan(segment);
    if (refusal !== undefined) return refusal;
    this.copyIn(segment);
    return undefined;
  }

  /** The checks of one segment of a line: no raw U+2028 or U+2029 (readline would split the line there), then the structural scan. */
  private scan(segment: Buffer): StdoutRefusal | undefined {
    if (this.hasLineSeparator(segment)) return "line_separator";
    const scanned = this.scanner.push(segment);
    return scanned === "ok" ? undefined : refusalOf(scanned, this.scanner.overBound);
  }

  /** Whether the line so far, with `segment` appended, holds E2 80 A8 or E2 80 A9: one pass over the segment, however the line was chunked. */
  private hasLineSeparator(segment: Buffer): boolean {
    let state = this.separatorState;
    for (let i = 0; i < segment.length; i++) {
      const byte = segment[i]!;
      if (state === 2 && (byte === 0xa8 || byte === 0xa9)) return true;
      state = byte === 0xe2 ? 1 : state === 1 && byte === 0x80 ? 2 : 0;
    }
    this.separatorState = state;
    return false;
  }

  /** `chunk[from, to)` is the last part of a line whose terminator is `chunk[to]`. */
  private endLine(chunk: Buffer, from: number, to: number): StdoutRefusal | undefined {
    const segment = chunk.subarray(from, to);
    if (segment.length > 0) {
      const refusal = this.scan(segment);
      if (refusal !== undefined) return refusal;
    }
    // A blank line is not a value, and the SDK skips it: it passes. Anything else must be exactly one.
    const verdict = this.scanner.blank ? "ok" : this.scanner.finish();
    if (verdict !== "ok") return refusalOf(verdict, this.scanner.overBound);
    if (this.lineLen === 0 && chunk[to] === LF) {
      // The whole line sits in this chunk: forward it with its own LF, uncopied.
      this.push(chunk.subarray(from, to + 1));
    } else if (this.lineLen === 0) {
      if (segment.length > 0) this.push(segment);
      this.push(Buffer.from([LF]));
    } else {
      this.copyIn(segment);
      this.ensureCapacity(this.lineLen + 1);
      this.push(this.takeLine(true));
    }
    this.scanner.reset();
    this.separatorState = 0;
    return undefined;
  }

  private copyIn(segment: Buffer): void {
    const need = this.lineLen + segment.length;
    if (need === 0) return;
    this.ensureCapacity(need);
    segment.copy(this.line!, this.lineLen);
    this.lineLen = need;
    if (need > this.heldMax) this.heldMax = need;
  }

  /** Grow the one line buffer to hold `need` bytes: doubling, never past the cap (plus the LF of a forwarded line). */
  private ensureCapacity(need: number): void {
    const have = this.line?.length ?? 0;
    if (need <= have) return;
    let next = Math.max(MIN_LINE_CAPACITY, have * 2);
    while (next < need) next *= 2;
    const grown = Buffer.allocUnsafeSlow(Math.min(next, LINE_CAP + 1));
    if (this.line) this.line.copy(grown, 0, 0, this.lineLen);
    this.line = grown;
    this.allocated++;
    if (grown.length > this.capacityMax) this.capacityMax = grown.length;
    this.buffersMax = Math.max(this.buffersMax, 1);
  }

  /**
   * Hand the held line to the stream (its LF appended, or not) as a copy of exactly its length: the stream keeps the copy
   * and the one line buffer serves the next line. A buffer that grew past RETAIN_CAPACITY is not kept.
   */
  private takeLine(withLf: boolean): Buffer {
    const line = this.line!;
    if (withLf) line[this.lineLen] = LF;
    const out = Buffer.from(line.subarray(0, this.lineLen + (withLf ? 1 : 0)));
    this.lineLen = 0;
    if (line.length > RETAIN_CAPACITY) this.line = undefined;
    return out;
  }
}
