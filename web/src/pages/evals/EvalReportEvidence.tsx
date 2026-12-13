import { useEffect, useRef, useState, type ReactNode } from "react";
import { Button, Card } from "../../components/ui";
import { api } from "../../lib/api";
import { ApiError } from "../../lib/apiError";
import type {
  EvalReport,
  EvalReportCandidate,
  EvalReportGrade,
  EvalReportPublication,
  EvalReportUsage,
  EvalReviewer,
  EvalTrial,
} from "../../lib/apiTypes";
import { costDisplay, costHeadline, costSubLabel } from "../../lib/costStatus";
import { formatTokens } from "../../lib/formatTokens";
import { Facts, humanReason, LocalTime, Mono, SectionHeading, trialLabel } from "./evalParts";

const RETRY_REASONS = new Set(["repository_capacity", "artifact_changed"]);
const PENDING_PUBLICATIONS = new Set(["reserved", "ref_pending", "ref_created", "draft_pending", "cleanup_pending"]);

export function reportIsSettled(report: EvalReport): boolean {
  // A stopped paired eval can still have a peer trial waiting for cancellation.
  if (report.trials?.some((trial) => trial.status === "running")) return false;
  if (report.publication_reason && RETRY_REASONS.has(report.publication_reason)) return false;
  const revoked = report.publication_reason === "authority_revoked";
  // Revoked publication authority leaves stage polling in place and stops waiting on CI or reservations.
  if (!revoked && report.publication_reservation_pending) return false;
  return !report.publications?.some((publication) =>
    PENDING_PUBLICATIONS.has(publication.stage) ||
    (!revoked && publication.stage === "published" &&
      publication.ci_on_live_target?.checks.some((check) => check.status === "pending" || check.awaiting_observation)),
  );
}

export function CandidateEvidence({ count }: { count?: EvalReportCandidate }) {
  if (!count) return null;
  const allPassed = !count.pending && !count.ungraded && count.all_trials_passed !== "unavailable"
    ? count.all_trials_passed : undefined;
  return (
    <div className="space-y-2 border-t border-edge pt-3">
      <Facts rows={[
        ["Passed", `${count.passes} of ${count.denominator}`],
        ["Failed", count.denominator - count.passes],
        ["Ungraded", count.ungraded ?? 0],
        ["Pending", count.pending ?? 0],
        ["Excluded (infrastructure)", count.infrastructure_failures],
        ...(allPassed ? [[count.infrastructure_failures ? "All counted trials passed" : "All trials passed", humanReason(allPassed)]] as [string, string][] : []),
      ]} />
      {count.timing_notice && <p className="text-xs text-muted">{count.timing_notice} Response times depend on the provider endpoint’s hardware.</p>}
    </div>
  );
}

function Details({ label, children }: { label: string; children: ReactNode }) {
  return (
    <details className="text-sm break-words">
      <summary className="cursor-pointer rounded font-medium text-brand outline-hidden focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-surface">
        {label}
      </summary>
      <div className="mt-2 space-y-3">{children}</div>
    </details>
  );
}

function duration(ms?: number) {
  if (ms === undefined) return "Unavailable";
  const seconds = Math.floor(ms / 1000);
  if (seconds === 0 && ms > 0) return `${ms} ms`;
  const minutes = Math.floor(seconds / 60);
  return minutes ? `${minutes}m ${seconds % 60}s` : `${seconds}s`;
}

function EvidenceStatus({ status }: { status?: string }) {
  const value = status === "unknown" ? "ungraded" : status ?? "unavailable";
  const tone = ["pass", "passed"].includes(value) ? "text-ok"
    : ["fail", "failed"].includes(value) ? "text-danger"
    : value === "pending" ? "text-warn"
    : value === "ungraded" || value === "ungradable" ? "text-fg" : "text-muted";
  return <span className={tone}>{humanReason(value)}</span>;
}

function Cost({ status, amount, provider, harness }: { status?: string; amount?: number; provider?: boolean; harness?: string }) {
  const recorded = typeof amount === "number" && Number.isFinite(amount) && amount >= 0;
  const mapped = status === "subscription" ? status : status === "metered" && recorded ? status : "";
  const display = costDisplay(mapped, recorded ? amount : NaN, provider);
  return (
    <>
      {costHeadline(display)}
      {(display.kind === "metered" || display.kind === "unknown") && (
        <span className="block text-xs text-muted">{costSubLabel(display, harness)}</span>
      )}
    </>
  );
}

function Usage({ usage }: { usage?: EvalReportUsage | null }) {
  const tokens = (n?: number) => typeof n === "number" ? formatTokens(n) : "Unavailable";
  return (
    <Facts rows={[
      ["Input tokens", tokens(usage?.input_tokens)],
      ["Output tokens", tokens(usage?.output_tokens)],
      ["Cache read tokens", tokens(usage?.cache_read_tokens)],
      ["Cache creation tokens", tokens(usage?.cache_creation_tokens)],
    ]} />
  );
}

// Each action owns one request and drops its result if the page or evidence row goes away.
function useEvidenceAction() {
  const request = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  useEffect(() => () => request.current?.abort(), []);
  const run = async (action: (signal: AbortSignal) => Promise<void>) => {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    setBusy(true);
    try {
      await action(controller.signal);
    } finally {
      request.current = null;
      if (!controller.signal.aborted) setBusy(false);
    }
  };
  return { busy, run };
}

function Grade({ grade, configured, disagreement }: {
  grade?: EvalReportGrade;
  configured?: EvalReviewer;
  disagreement?: boolean;
}) {
  if (!configured) return <EvidenceStatus />;
  if (!grade) return <EvidenceStatus status="ungraded" />;
  const result = grade.result;
  return (
    <div className="space-y-2">
      <EvidenceStatus status={result?.verdict ?? "ungraded"} />
      {disagreement !== undefined && <p className={disagreement ? "text-warn" : "text-muted"}>{disagreement ? "Reviewers disagree" : "Reviewers agree"}</p>}
      <Details label="Rubric and reviewer">
        <p><Mono>{configured.model}</Mono> · {humanReason(configured.harness)}</p>
        <p>{grade.reviewer_shares_model === true ? "Same model as trial"
          : grade.reviewer_shares_model === false ? "Independent model" : "Reviewer model identity unresolved"}</p>
        {result && <p>Rubric version {result.rubric_version}</p>}
        {result?.reason && <p>{humanReason(result.reason)}</p>}
        {result?.criteria && <Facts rows={Object.entries(result.criteria).map(([name, criterion]) => [
          humanReason(name),
          <div key={name}>
            <p>{criterion.score === null ? "Score unavailable" : `Score ${criterion.score} of 5`}</p>
            <p className="text-muted">{criterion.evidence}</p>
          </div>,
        ])} />}
        {result?.findings && result.findings.length > 0 && (
          <ul className="list-disc space-y-1 pl-4">{result.findings.map((finding, i) => <li key={i}>{finding}</li>)}</ul>
        )}
        <p className="font-medium">Grading cost</p>
        <Cost status={grade.usage?.cost_status} amount={grade.cost_usd} provider={Boolean(configured.provider)} harness={configured.harness} />
        <Usage usage={grade.usage} />
      </Details>
    </div>
  );
}

function PatchDownload({ evalId, trial }: { evalId: string; trial: EvalTrial }) {
  const action = useEvidenceAction();
  const [error, setError] = useState("");
  if (trial.patch_size === undefined) return <span className="text-muted">Unavailable</span>;
  const label = trialLabel(trial);
  const download = () => action.run(async (signal) => {
    setError("");
    try {
      const blob = await api.getEvalPatch(evalId, trial.id, signal);
      if (signal.aborted) return;
      const url = URL.createObjectURL(blob);
      try {
        const link = document.createElement("a");
        link.href = url;
        link.download = `trial-${label}.patch`;
        link.click();
      } finally {
        setTimeout(() => URL.revokeObjectURL(url), 0);
      }
    } catch (err) {
      if (signal.aborted) return;
      setError(err instanceof ApiError && err.status === 404
        ? "Patch no longer available. The recorded size is retained."
        : "Patch download failed. Try again.");
    }
  });
  return (
    <div className="space-y-2">
      <p>{trial.patch_size.toLocaleString()} bytes recorded</p>
      <Button size="sm" variant="secondary" disabled={action.busy} onClick={download} aria-label={`Download patch for trial ${label}`}>
        {action.busy ? "Downloading…" : "Download patch"}
      </Button>
      {error && <p role="status" className="text-warn">{error}</p>}
    </div>
  );
}

export function TrialReportCells({ report, trial, showHoldout }: {
  report: EvalReport;
  trial: EvalTrial;
  showHoldout: boolean;
}) {
  const summary = report.admission_summary;
  const candidate = (summary.candidates ?? (summary.candidate ? [summary.candidate] : [])).find((c) => c.label === trial.candidate);
  const grade = (reviewer: string) => report.grades?.find((g) => g.trial_id === trial.id && g.reviewer === reviewer);
  const cross = summary.grading?.cross_reviewer;
  const cell = "min-w-52 max-w-72 px-4 py-3 align-top";
  return (
    <>
      <td className={cell}>
        <Facts rows={[
          ["Active", duration(trial.active_ms)],
          ["Elapsed", duration(trial.elapsed_ms)],
          ["Queue", duration(trial.queue_ms)],
          ["Limit waits", trial.limit_wait_count ?? "Unavailable"],
          ["Trial cost", <Cost key="trial-cost" status={trial.cost_status} amount={trial.cost_usd} provider={Boolean(candidate?.provider_id)} harness={candidate?.harness} />],
        ]} />
      </td>
      <td className={cell}><Grade grade={grade("lead")} configured={summary.grading?.lead_reviewer} disagreement={trial.disagree} /></td>
      {cross && <td className={cell}><Grade grade={grade("cross")} configured={cross} /></td>}
      {showHoldout && (
        <td className={cell}>
          <Facts rows={[
            ["Holdout", <EvidenceStatus key="holdout" status={trial.holdout?.verdict === "pending" ? undefined : trial.holdout?.verdict} />],
            ...(trial.holdout?.reason ? [["Holdout reason", humanReason(trial.holdout.reason)]] as [string, string][] : []),
            ["Model verdict", <EvidenceStatus key="model-verdict" status={trial.model_verdict} />],
            ["Joined verdict", <EvidenceStatus key="joined-verdict" status={trial.joined_verdict} />],
          ]} />
          {trial.holdout && <div className="mt-2">
            <Details label="Holdout evidence">
              <Facts rows={[
                ["Elapsed", duration(trial.holdout.elapsed_ms)],
                ["Artifact digest", <Mono key="artifact-digest">{trial.holdout.artifact_digest ?? "Unavailable"}</Mono>],
                ["Tree SHA", <Mono key="tree-sha">{trial.holdout.tree_sha ?? "Unavailable"}</Mono>],
              ]} />
            </Details>
          </div>}
        </td>
      )}
      <td className={cell}><PatchDownload evalId={report.id} trial={trial} /></td>
    </>
  );
}

function preferenceName(outcome: string) {
  switch (outcome) {
    case "a": return "Candidate A";
    case "b": return "Candidate B";
    case "inconsistent": return "Order disagreement";
    case "unknown": return "Unavailable";
    default: return humanReason(outcome);
  }
}

function Pairwise({ report, labels }: { report: EvalReport; labels: Map<string, string> }) {
  return (
    <Card>
      <section aria-labelledby="pairwise-heading" className="space-y-3">
        <SectionHeading id="pairwise-heading">Pairwise preference</SectionHeading>
        {report.preference_tallies?.map((tally) => (
          <div key={tally.reviewer} className="space-y-2">
            <h3 className="text-sm font-medium">{humanReason(tally.reviewer)} reviewer</h3>
            <Facts rows={[
              ["Compared", `${tally.compared} of ${tally.requested}`],
              ...Object.entries(tally.outcomes).map(([outcome, count]): [string, number] => [preferenceName(outcome), count]),
            ]} />
          </div>
        ))}
        {report.preferences?.map((pair) => (
          <Details key={`${pair.reviewer}:${pair.ordinal}`} label={`${humanReason(pair.reviewer)} pair ${pair.ordinal} · ${preferenceName(pair.outcome)}`}>
            {pair.reason && <p>{humanReason(pair.reason)}</p>}
            {pair.orders.map((order) => {
              const reviewer = pair.reviewer === "lead" ? report.admission_summary.grading?.lead_reviewer
                : report.admission_summary.grading?.cross_reviewer;
              return (
                <div key={order.order} className="space-y-2">
                  <h3 className="font-medium">Order {order.order}</h3>
                  <Facts rows={[
                    ["Proposal X", labels.get(order.x_trial_id ?? "") ?? order.x_trial_id ?? "Unavailable"],
                    ["Proposal Y", labels.get(order.y_trial_id ?? "") ?? order.y_trial_id ?? "Unavailable"],
                    ["Preference", order.result ? preferenceName(order.result.preference) : "Unavailable"],
                    ...(order.result ? [["Rubric version", order.result.rubric_version]] as [string, number][] : []),
                    ...(order.skip_reason || order.result?.reason
                      ? [["Reason", humanReason(order.skip_reason ?? order.result?.reason ?? "")]] as [string, string][]
                      : []),
                    ["Grading cost", <Cost key="grading-cost" status={order.usage?.cost_status} amount={order.cost_usd} provider={Boolean(reviewer?.provider)} harness={reviewer?.harness} />],
                  ]} />
                  <Usage usage={order.usage} />
                </div>
              );
            })}
          </Details>
        ))}
        {!report.preferences?.length && <p className="text-sm text-muted">Pairwise evidence unavailable.</p>}
      </section>
    </Card>
  );
}

function cleanupRefusal(err: unknown) {
  switch (err instanceof ApiError ? err.status : undefined) {
    case 404: return "Publication unavailable. Review the refreshed report.";
    case 409:
      if (err instanceof ApiError && err.message === "eval publication changed during cleanup verification. Retry verification.") {
        return "Publication changed during verification. Review the refreshed report and retry.";
      }
      return "Cleanup could not be verified. Keep the forge connection and investigate the publication ID and ref with your forge administrator or support before retrying.";
    case 429: return "Cleanup verification is busy. Retry shortly.";
    default: return "Cleanup verification failed. Review the refreshed report before retrying.";
  }
}

function PublicationEvidence({ publication, label, refresh }: {
  publication: EvalReportPublication;
  label: string;
  refresh: () => void;
}) {
  const action = useEvidenceAction();
  const [notice, setNotice] = useState("");
  const noticeRef = useRef<HTMLParagraphElement>(null);
  useEffect(() => {
    if (notice) noticeRef.current?.focus();
  }, [notice]);
  const cleanup = publication.rename_cleanup;
  const ci = publication.ci_on_live_target;
  const verify = (publicationId: string) => action.run(async (signal) => {
    setNotice("");
    try {
      await api.verifyEvalPublicationCleanup(publicationId, signal);
      if (!signal.aborted) setNotice("Cleanup verified. Publication slot released.");
    } catch (err) {
      if (!signal.aborted) setNotice(cleanupRefusal(err));
    } finally {
      if (!signal.aborted) refresh();
    }
  });
  return (
    <li className="space-y-3 border-t border-edge pt-3 text-sm">
      <h3 className="font-medium">{label} · {humanReason(publication.stage)}</h3>
      {publication.reason && <p className="text-muted">{humanReason(publication.reason)}</p>}
      {cleanup && (
        <div className="space-y-3">
          <p>Use the retained forge connection to confirm the original repository by forge origin and repository ID. Delete the exact source ref below in that repository under its current name, then verify cleanup. Uzi reads the forge to check the draft listing and ref. Keep the connection until verification succeeds.</p>
          <Facts rows={[
            ["Publication ID", <Mono key="publication-id">{cleanup.publication_id}</Mono>],
            ["Source ref", <Mono key="source-ref">{cleanup.source_ref}</Mono>],
            ["Repository ID", <Mono key="repository-id">{cleanup.repository_id}</Mono>],
            ["Forge origin", <Mono key="forge-origin">{cleanup.forge_origin}</Mono>],
          ]} />
          <Button variant="secondary" size="sm" disabled={action.busy} onClick={() => verify(cleanup.publication_id)} aria-label={`Verify cleanup for trial ${label}`}>
            {action.busy ? "Verifying…" : "Verify cleanup"}
          </Button>
        </div>
      )}
      <p ref={noticeRef} tabIndex={-1} role="status" className="text-muted empty:hidden">{notice}</p>
      {ci && (
        <div className="space-y-2">
          <h4 className="font-medium">CI on live target</h4>
          <ul className="space-y-1">
            {ci.checks.map((check) => (
              <li key={`${check.app_id}:${check.name}`} className="break-words">
                {check.name} (app {check.app_id}) · <EvidenceStatus status={check.status} />
              </li>
            ))}
          </ul>
          <Details label="Live target evidence">
            <Facts rows={[
              ["Pull request", `#${ci.pr_number} (ID ${ci.pr_id})`],
              ["Repository ID", ci.repository_id],
              ["Source ref", <Mono key="source-ref">{ci.source_ref ?? "Unavailable"}</Mono>],
              ["Target ref", <Mono key="target-ref">{ci.target_ref ?? "Unavailable"}</Mono>],
              ["Published head", <Mono key="published-head">{ci.head_sha ?? "Unavailable"}</Mono>],
              ["Published base", <Mono key="published-base">{ci.published_base_sha ?? "Unavailable"}</Mono>],
            ]} />
            {ci.checks.map((check) => (
              <div key={`${check.app_id}:${check.name}`} className="space-y-2">
                <h5 className="font-medium">{check.name} (app {check.app_id})</h5>
                <Facts rows={[
                  ["Check run", check.check_run_id ?? "Unavailable"],
                  ["Observed at", check.observed_at ? <LocalTime key="observed-at" iso={check.observed_at} /> : "Unavailable"],
                  ["Observed base", <Mono key="observed-base">{check.observed_base_sha ?? "Unavailable"}</Mono>],
                ]} />
              </div>
            ))}
          </Details>
        </div>
      )}
    </li>
  );
}

export function ReportEvidence({ report, refresh }: { report: EvalReport; refresh: () => void }) {
  const labels = new Map(report.trials?.map((trial) => [trial.id, trialLabel(trial)]));
  return (
    <>
      <div className="space-y-1 text-sm text-muted">
        <p>{report.timing_notice}</p>
        <p>{report.cost_notice}</p>
      </div>
      {(report.preferences?.length || report.admission_summary.grading?.max_pairwise_runs) ? <Pairwise report={report} labels={labels} /> : null}
      {(report.publications?.length || report.publication_reason) && (
        <Card>
          <section aria-labelledby="publication-results-heading" className="space-y-3">
            <SectionHeading id="publication-results-heading">Publication evidence</SectionHeading>
            {report.publication_reason && <p className="text-sm text-muted">{humanReason(report.publication_reason)}</p>}
            <ul className="space-y-3">
              {report.publications?.map((publication) => (
                <PublicationEvidence key={publication.trial_id} publication={publication} label={labels.get(publication.trial_id) ?? publication.trial_id} refresh={refresh} />
              ))}
            </ul>
            {report.publication_ci_notice && <p className="text-sm text-muted">{report.publication_ci_notice}</p>}
          </section>
        </Card>
      )}
    </>
  );
}
