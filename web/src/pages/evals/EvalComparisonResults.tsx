import { Link } from "react-router-dom";
import type { EvalComparison, EvalComparisonCandidate, EvalInterval, EvalListItem, EvalWeights } from "../../lib/apiTypes";
import { Card } from "../../components/ui";
import { humanReason } from "./evalParts";

const number = new Intl.NumberFormat(undefined, { maximumSignificantDigits: 8 });
const percent = new Intl.NumberFormat(undefined, { style: "percent", maximumSignificantDigits: 5 });
const unavailable = "Unavailable";
const td = "px-3 py-2 align-top";

const metrics = [
  ["quality", "Quality (1–5)"],
  ["cost_usd", "Cost (USD)"],
  ["active_ms", "Active time (ms)"],
] as const;

export const comparisonWeightFields: [keyof EvalWeights, string][] = [
  ["quality", "Quality"],
  ["cost", "Cost"],
  ["active_time", "Active time"],
];

const displayValue = (value: number | null, format = number) => value === null ? unavailable : format.format(value);
const displayInterval = (value: EvalInterval | null, format = number) =>
  value === null ? unavailable : `${format.format(value.lower)} to ${format.format(value.upper)}`;
const statusText = (status: string) => status === "insufficient data" ? "Insufficient data" : status;
const candidateName = (candidate: EvalComparisonCandidate, index: number) =>
  candidate.label || (index === 0 ? "Candidate A" : "Candidate B");

function CandidateEstimates({ candidate, name, unknownCost }: {
  candidate: EvalComparisonCandidate;
  name: string;
  unknownCost: boolean;
}) {
  return (
    <Card>
      <h4 className="font-semibold [overflow-wrap:anywhere]">{name}</h4>
      {candidate.fingerprint && (
        <p className="mt-1 text-xs text-muted [overflow-wrap:anywhere]">
          Candidate fingerprint {candidate.fingerprint}
        </p>
      )}
      <dl className="mt-3 grid grid-cols-[minmax(0,1fr)_auto] gap-x-3 gap-y-1 text-sm">
        {metrics.map(([key, label]) => {
          const { value, n } = candidate.estimates[key];
          return (
            <div className="contents" key={key}>
              <dt>{label}</dt>
              <dd>{key === "cost_usd" && unknownCost ? "Unknown cost" : displayValue(value)} (n = {n})</dd>
            </div>
          );
        })}
      </dl>
    </Card>
  );
}

function TrialNotes({ candidate, name }: { candidate: EvalComparisonCandidate; name: string }) {
  const infrastructure = candidate.infrastructure_failures ?? [];
  const stopped = candidate.stopped_trials ?? [];
  const missingQuality = candidate.quality_excluded_trials ?? [];
  return (
    <div className="space-y-2 [overflow-wrap:anywhere]">
      <h5 className="font-medium">{name}</h5>
      {infrastructure.length + stopped.length + missingQuality.length === 0 ? <p>None</p> : (
        <ul className="list-disc space-y-1 pl-5">
          {infrastructure.map((id) => <li key={id}>Infrastructure failure · {id}</li>)}
          {stopped.map(({ id, reason }) => <li key={id}>Stopped trial · {humanReason(reason)} · {id}</li>)}
          {missingQuality.map((id) => <li key={id}>Excluded from quality · {id}</li>)}
        </ul>
      )}
    </div>
  );
}

export function EvalComparisonResults({ result, rows, repoLabel }: {
  result: EvalComparison;
  rows: EvalListItem[];
  repoLabel: (id: string) => string;
}) {
  const { candidates, composite, trade_off: tradeOff } = result;
  const [first, second] = candidates.map(candidateName);
  const knownRows = new Map(rows.map((row) => [row.id, row]));
  const evalLink = (id: string) => {
    const row = knownRows.get(id);
    return (
      <Link to={`/evals/${encodeURIComponent(id)}`} className="underline underline-offset-2">
        {row ? `${repoLabel(row.repo_id)} · Issue #${row.issue_iid} · ${id}` : id}
      </Link>
    );
  };
  return (
    <div className="space-y-5">
      {result.fingerprint && (
        <p className="text-sm text-muted [overflow-wrap:anywhere]">Configuration fingerprint {result.fingerprint}</p>
      )}
      <section aria-labelledby="eval-comparison-pass" className="space-y-2">
        <h3 id="eval-comparison-pass" className="font-semibold">Model-review pass rates</h3>
        <p className="text-sm">Pass-rate difference: {statusText(result.pass_rate_difference_status)}</p>
        <div role="region" aria-label="Pass rates table" tabIndex={0} className="overflow-x-auto rounded-lg border border-edge">
          <table className="w-full min-w-[36rem] text-left text-sm">
            <caption className="sr-only">Model-review pass rates</caption>
            <thead>
              <tr className="border-b border-edge bg-raised">
                {["Candidate", "Pass rate", "95% Wilson interval", "Passes", "Sample size (n)", "Ungraded", "Pending"].map((label) => (
                  <th scope="col" className={td} key={label}>{label}</th>
                ))}
              </tr>
            </thead>
            <tbody className="divide-y divide-edge">
              {candidates.map((candidate, i) => (
                <tr key={i}>
                  <th scope="row" className={`${td} [overflow-wrap:anywhere]`}>{candidateName(candidate, i)}</th>
                  <td className={td}>{displayValue(candidate.pass_rate, percent)}</td>
                  <td className={td}>{displayInterval(candidate.pass_interval, percent)}</td>
                  <td className={td}>{candidate.passes}</td>
                  <td className={td}>{candidate.n}</td>
                  <td className={td}>{candidate.ungraded}</td>
                  <td className={td}>{candidate.pending}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </section>

      <section aria-labelledby="eval-comparison-estimates" className="space-y-2">
        <h3 id="eval-comparison-estimates" className="font-semibold">Candidate estimates</h3>
        <div className="grid gap-3 lg:grid-cols-2">
          {candidates.map((candidate, i) => (
            <CandidateEstimates
              key={i}
              candidate={candidate}
              name={candidateName(candidate, i)}
              unknownCost={tradeOff.unknown_cost.includes(candidate.label)}
            />
          ))}
        </div>
      </section>

      <section aria-labelledby="eval-comparison-paired" className="space-y-2">
        <h3 id="eval-comparison-paired" className="font-semibold">Paired issue differences</h3>
        <p className="text-sm text-muted [overflow-wrap:anywhere]">Difference shown as {first} minus {second}.</p>
        <div role="region" aria-label="Paired differences table" tabIndex={0} className="overflow-x-auto rounded-lg border border-edge">
          <table className="w-full text-left text-sm">
            <caption className="sr-only">Paired issue differences</caption>
            <thead>
              <tr className="border-b border-edge bg-raised">
                {["Metric", "Mean difference", "95% bootstrap interval", "Paired issues (n)", "Assessment"].map((label) => (
                  <th scope="col" className={td} key={label}>{label}</th>
                ))}
              </tr>
            </thead>
            <tbody className="divide-y divide-edge">
              {metrics.map(([key, label]) => {
                const metric = result[key];
                return (
                  <tr key={key}>
                    <th scope="row" className={td}>{label}</th>
                    <td className={td}>{displayValue(metric.mean)}</td>
                    <td className={td}>{displayInterval(metric.interval)}</td>
                    <td className={td}>{metric.n}</td>
                    <td className={`${td} [overflow-wrap:anywhere]`}>
                      {statusText(metric.status)}{metric.better_candidate && ` · Favors ${metric.better_candidate}`}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      </section>

      <section aria-labelledby="eval-comparison-evidence" className="space-y-2 text-sm [overflow-wrap:anywhere]">
        <h3 id="eval-comparison-evidence" className="text-base font-semibold">Eligible evals and exclusions</h3>
        <h4 className="font-medium">Eligible evals ({result.eval_ids.length})</h4>
        {result.eval_ids.length ? (
          <ul className="list-disc space-y-1 pl-5">{result.eval_ids.map((id) => <li key={id}>{evalLink(id)}</li>)}</ul>
        ) : <p>None</p>}
        <h4 className="font-medium">Excluded evals ({result.excluded_evals.length})</h4>
        {result.excluded_evals.length ? (
          <ul className="list-disc space-y-1 pl-5">
            {result.excluded_evals.map(({ eval_id, reason }) => <li key={eval_id}>{evalLink(eval_id)} · {humanReason(reason)}</li>)}
          </ul>
        ) : <p>None</p>}
        <h4 className="font-medium">Trial exclusions and stops</h4>
        <p className="text-sm text-muted">Stopped trials can count as failures in the pass rate.</p>
        <div className="grid gap-3 sm:grid-cols-2">
          {candidates.map((candidate, i) => <TrialNotes key={i} candidate={candidate} name={candidateName(candidate, i)} />)}
        </div>
      </section>

      <section aria-labelledby="eval-comparison-tradeoffs" className="space-y-2 [overflow-wrap:anywhere]">
        <h3 id="eval-comparison-tradeoffs" className="font-semibold">{tradeOff.descriptive ? "Descriptive trade-offs" : "Trade-offs"}</h3>
        <dl className="grid gap-x-4 gap-y-1 text-sm sm:grid-cols-[auto_minmax(0,1fr)]">
          <dt>Non-dominated on quality and cost</dt><dd>{tradeOff.non_dominated.join(", ") || "None"}</dd>
          <dt>Unknown cost</dt><dd>{tradeOff.unknown_cost.join(", ") || "None"}</dd>
          <dt>Unavailable quality</dt><dd>{tradeOff.unavailable_quality.join(", ") || "None"}</dd>
        </dl>
      </section>

      <section aria-labelledby="eval-comparison-composite" className="space-y-2 [overflow-wrap:anywhere]">
        <h3 id="eval-comparison-composite" className="font-semibold">{composite.descriptive ? "Descriptive composite" : "Composite"}</h3>
        <p className="text-sm">Status: {composite.status}</p>
        <dl className="grid gap-x-4 gap-y-1 text-sm sm:grid-cols-[auto_minmax(0,1fr)]">
          <dt>{candidateName(candidates[0], 0)}</dt><dd>{displayValue(composite.scores[0])}</dd>
          <dt>{candidateName(candidates[1], 1)}</dt><dd>{displayValue(composite.scores[1])}</dd>
          <dt>Dropped terms</dt><dd>{composite.dropped_terms.map(humanReason).join(", ") || "None"}</dd>
        </dl>
        <table className="w-full max-w-lg text-left text-sm">
          <caption className="sr-only">Composite weights</caption>
          <thead>
            <tr className="border-b border-edge">
              <th scope="col" className={td}>Term</th>
              <th scope="col" className={td}>{composite.weight_source === "saved" ? "Saved weights" : "Default weights"}</th>
              <th scope="col" className={td}>Effective weights</th>
            </tr>
          </thead>
          <tbody>
            {comparisonWeightFields.map(([key, label]) => (
              <tr key={key} className="border-b border-edge">
                <th scope="row" className={td}>{label}</th>
                <td className={td}>{number.format(composite.weights[key])}</td>
                <td className={td}>{percent.format(composite.effective_weights[key])}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>
    </div>
  );
}
