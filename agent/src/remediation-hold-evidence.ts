// issue #4918 (diagnostics only): pure, I/O-free evidence for a checkpoint publication that the
// worker holds under secret-scan remediation. The feed line `checkpoint publish skipped:
// secret_remediation_pending`, the adoption-refusal park and the run log each carry a closed-set
// reason class plus at most one redacted finding record (detector, rule id or variable name, 12-hex
// commit, attribution kind). Nothing here decides a guard, a scan or custody: the caller decides the
// hold and passes it in; this module only describes it.
//
// WHAT NEVER APPEARS in any output of this module: a path, a file's text, a matched value, a scanner
// message or a message-derived string. A finding's `file` is never read. Every string that does appear
// is either a fixed literal, a closed-set class, or a field that passed the D4 validation below.
//
// D4 validation (validateFinding), applied to every finding before any field of it is shown:
//   - the rule id has the id grammar AND is a known id: one of the worker's two exact-value rule ids
//     or a rule id of the pinned gitleaks default ruleset (gitleaks-rule-ids.ts). Anything else drops
//     the WHOLE record, because a rule id is scanner output and could carry attacker-chosen text;
//   - the attribution is present and consistent with the detector (an exact-value finding carries one
//     of the four exact-value kinds, a gitleaks finding carries `detector_commit`); a finding without
//     one (for instance one rehydrated from a publication intent) yields no record;
//   - the commit is a full 40-hex id, shown as its first 12 characters, lowercased;
//   - a variable name is shown only when it is a run-env finding, matches the name grammar, is a
//     variable this run declares, and does not look secret-shaped (a name can be a secret's value);
//   - the run's text redactor leaves the rule id, the commit and the variable name unchanged. A
//     redactor that substitutes a placeholder (a spent budget) counts as having changed the text, so
//     the check fails closed. A commit or rule id that fails drops the record; a variable that fails
//     is simply omitted.
import { GITLEAKS_DEFAULT_RULE_IDS } from "./gitleaks-rule-ids.js";
import {
  attributionQualifier,
  isValidCommit40,
  isValidRuleId,
  isValidVariableName,
  pathLooksSecretShaped,
} from "./secret-finding-render.js";
import {
  PROVIDER_KEY_RULE_ID,
  RUN_ENV_RULE_ID,
  type FindingAttribution,
  type SecretFinding,
} from "./secret-scan-guard.js";

/**
 * Why checkpoint publication is held under remediation, as a closed set:
 *  - `finding_on_source`: the scan of the commits to publish found a secret.
 *  - `restricted_root_reachable`: a restricted (earlier flagged) commit is still reachable from the source.
 *  - `restricted_root_on_related_tip`: a restricted commit is reachable from a related tip.
 *  - `proof_unavailable`: the worker cannot prove the source is clean (a scan or proof was untrusted).
 *  - `finding_on_related_tip`: the scan of a related tip found a secret. FEED ONLY: it is never a park reason.
 */
export type RemediationHoldReason =
  | "finding_on_source"
  | "restricted_root_reachable"
  | "restricted_root_on_related_tip"
  | "proof_unavailable"
  | "finding_on_related_tip";

/** The reasons that may be sent on the wire as a park's detail: every hold reason except the feed-only one. */
export type ParkReason = Exclude<RemediationHoldReason, "finding_on_related_tip">;

/** What the caller knows about a held publication. Nothing in it is trusted until validated. */
export interface RemediationHold {
  /** The classified reason; `undefined` means the caller could not classify the hold. */
  reason?: RemediationHoldReason;
  /** The scanner's findings (or the earlier retained ones, see `earlier`). Only the first valid one is shown. */
  findings?: readonly SecretFinding[];
  /** The 40-hex restricted root commit, for the two `restricted_root_*` reasons. */
  root?: string;
  /** The related tip that was probed, when the hold is about a related tip. Recorded for callers; never rendered. */
  probedTip?: string;
  /** The findings are earlier retained findings, not the result of a fresh scan. Recorded for callers; never rendered. */
  earlier?: boolean;
}

/** What validation needs from the run. */
export interface EvidenceContext {
  /** The run's text redactor (`makeTextRedactor`). A field it changes carries a run secret and is not shown. */
  redact: (s: string) => string;
  /** The variable names this run declares. A finding's variable is shown only when it is in this set. */
  declaredVariables: ReadonlySet<string>;
  /**
   * The rule ids that may be shown. Defaults to {@link GITLEAKS_DEFAULT_RULE_IDS} plus the two
   * exact-value rule ids. An injected set REPLACES that default entirely (tests use this to prove the
   * allowlist is what drops a grammar-valid but unknown id).
   */
  ruleAllowlist?: ReadonlySet<string>;
}

/** Which scanner produced a finding: a gitleaks rule or the worker's exact-value scan of the run's own secrets. */
export type FindingDetector = "gitleaks_rule" | "exact_value";

/** A finding that passed D4 validation. Every field is safe to show; there is no path or value. */
export interface ValidatedFinding {
  /** The first 12 hex characters of the finding's commit, lowercased. */
  commit12: string;
  detector: FindingDetector;
  /** The validated rule id (`uzi-run-env`, `uzi-provider-key` or a gitleaks default rule id). */
  ruleId: string;
  /** The declared, grammar-valid, non-secret-shaped, unredacted variable name of a run-env finding. */
  variable?: string;
  attribution: FindingAttribution;
}

/** The finding record of a park's wire detail (`recovery_detail_finding`). */
export interface ParkFindingWire {
  /** 12 hex characters: the finding's commit, or the restricted root for a `restricted_root_*` reason. */
  commit: string;
  detector?: FindingDetector;
  rule_id?: string;
  attribution?: FindingAttribution;
  variable?: string;
  /** How many further valid findings there are (1..999: at most 1000 findings are examined); omitted when there are none. */
  more?: number;
}

/** The park detail fields; `{}` when the hold has no wire form. */
export interface ParkEvidenceWire {
  recovery_detail_reason?: ParkReason;
  recovery_detail_finding?: ParkFindingWire;
}

/** One entry of the run-log's finding list. */
export interface PersistLogEntry {
  detector: FindingDetector;
  rule_id: string;
  variable?: string;
  commit12: string;
  attribution: FindingAttribution;
}

/** The most entries {@link persistLogEntries} returns. */
const MAX_PERSIST_LOG_ENTRIES = 20;
/**
 * The most findings any function here examines, so an adversarial list cannot make it do unbounded
 * redactor calls. It also bounds a park record's `more` (the other valid findings) at 999.
 */
const MAX_EXAMINED_FINDINGS = 1000;

/**
 * The park reasons, strongest explanation first: an active finding outranks a reachable restricted root, which
 * outranks one on a related tip, which outranks an unavailable proof. The one place that order is written.
 */
const PARK_REASON_ORDER: readonly ParkReason[] = [
  "finding_on_source",
  "restricted_root_reachable",
  "restricted_root_on_related_tip",
  "proof_unavailable",
];
const HOLD_REASONS: ReadonlySet<string> = new Set<RemediationHoldReason>([...PARK_REASON_ORDER, "finding_on_related_tip"]);
const EXACT_VALUE_RULE_IDS: ReadonlySet<string> = new Set([RUN_ENV_RULE_ID, PROVIDER_KEY_RULE_ID]);
const EXACT_VALUE_ATTRIBUTIONS: ReadonlySet<string> = new Set<FindingAttribution>([
  "commit_hit",
  "object_history",
  "scanned_tip",
  "path_change",
]);
const DEFAULT_RULE_ALLOWLIST: ReadonlySet<string> = new Set([...GITLEAKS_DEFAULT_RULE_IDS, ...EXACT_VALUE_RULE_IDS]);

const UNCLASSIFIED = "unclassified";
const REASON_UNAVAILABLE_SUFFIX = "(reason unavailable)";

/** The unchanged-by-the-redactor test. A changed or placeholder result (budget exhausted) fails. */
const passes = (ctx: EvidenceContext, text: string): boolean => ctx.redact(text) === text;

/**
 * D4 validation of one finding (see the module header). Returns the fields that may be shown, or
 * `undefined` when the whole record must be dropped. Never reads `f.file` or `f.startLine`.
 */
export function validateFinding(f: SecretFinding, ctx: EvidenceContext): ValidatedFinding | undefined {
  const ruleId: unknown = f.ruleId;
  if (!isValidRuleId(ruleId) || !(ctx.ruleAllowlist ?? DEFAULT_RULE_ALLOWLIST).has(ruleId)) return undefined;
  const detector: FindingDetector = EXACT_VALUE_RULE_IDS.has(ruleId) ? "exact_value" : "gitleaks_rule";
  const attribution = f.attribution;
  if (attribution === undefined) return undefined;
  if (detector === "exact_value" ? !EXACT_VALUE_ATTRIBUTIONS.has(attribution) : attribution !== "detector_commit") {
    return undefined;
  }
  if (!isValidCommit40(f.commit)) return undefined;
  const commit12 = f.commit.slice(0, 12).toLowerCase();
  if (!passes(ctx, ruleId) || !passes(ctx, commit12)) return undefined;
  const variable = f.variable;
  const keepVariable =
    ruleId === RUN_ENV_RULE_ID &&
    isValidVariableName(variable) &&
    ctx.declaredVariables.has(variable) &&
    !pathLooksSecretShaped(variable) &&
    passes(ctx, variable);
  return {
    commit12,
    detector,
    ruleId,
    ...(keepVariable ? { variable } : {}),
    attribution,
  };
}

/** The first `limit` valid findings of `findings` (at most {@link MAX_EXAMINED_FINDINGS} are examined). */
function validFindings(
  findings: readonly SecretFinding[] | undefined,
  ctx: EvidenceContext,
  limit = MAX_EXAMINED_FINDINGS,
): ValidatedFinding[] {
  const out: ValidatedFinding[] = [];
  if (findings === undefined) return out;
  const examined = Math.min(findings.length, MAX_EXAMINED_FINDINGS);
  for (let i = 0; i < examined && out.length < limit; i++) {
    const f = findings[i];
    if (f === null || typeof f !== "object") continue;
    const v = validateFinding(f, ctx);
    if (v !== undefined) out.push(v);
  }
  return out;
}

/** The hold's reason when it is one of the closed set, else `undefined` (unclassified). */
function classOf(hold: RemediationHold): RemediationHoldReason | undefined {
  return typeof hold.reason === "string" && HOLD_REASONS.has(hold.reason) ? hold.reason : undefined;
}

/** How strongly a hold explains a refusal: 4 down to 1 along {@link PARK_REASON_ORDER}; 0 for no hold, an unclassified one or the feed-only class. */
const holdStrength = (hold: RemediationHold | undefined): number => {
  const at = hold?.reason === undefined ? -1 : (PARK_REASON_ORDER as readonly string[]).indexOf(hold.reason);
  return at < 0 ? 0 : PARK_REASON_ORDER.length - at;
};

/**
 * The stronger of two holds along {@link PARK_REASON_ORDER}. A tie keeps the first, and a classified hold beats
 * `undefined` or an unclassified one. Used to merge two independent explanations of one refusal.
 */
export function strongerHold(a: RemediationHold | undefined, b: RemediationHold | undefined): RemediationHold | undefined {
  return holdStrength(b) > holdStrength(a) ? b : a;
}

const isRestrictedRoot = (c: RemediationHoldReason): boolean =>
  c === "restricted_root_reachable" || c === "restricted_root_on_related_tip";

/** The restricted root as 12 lowercase hex characters, or `undefined` when it is not a commit id or the redactor changes it. */
function rootOf(hold: RemediationHold, ctx: EvidenceContext): { full: string; root12: string } | undefined {
  if (!isValidCommit40(hold.root)) return undefined;
  const full = hold.root.toLowerCase();
  const root12 = full.slice(0, 12);
  return passes(ctx, root12) ? { full, root12 } : undefined;
}

/** The first valid finding whose commit is the restricted root (an earlier finding that explains why the root is restricted). */
function alignedEarlierFinding(hold: RemediationHold, full: string, ctx: EvidenceContext): ValidatedFinding | undefined {
  const aligned = (hold.findings ?? [])
    .slice(0, MAX_EXAMINED_FINDINGS)
    .filter((f) => f !== null && typeof f === "object" && typeof f.commit === "string" && f.commit.toLowerCase() === full);
  return validFindings(aligned, ctx, 1)[0];
}

/** What fired, in words: a fixed phrase around an already validated rule id or variable name. */
function detectorLabel(v: ValidatedFinding): string {
  if (v.detector === "gitleaks_rule") return `Gitleaks rule ${v.ruleId}`;
  if (v.ruleId === PROVIDER_KEY_RULE_ID) return "exact-value match of the provider key";
  return v.variable === undefined ? "exact-value match of a run variable" : `exact-value match of run variable ${v.variable}`;
}

/** `<detector label>[, <qualifier>]`: the finding without its commit. */
function labelWithQualifier(v: ValidatedFinding): string {
  const qualifier = attributionQualifier(v.attribution);
  return qualifier === undefined ? detectorLabel(v) : `${detectorLabel(v)}, ${qualifier}`;
}

/**
 * The parenthesised suffix of the feed line `checkpoint publish skipped: secret_remediation_pending`
 * (the caller joins them with one space). Always closed-set text plus at most one validated finding:
 *  - unclassified: `(reason unavailable)`; `proof_unavailable`: `(proof_unavailable)`;
 *  - `finding_on_source` / `finding_on_related_tip`: `(<class>: <detector>, commit <c12>[, <qualifier>][; and N more])`,
 *    where N counts the other valid findings, or just `(<class>)` when no finding is valid;
 *  - `restricted_root_*`: `(<class>: restricted commit <root12>[, earlier finding: <detector>[, <qualifier>]])`,
 *    or `(<class>)` when the root is not a commit id or fails the redactor.
 * A composed suffix the redactor would change falls back to `(<class>)`. Never carries a path.
 */
export function holdFeedSuffix(hold: RemediationHold, ctx: EvidenceContext): string {
  const cls = classOf(hold);
  if (cls === undefined) return REASON_UNAVAILABLE_SUFFIX;
  const bare = `(${cls})`;
  if (cls === "proof_unavailable") return bare;
  let suffix: string;
  if (isRestrictedRoot(cls)) {
    const root = rootOf(hold, ctx);
    if (root === undefined) return bare;
    const earlier = alignedEarlierFinding(hold, root.full, ctx);
    suffix = `(${cls}: restricted commit ${root.root12}${earlier === undefined ? "" : `, earlier finding: ${labelWithQualifier(earlier)}`})`;
  } else {
    const valid = validFindings(hold.findings, ctx);
    const first = valid[0];
    if (first === undefined) return bare;
    const qualifier = attributionQualifier(first.attribution);
    const more = valid.length - 1;
    suffix =
      `(${cls}: ${detectorLabel(first)}, commit ${first.commit12}` +
      (qualifier === undefined ? "" : `, ${qualifier}`) +
      (more > 0 ? `; and ${more} more` : "") +
      ")";
  }
  return passes(ctx, suffix) ? suffix : bare;
}

/**
 * The key a repeated hold of the same shape shares, so the feed can suppress a repeat:
 * `secret:remediation:<class|unclassified>`, then for a finding class the first valid finding as
 * `:<detector>:<variable or rule id>` plus `:<commit12>` (omitted for a `scanned_tip` finding, whose
 * commit is only the tip and moves), or for a restricted-root class `:<root12>`. The attribution
 * kind is not part of the key, so a finding whose attribution changes between scans keeps its key.
 */
export function holdDedupeKey(hold: RemediationHold, ctx: EvidenceContext): string {
  const cls = classOf(hold);
  const base = `secret:remediation:${cls ?? UNCLASSIFIED}`;
  if (cls === undefined || cls === "proof_unavailable") return base;
  if (isRestrictedRoot(cls)) {
    const root = rootOf(hold, ctx);
    return root === undefined ? base : `${base}:${root.root12}`;
  }
  const first = validFindings(hold.findings, ctx, 1)[0];
  if (first === undefined) return base;
  return `${base}:${first.detector}:${first.variable ?? first.ruleId}${first.attribution === "scanned_tip" ? "" : `:${first.commit12}`}`;
}

const wireFinding = (v: ValidatedFinding, commit: string, more?: number): ParkFindingWire => ({
  commit,
  detector: v.detector,
  rule_id: v.ruleId,
  attribution: v.attribution,
  ...(v.variable === undefined ? {} : { variable: v.variable }),
  ...(more === undefined || more <= 0 ? {} : { more }),
});

/**
 * The park detail the adoption refusal sends (`recovery_detail_reason` and `recovery_detail_finding`):
 *  - unclassified, and the feed-only `finding_on_related_tip`: `{}`;
 *  - `proof_unavailable`: the reason only;
 *  - `finding_on_source`: the reason and the first valid finding (`more` = the other valid findings,
 *    at most 999 because at most 1000 findings are examined, omitted at 0), or the reason alone when none is valid;
 *  - `restricted_root_*`: the reason and `{ commit: <root12> }`, plus detector, rule id, attribution
 *    and variable of an aligned valid earlier finding when there is one; the reason alone when the
 *    root is not a commit id or fails the redactor.
 */
export function parkEvidenceWire(hold: RemediationHold, ctx: EvidenceContext): ParkEvidenceWire {
  const cls = classOf(hold);
  if (cls === undefined || cls === "finding_on_related_tip") return {};
  if (cls === "proof_unavailable") return { recovery_detail_reason: cls };
  if (isRestrictedRoot(cls)) {
    const root = rootOf(hold, ctx);
    if (root === undefined) return { recovery_detail_reason: cls };
    const earlier = alignedEarlierFinding(hold, root.full, ctx);
    return {
      recovery_detail_reason: cls,
      recovery_detail_finding: earlier === undefined ? { commit: root.root12 } : wireFinding(earlier, root.root12),
    };
  }
  const valid = validFindings(hold.findings, ctx);
  const first = valid[0];
  if (first === undefined) return { recovery_detail_reason: cls };
  return { recovery_detail_reason: cls, recovery_detail_finding: wireFinding(first, first.commit12, valid.length - 1) };
}

/**
 * The run log's finding list: the first {@link MAX_PERSIST_LOG_ENTRIES} findings that pass D4
 * validation, each as redacted fields only (no path, no value). Invalid findings are skipped.
 */
export function persistLogEntries(findings: readonly SecretFinding[], ctx: EvidenceContext): PersistLogEntry[] {
  return validFindings(findings, ctx, MAX_PERSIST_LOG_ENTRIES).map((v) => ({
    detector: v.detector,
    rule_id: v.ruleId,
    ...(v.variable === undefined ? {} : { variable: v.variable }),
    commit12: v.commit12,
    attribution: v.attribution,
  }));
}
