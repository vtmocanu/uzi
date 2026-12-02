// PRD #974 M2 (load-bearing security): the pure, I/O-free helpers behind the finalize
// pre-push secret scan. Shaped like ci-config-guard.ts — this module parses/decides only;
// the caller (git.ts secretScanRange) runs gitleaks and does every read/write.
//
// WHY a liveness gate at all: gitleaks prints "no leaks found" and exits 0 on an
// UNRESOLVED or EMPTY commit range (a bad `--log-opts`, a base that does not resolve), so a
// clean verdict is MEANINGLESS unless we also prove the scan actually walked the commits the
// push carries. scanIsTrustworthy is that proof; the caller fails OPEN (relies on the GH013
// remote backstop) when it is false, and only acts on findings when it is true.

/**
 * How a finding's `commit` was decided (issue #4918, diagnostics only). The commit is not always
 * the commit that introduced the literal, so a surface that names it says which kind it is:
 *  - `commit_hit`: the exact-value scan found the literal in that commit object itself.
 *  - `object_history`: the first commit `git log -m --reverse --find-object` lists for the matching
 *    blob or tree. Not necessarily the introducer: it can be a commit that deletes or merges the object.
 *  - `scanned_tip`: no history lookup answered (empty log, error, timeout, deadline spent), so the finding
 *    names the scanned tip and the introducing commit is unknown.
 *  - `path_change`: the path pass; a commit whose diff lists the path. The introducing commit is unknown.
 *  - `detector_commit`: gitleaks reported this commit itself, or the finding is on the added lines of one merge
 *    commit's own contribution (fed to `gitleaks stdin`, which reports no commit), so that merge is the commit.
 * Decided by provenance where the commit is chosen, never by comparing it to the tip.
 */
export type FindingAttribution = "commit_hit" | "object_history" | "scanned_tip" | "path_change" | "detector_commit";

/** One gitleaks finding, narrowed to the fields the finalize path needs. Parsed from
 *  gitleaks' JSON report objects (`File`, `StartLine`, `Commit`, `RuleID`); extra report
 *  fields (Secret, Entropy, Fingerprint, …) are ignored. */
export interface SecretFinding {
  file: string;
  startLine: number;
  commit: string;
  ruleId: string;
  /** Set only by the exact-value scan of a run's secret variables ({@link RUN_ENV_RULE_ID}): the variable's
   *  NAME, never its value. The name and `attribution` may reach the wire and park evidence only after
   *  validation (remediation-hold-evidence.ts); never a value, never a path. The journal form of a finding
   *  carries only object ids. */
  variable?: string;
  /** How `commit` was decided (see {@link FindingAttribution}). Absent on a finding rehydrated from a
   *  publication intent, which carries none. */
  attribution?: FindingAttribution;
}

/** Cap on the findings parseGitleaksReport materialises from one report. The pre-push decision
 *  only needs "≥1 secret" and a few names for the failure_reason, so an adversarial report with
 *  a huge finding count is bounded here (paired with secretScanRange's byte cap on the read). */
const MAX_PARSED_FINDINGS = 500;

/**
 * Whether a gitleaks JSON report is well-formed: `null` (gitleaks' "nothing found") or an array.
 * parseGitleaksReport deliberately maps anything else to [], which reads as CLEAN, so every
 * caller that turns a report into a trust decision must check this first and treat a malformed
 * report (truncated, garbage, an object, an array holding non-objects) as an untrustworthy scan, never as "no findings".
 */
export function gitleaksReportWellFormed(json: string): boolean {
  try {
    const parsed: unknown = JSON.parse(json);
    if (parsed === null) return true;
    // Every entry must be a finding object: the parser silently drops anything else, so an
    // unexpected shape would otherwise shrink to a clean-looking verdict.
    return Array.isArray(parsed) && parsed.every((el) => el !== null && typeof el === "object" && !Array.isArray(el));
  } catch {
    return false;
  }
}


/**
 * Parse gitleaks' JSON report (an array of finding objects) into SecretFinding[].
 *
 * Tolerant by design: returns [] — never throws — for an empty string, the literal
 * `"null"` (gitleaks writes `null` to the report when it finds nothing), a non-array
 * top-level value, or malformed JSON. Missing/extra fields on an element are tolerated:
 * File/Commit/RuleID default to "" and StartLine to 0.
 *
 * NOTE for the CALLER: a parse THROW cannot happen here (this function swallows it to []),
 * but the caller still treats a failed report READ (fs error) or any thrown state as
 * UNTRUSTED — it returns trusted:false rather than a clean verdict. Parsing to [] here is
 * "the report said no findings"; it is NOT "the scan was trustworthy" — that is
 * scanIsTrustworthy's separate job, and a malformed report must be rejected first with
 * gitleaksReportWellFormed (which this parser's [] would otherwise read as clean).
 */
export function parseGitleaksReport(json: string): SecretFinding[] {
  let parsed: unknown;
  try {
    parsed = JSON.parse(json);
  } catch {
    return [];
  }
  if (!Array.isArray(parsed)) return [];
  const out: SecretFinding[] = [];
  for (const el of parsed) {
    if (el === null || typeof el !== "object") continue;
    const o = el as Record<string, unknown>;
    const startLine = typeof o.StartLine === "number" ? o.StartLine : 0;
    const commit = typeof o.Commit === "string" ? o.Commit : "";
    out.push({
      file: typeof o.File === "string" ? o.File : "",
      startLine,
      commit,
      ruleId: typeof o.RuleID === "string" ? o.RuleID : "",
      // The detector itself named the commit; a report without one carries no attribution.
      ...(commit === "" ? {} : { attribution: "detector_commit" as const }),
    });
    // Cap the materialised findings: the caller only needs to know secrets are present and to
    // name a few in the failure_reason, so an adversarial report with millions of findings must
    // not be walked in full. A cap here means "there is at least one secret", which is all the
    // pre-push decision requires.
    if (out.length >= MAX_PARSED_FINDINGS) break;
  }
  return out;
}

/** Remove ANSI SGR colour sequences (ESC [ params m) from scanner output before any token match. */
export function stripAnsiSgr(text: string): string {
  // eslint-disable-next-line no-control-regex -- the ESC byte is exactly what is being matched
  return text.replace(/\x1b\[[0-9;]*m/g, "");
}

/**
 * Extract N from gitleaks' `INF N commits scanned` line on stderr (it prints e.g.
 * `8:15AM INF 1 commits scanned.`). Case-insensitive and tolerant of surrounding text /
 * ANSI color codes; returns the first match's N, or null when the line is absent.
 *
 * This is the count the liveness gate compares against the range length — the single signal
 * that the scan walked commits at all rather than no-opping on an unresolved range.
 */
export function commitsScannedFromStderr(stderr: string): number | null {
  const m = stripAnsiSgr(stderr).match(/(\d+)\s+commits?\s+scanned/i);
  if (!m) return null;
  const n = Number.parseInt(m[1]!, 10);
  return Number.isNaN(n) ? null : n;
}

/**
 * The liveness gate. TRUE only when EVERY clause holds — otherwise the caller fails OPEN to
 * the GH013 remote backstop rather than acting on a possibly-vacuous clean verdict:
 *
 *  - execOk: the gitleaks process ran to completion without an exec error. Under
 *    `--exit-code 0` a real finding is still exit 0, so a NON-zero exit is an instrument
 *    failure, not a finding — the caller sets execOk = !error accordingly.
 *  - no ERR / fatal / unknown revision token on stderr (case-insensitive): gitleaks logs a
 *    scan error (bad range, unreadable object) as `ERR`/`fatal`, and git resolves a bad ref
 *    with `unknown revision`. Any of these means the walk was incomplete, so a "no leaks"
 *    verdict cannot be trusted.
 *  - scannedCommits !== null: we could actually READ the "N commits scanned" line. Absent →
 *    we cannot prove the scan walked anything.
 *  - scannedCommits === expectedCommits: the scan walked EXACTLY the commits the push
 *    carries (the `base..head` range length). A mismatch (0, or fewer than expected) is the
 *    unresolved/empty-range trap — gitleaks reports clean but scanned the wrong thing.
 */
export function scanIsTrustworthy(opts: {
  stderr: string;
  scannedCommits: number | null;
  expectedCommits: number;
  execOk: boolean;
}): boolean {
  if (!opts.execOk) return false;
  // gitleaks colours its level tokens even when stderr is a pipe (ESC[31mERR ESC[0m), and there is
  // no word boundary between an SGR's final "m" and "ERR". Normalise HERE, not per caller, so no
  // scanner that forgets to strip can read an errored walk as trustworthy.
  const stderr = stripAnsiSgr(opts.stderr);
  // WORD-BOUNDARY match, not a bare substring: gitleaks/git surface a scan error as the
  // zerolog level `ERR` or the words `error`/`fatal` (git also emits `unknown revision`), all
  // standalone tokens. A substring `includes("err")` would also fire on a benign path or word
  // that merely CONTAINS "err" (e.g. a filename), silently flipping every scan to untrusted and
  // degrading the block to backstop-only. The tokens below are the real error signals only.
  if (/\b(err|error|fatal)\b/i.test(stderr) || /unknown revision/i.test(stderr)) {
    return false;
  }
  if (opts.scannedCommits === null) return false;
  return opts.scannedCommits === opts.expectedCommits;
}

/**
 * The exact argv AFTER the binary name, so a unit test can pin it and the caller cannot drift
 * from the invocation proven (issue #974 step 5) to disable all three silencers GitHub Push
 * Protection ignores:
 *   - `-c <configPath>` — an EXPLICIT `[extend] useDefault=true` config, which forces the
 *     embedded default ruleset AND skips auto-discovery of the target repo's `.gitleaks.toml`.
 *   - scanning the worker BARE (no working tree) from a neutral cwd — the repo's
 *     `.gitleaks.toml` / `.gitleaksignore` are never on disk to be read.
 *   - `--ignore-gitleaks-allow` — disables inline `//gitleaks:allow` comments.
 * Plus `--exit-code 0` (a finding is NOT a nonzero exit — nonzero means an instrument
 * failure), `--no-banner`, `--redact` (never write raw secrets to the report or logs), and a
 * JSON report at `reportPath`. `--log-opts` takes the `base..head` range as its value.
 */
export function gitleaksArgs(opts: {
  sourcePath: string;
  logRange: string;
  configPath: string;
  reportPath: string;
}): string[] {
  return [
    "git",
    opts.sourcePath,
    "--log-opts",
    opts.logRange,
    "-c",
    opts.configPath,
    "--ignore-gitleaks-allow",
    "--exit-code",
    "0",
    "--no-banner",
    "--redact",
    "--report-format",
    "json",
    "--report-path",
    opts.reportPath,
  ];
}

/**
 * issue #1597 M2 — the argv (after the binary) for `gitleaks stdin`, used to scan ONE merge commit's
 * own contribution (a `git diff` fed on stdin) with the same discipline as {@link gitleaksArgs}: an
 * explicit default-ruleset config, inline allows ignored, `--exit-code 0`, `--redact`, a JSON report.
 */
export function gitleaksStdinArgs(opts: { configPath: string; reportPath: string }): string[] {
  return [
    "stdin",
    "-c",
    opts.configPath,
    "--ignore-gitleaks-allow",
    "--exit-code",
    "0",
    "--no-banner",
    "--redact",
    "--report-format",
    "json",
    "--report-path",
    opts.reportPath,
  ];
}

/** The `ruleId` of a finding produced by the exact-key push scan (see GitCache.scanObjectsForLiterals).
 *  A finding carries no matched bytes: only this id, a commit and a path that never contains a key form. */
export const PROVIDER_KEY_RULE_ID = "uzi-provider-key";

/** The `ruleId` of a finding produced by the exact-value scan of a run's secret variables (PRD 4416 M2).
 *  The finding's `variable` names the variable; no value, form or matched byte is ever carried. */
export const RUN_ENV_RULE_ID = "uzi-run-env";

/** Incremental exact-literal matcher over a byte stream; see {@link literalMatcher}. */
export interface LiteralMatcher {
  /** Forget the carried tail: the next chunk starts a new object. */
  reset(): void;
  /** Feed the next chunk of the CURRENT object; true when any literal occurs in the bytes seen so far. */
  push(chunk: Uint8Array): boolean;
}

/**
 * Exact-substring matcher for the encoded forms of one secret (providerKeyForms). It is incremental:
 * the last `maxFormLen - 1` bytes of each chunk are carried into the next, so a form split across a
 * chunk boundary at ANY offset still matches, and `reset()` drops that tail between objects so bytes
 * from the end of one object never join the start of the next. Pure and I/O-free; empty forms are
 * ignored, and with no usable form `push` is always false.
 */
export function literalMatcher(forms: readonly string[]): LiteralMatcher {
  const needles = [...new Set(forms)].filter((f) => f.length > 0).map((f) => Buffer.from(f, "utf8"));
  const keep = needles.reduce((n, b) => Math.max(n, b.length), 0) - 1;
  let tail: Buffer = Buffer.alloc(0);
  return {
    reset(): void {
      tail = Buffer.alloc(0);
    },
    push(chunk: Uint8Array): boolean {
      if (needles.length === 0) return false;
      const fresh = Buffer.from(chunk.buffer, chunk.byteOffset, chunk.byteLength);
      const buf = tail.length > 0 ? Buffer.concat([tail, fresh]) : fresh;
      for (const needle of needles) if (buf.includes(needle)) return true;
      // Copy: the retained tail must not pin the (possibly large) source chunk.
      tail = keep > 0 ? Buffer.from(buf.subarray(Math.max(0, buf.length - keep))) : Buffer.alloc(0);
      return false;
    },
  };
}
