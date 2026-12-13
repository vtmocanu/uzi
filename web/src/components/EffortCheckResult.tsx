// The last Test of a provider (issue #5112), shared by Settings → Custom providers and Admin →
// Shared providers. The server returns the effort check with the Test and never stores it, so the
// page holds it in a block of its own. The block carries that Test's own authentication and tool
// lines, so it is one invocation's result and never reads as the stored "latest test" above it,
// which comes back on the next visit while this block does not.
//
// Every word comes from a fixed vocabulary here. An outcome, reason, level or source outside it
// renders a fixed "unrecognised" label, never the server's string. The one free-form field, the
// model, is the provider's own mapped model name; it renders as React text after sanitizeLabel,
// like every other provider string.

import type { ProviderEffortCheck, ProviderProbe } from "../lib/api";
import { sanitizeLabel } from "../lib/sanitizeLabel";
import { AUTH_RESULT_TEXT, TOOL_RESULT_TEXT } from "./providerFields";
import { cx } from "./ui";

const LEVELS: ReadonlySet<string> = new Set(["low", "medium", "high", "xhigh", "max"]);

// Where a level the caller did not pick came from. "requested" needs no note: the caller chose it.
const SOURCE_NOTES: ReadonlyMap<string, string> = new Map([
  ["user_default", "your default"],
  ["provider_model", "this provider model"],
  ["builtin", "uzi default"],
]);

const NOT_RUN_LABELS: ReadonlyMap<string, string> = new Map([
  ["runtime_default", "Runtime default (no effort level is sent)"],
  ["auth_not_ok", "authentication did not succeed"],
  ["level_required", "choose a level to test"],
  ["model_effort_off", "this provider model sets effort off (no effort level is sent)"],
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

// One Test's result as the page received it. probe is null when the Test brought no authentication
// or tool result; at is when it ran (the probe's own time, else when the reply arrived).
export interface LastTest {
  check: ProviderEffortCheck;
  probe: ProviderProbe | null;
  at: string;
}

// EffortCheckResult renders one Test: its authentication and tool lines, then its effort check. The
// caller owns where it sits and when it clears.
export function EffortCheckResult({ test, testId }: { test: LastTest; testId: string }) {
  const { check, probe } = test;
  const sent = OUTCOME_TEXT.has(check.outcome);
  const rejected = check.outcome === "rejected";
  return (
    <div
      className={cx("mt-1.5 space-y-0.5 border-l-2 pl-2 text-xs", rejected ? "border-warn/70" : "border-edge")}
      data-testid={testId}
      data-outcome={sent || check.outcome === "not_run" ? check.outcome : "unrecognised"}
    >
      <p className="font-medium text-muted">Your last Test ({new Date(test.at).toLocaleString()})</p>
      {probe ? (
        <>
          <p>{AUTH_RESULT_TEXT[probe.auth_result]}</p>
          <p>{TOOL_RESULT_TEXT[probe.tool_result ?? "not_run"]}</p>
        </>
      ) : (
        <p className="text-faint">This Test returned no authentication or tool result</p>
      )}
      <p className={cx("[overflow-wrap:anywhere]", rejected && "font-medium text-warn")}>{headline(check)}</p>
      {rejected && <p className="text-muted">Runs that send this level through this provider may fail.</p>}
      {sent && <p className="text-faint">{CAVEAT}</p>}
    </div>
  );
}
