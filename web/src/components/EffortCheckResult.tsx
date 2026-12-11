// The effort check of a provider Test (issue #5112), shared by Settings → Custom providers and
// Admin → Shared providers. The server returns it with the Test and never stores it, so it sits in
// its own block under the stored authentication and tool-use lines, marked by a hairline rule: the
// stored lines come back on the next visit, this block does not.
//
// Every word comes from a fixed vocabulary here. An outcome, reason, level or source outside it
// renders a fixed "unrecognised" label, never the server's string. The one free-form field, the
// model, is the provider's own mapped model name; it renders as React text after sanitizeLabel,
// like every other provider string.

import type { ProviderEffortCheck } from "../lib/api";
import { sanitizeLabel } from "../lib/sanitizeLabel";
import { cx } from "./ui";

const LEVELS: ReadonlySet<string> = new Set(["low", "medium", "high", "xhigh", "max"]);

// Where a level the caller did not pick came from. "requested" needs no note: the caller chose it.
const SOURCE_NOTES: ReadonlyMap<string, string> = new Map([
  ["user_default", "your default"],
  ["builtin", "uzi default"],
]);

const NOT_RUN_LABELS: ReadonlyMap<string, string> = new Map([
  ["runtime_default", "Runtime default (no effort level is sent)"],
  ["auth_not_ok", "authentication did not succeed"],
  ["level_required", "choose a level to test"],
  ["no_wire_value", "this gateway has no effort value to send for this level"],
]);

const OUTCOME_TEXT: ReadonlyMap<string, string> = new Map([
  ["accepted", "accepted by the gateway"],
  ["rejected", "rejected by the gateway"],
  ["inconclusive", "check inconclusive"],
]);

const CAVEAT =
  "A pass means only that the gateway accepted this one request; it may ignore effort, or behave differently for another model, a run override or a subagent.";

function headline(check: ProviderEffortCheck): string {
  if (check.outcome === "not_run") {
    if (!check.reason) return "Effort check not run";
    return `Effort check not run: ${NOT_RUN_LABELS.get(check.reason) ?? "reason not recognised"}`;
  }
  const outcome = OUTCOME_TEXT.get(check.outcome);
  if (!outcome) return "Effort check result not recognised";
  const level = check.level && LEVELS.has(check.level) ? check.level : "level not recognised";
  const note = check.source ? SOURCE_NOTES.get(check.source) : undefined;
  const model = check.model ? sanitizeLabel(check.model) : "";
  return `Effort ${level}${note ? ` (${note})` : ""}: ${outcome}${model ? ` (model ${model})` : ""}`;
}

// EffortCheckResult renders one effort check. The caller owns where it sits and when it clears.
// earlierProbe: the Test that produced this check brought no authentication or tool result, so the
// lines above it are from an earlier Test and the block says so.
export function EffortCheckResult({ check, testId, earlierProbe = false }: { check: ProviderEffortCheck; testId: string; earlierProbe?: boolean }) {
  const sent = OUTCOME_TEXT.has(check.outcome);
  const rejected = check.outcome === "rejected";
  return (
    <div
      className={cx("mt-1.5 space-y-0.5 border-l-2 pl-2 text-xs", rejected ? "border-warn/70" : "border-edge")}
      data-testid={testId}
      data-outcome={sent || check.outcome === "not_run" ? check.outcome : "unrecognised"}
    >
      <p className={cx("[overflow-wrap:anywhere]", rejected && "font-medium text-warn")}>{headline(check)}</p>
      {rejected && <p className="text-muted">Runs that send this level through this provider may fail.</p>}
      {sent && <p className="text-faint">{CAVEAT}</p>}
      {earlierProbe && <p className="text-faint">This Test returned no authentication or tool result; the lines above are from an earlier Test.</p>}
    </div>
  );
}
