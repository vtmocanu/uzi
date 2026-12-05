import { useId, type ReactNode } from "react";
import type { RecoveryWaitFinding, RecoveryWaitReason } from "../../lib/apiTypes";
import { stripDisplayCell } from "../../lib/safeText";

// Issue #4918: the "What was flagged" block of an adoption-refusal hold, shown by
// WorkerDecisionPanel only for `retained_recovery_adoption_failed` with a
// `secret_remediation_active` or `remediation_proof_unknown` detail.
//
// Diagnostics only: nothing here decides or enables an action. The API sends the run owner one
// reason and one redacted finding record (never a path, never a secret value). The copy is a
// closed set shared with the CLI and TUI, so an unknown enum value is treated as absent and is
// never printed raw. The three free-text DTO members (commit, rule_id, variable) are untrusted:
// each is checked against the api's grammar first (a value outside it makes the record
// unrecognised), then rendered as React text through stripDisplayCell as defence in depth, so a
// hostile value can only ever show up as inert text.

const REASON_UNAVAILABLE = "Reason not shown: not recorded for this hold, or visible to the run owner only.";
const FINDING_ABSENT = "Finding not recorded (detector and commit unavailable).";
const FINDING_UNRECOGNISED = "Finding record in an unrecognised format.";
const PATH_WITHHELD = "Path withheld.";

// The grammars the api enforces on a finding record, mirrored from remediationCommitRE,
// remediationRuleIDRE and remediationVariableRE in api/cmd/uzi/worker_exhaustion.go so the web and
// the CLI reject the same records.
const COMMIT_RE = /^[0-9a-f]{12}$/;
const RULE_ID_RE = /^[A-Za-z0-9._-]{1,64}$/;
const VARIABLE_RE = /^[A-Z_][A-Z0-9_]{0,127}$/;

function matches(re: RegExp, value: unknown): value is string {
  return typeof value === "string" && re.test(value);
}

type ActiveReason = Exclude<RecoveryWaitReason, "proof_unavailable">;

// `reason` is `unknown` on purpose: the API deploys separately from this bundle, so a newer
// server can send a value the type does not list. Only the three active reasons carry a finding.
function reasonCopy(reason: unknown): { sentence: string; active: ActiveReason | null } {
  switch (reason) {
    case "finding_on_source":
      return { sentence: "A secret-scan finding on the retained source.", active: reason };
    case "restricted_root_reachable":
      return { sentence: "A restricted commit is reachable from the retained source.", active: reason };
    case "restricted_root_on_related_tip":
      return { sentence: "A restricted commit is reachable from a related tip the guard must prove.", active: reason };
    case "proof_unavailable":
      return { sentence: "The remediation proof was unavailable (missing, untrusted, unknown or stale).", active: null };
    default:
      return { sentence: REASON_UNAVAILABLE, active: null };
  }
}

type Detector =
  | { kind: "absent" }
  | { kind: "unrecognised" }
  | { kind: "known"; phrase: string; qualifier: string | null };

// Detector, rule_id and attribution come together or not at all (a commit alone is a restricted
// root). Anything else, or any value outside the closed sets below, is an unrecognised record.
function detectorOf(f: Record<string, unknown>): Detector {
  const { detector, rule_id: ruleId, attribution } = f;
  const present = [detector, ruleId, attribution].filter((v) => v !== undefined && v !== null).length;
  if (present === 0) return { kind: "absent" };
  if (present !== 3) return { kind: "unrecognised" };

  let phrase: string;
  if (detector === "gitleaks_rule") {
    if (!matches(RULE_ID_RE, ruleId)) return { kind: "unrecognised" };
    const rule = stripDisplayCell(ruleId);
    phrase = `Gitleaks rule ${rule}`;
  } else if (detector === "exact_value" && ruleId === "uzi-provider-key") {
    phrase = "exact-value match of the provider key";
  } else if (detector === "exact_value" && ruleId === "uzi-run-env") {
    if (f.variable === undefined || f.variable === null) {
      phrase = "exact-value match of a run variable";
    } else if (matches(VARIABLE_RE, f.variable)) {
      phrase = `exact-value match of run variable ${stripDisplayCell(f.variable)}`;
    } else {
      return { kind: "unrecognised" };
    }
  } else {
    return { kind: "unrecognised" };
  }

  switch (attribution) {
    case "commit_hit":
    case "detector_commit":
      return { kind: "known", phrase, qualifier: null };
    case "object_history":
      return { kind: "known", phrase, qualifier: "commit returned by object-history lookup" };
    case "scanned_tip":
      return { kind: "known", phrase, qualifier: "scanned tip, introducing commit unknown" };
    case "path_change":
      return { kind: "known", phrase, qualifier: "commit changes this path, introducing commit unknown" };
    default:
      return { kind: "unrecognised" };
  }
}

// The DTO bounds `more` to 1..999; anything else is ignored rather than printed.
function moreOf(value: unknown): number | null {
  return typeof value === "number" && Number.isInteger(value) && value >= 1 && value <= 999 ? value : null;
}

function findingParts(active: ActiveReason, finding: unknown): { key: string; node: ReactNode }[] | string {
  if (finding === undefined || finding === null) return FINDING_ABSENT;
  if (typeof finding !== "object" || Array.isArray(finding)) return FINDING_UNRECOGNISED;
  const f = finding as Record<string, unknown>;
  if (!matches(COMMIT_RE, f.commit)) return FINDING_UNRECOGNISED;
  const commit = stripDisplayCell(f.commit);
  const detector = detectorOf(f);
  if (detector.kind === "unrecognised") return FINDING_UNRECOGNISED;
  const code = <code className="font-mono break-all">{commit}</code>;

  const parts: { key: string; node: ReactNode }[] = [];
  if (active === "finding_on_source") {
    // The detector is this reason's whole point: a commit alone has no phrase to show.
    if (detector.kind === "absent") return FINDING_UNRECOGNISED;
    parts.push({ key: "detector", node: detector.phrase });
    parts.push({ key: "commit", node: <>commit {code}</> });
    if (detector.qualifier !== null) parts.push({ key: "qualifier", node: detector.qualifier });
    parts.push({ key: "path", node: PATH_WITHHELD });
    const more = moreOf(f.more);
    if (more !== null) parts.push({ key: "more", node: `and ${more} more` });
    return parts;
  }
  parts.push({ key: "commit", node: <>restricted commit {code}</> });
  if (detector.kind === "known") {
    parts.push({ key: "detector", node: `earlier finding: ${detector.phrase}` });
    if (detector.qualifier !== null) parts.push({ key: "qualifier", node: detector.qualifier });
  } else {
    parts.push({ key: "detector", node: "detector unavailable" });
  }
  parts.push({ key: "path", node: PATH_WITHHELD });
  return parts;
}

export function RemediationEvidence({ reason, finding }: {
  reason: RecoveryWaitReason | undefined;
  finding: RecoveryWaitFinding | undefined;
}) {
  const headingId = useId();
  const { sentence, active } = reasonCopy(reason);
  const parts = active === null ? null : findingParts(active, finding);
  return (
    <section aria-labelledby={headingId} className="mt-2.5 border-t border-warn/30 pt-2">
      <h2 id={headingId} className="text-xs font-semibold text-fg">What was flagged</h2>
      <p className="mt-1 text-xs text-muted">{sentence}</p>
      {typeof parts === "string" && <p className="mt-1 text-xs text-muted">{parts}</p>}
      {Array.isArray(parts) && (
        <p className="mt-1 break-words text-xs text-fg first-letter:uppercase">
          {parts.map((p, i) => <span key={p.key}>{i > 0 && " · "}{p.node}</span>)}
        </p>
      )}
    </section>
  );
}
