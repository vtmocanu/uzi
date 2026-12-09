// Bounds and verdict types for the eval trial base preflight (GitCache.evalBaseSupported) and the
// artifact capture that consumes its admission (GitCache.captureEvalArtifact). The base tree is
// bounded by the ceilings below; the changed content stays under the fixed small limits in git.ts.

/** Production ceilings on the BASE tree only. A test shrinks them through GitCacheOptions.evalBaseBounds. */
export const EVAL_BASE_CEILINGS = {
  /** Leaf entries (files and symlinks) in the base tree. */
  leaves: 65_536,
  /**
   * Bytes of the `ls-tree -r -t -z` listing, directory records included. It also sizes the capture's check-attr
   * cap, 6 x (listing + 2 MiB) per stream. Measured (#5090): with both streams near that cap inside a capture at
   * the leaf and blob ceilings, Node grew by up to 638 MiB at a 6 MiB listing and 489 MiB at 4 MiB (budget 512 MiB).
   */
  listingBytes: 4 * 1024 * 1024,
  /**
   * Sum over base leaf paths of the blob size behind each path (a blob shared by two paths counts twice).
   * Measured (#5090) on a 4-CPU host: a cold grade of a 65,536-leaf tree with a 6 MiB listing took about 25 s at
   * 512 MiB and about 34 s at 1 GiB, against a 30 s local budget (the reconstruction limit is 120 s).
   */
  blobBytes: 512 * 1024 * 1024,
} as const;

/** Largest single file the staging reader will hold in one Buffer. */
export const EVAL_FILE_BUFFER_LIMIT = 128 * 1024 * 1024;

/** The resolved base bounds one GitCache enforces. */
export type EvalBaseCeilings = {
  readonly leaves: number;
  readonly listingBytes: number;
  readonly blobBytes: number;
  readonly fileBufferBytes: number;
};

export type EvalBaseRefusalKind =
  | "gitlink"
  | "unsupported_entry"
  | "leaf_count"
  | "listing_bytes"
  | "tree_bytes"
  | "file_bytes"
  | "attribute_bytes";

/**
 * Why a base cannot be staged. `value` is what was measured and `limit` the bound it crossed
 * (0 for the entry kinds, where any occurrence refuses). `lowerBound` marks a value that stopped
 * at the bound because the producer was cut off, or, for `unsupported_entry`, attribute output that
 * stopped decoding at its first invalid field, so the true value is at least `value`. `stream`
 * names the output stream that overflowed for `attribute_bytes`.
 */
export type EvalBaseRefusal = {
  kind: EvalBaseRefusalKind;
  value: number;
  limit: number;
  lowerBound: boolean;
  stream?: "stdout" | "stderr";
};

/**
 * The run-feed status line for a refused base. It is built from the closed kind, the closed stream
 * name and two integers only, so no path, object name or other repository text can enter it. A
 * refusal measured as a lower bound reads "at least"; the entry kinds (limit 0) read the same way,
 * their value being the number of refused entries (at least 1 for undecodable attribute output).
 */
export function evalBaseRefusalText(refusal: EvalBaseRefusal): string {
  const integer = (n: number) => String(Number.isSafeInteger(n) ? n : 0);
  const stream = refusal.stream === "stdout" || refusal.stream === "stderr" ? ` (${refusal.stream})` : "";
  const measured = `${refusal.lowerBound === true ? "at least " : ""}${integer(refusal.value)}`;
  return `eval base refused before any model call (unsupported_base): ${refusal.kind}${stream} ${measured} exceeds limit ${integer(refusal.limit)}`;
}

/**
 * What the preflight measured, carried to the capture so it can size its own limits from the same
 * base and prove the base listing it stages is the one that was admitted (`listingDigest` is the
 * sha256 hex of the exact listing bytes).
 */
export type EvalBaseAdmission = {
  base: string;
  leaves: number;
  listingBytes: number;
  blobBytes: number;
  listingDigest: string;
};

export type EvalBaseVerdict =
  | { supported: true; admission: EvalBaseAdmission }
  | ({ supported: false } & EvalBaseRefusal);
