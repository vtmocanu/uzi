// /evals/:id (PRD #4814 M1): one eval's frozen configuration and its trials, polled while it runs.
//
// The route element remounts the page per owner and eval, so no state, read or confirm dialog can
// carry over when either changes. Every value is the server's
// frozen admission summary rendered as text; nothing here recomputes it. A missing eval and
// another owner's eval both answer 404 and render one generic "Eval unavailable" state that
// echoes no server detail.
//
// Reading order follows the PRD's layout reference: identity and status, the two candidates side
// by side, the trial table, then the limits, reviewers and publication the owner agreed to.

import { useEffect, useRef, useState, type ReactNode } from "react";
import { Link, useLocation, useNavigate, useParams } from "react-router-dom";
import { useOptionalAuth } from "../auth/AuthContext";
import { api } from "../lib/api";
import type {
  EvalAdmissionCandidate,
  EvalAdmissionSummary,
  EvalPublicationDisclosure,
  EvalReport,
  EvalReportCandidate,
  EvalReviewer,
  EvalTrial,
  EvalView as EvalViewData,
} from "../lib/apiTypes";
import { formatDuration } from "../lib/evalDuration";
import { evalReasonText } from "../lib/evalReasons";
import { maskRepoPath } from "../lib/demoMask";
import { useDemoMode } from "../lib/demoMode";
import { Alert, Button, Card, ListSkeleton, PageHeader } from "../components/ui";
import { Modal } from "../components/Modal";
import {
  CandidateMark,
  EvalStatusBadge,
  Facts,
  formatWall,
  humanReason,
  isEvalSettled,
  Mono,
  SectionHeading,
  trialLabel,
  TrialStatusBadge,
  useRepoLabels,
} from "./evals/evalParts";
import { DraftBanner, DraftReview } from "./evals/DraftReview";
import {
  effectiveWallSeconds,
  ExtensionList,
  ExtendDialog,
  NearLimitNotice,
  PendingExtendNotice,
  TrialTimeLimitInfo,
  useExtendTimeLimit,
} from "./evals/ExtendTimeLimit";
import { useEvalSnapshot } from "./evals/useEvalSnapshot";
import { CandidateEvidence, ReportEvidence, TrialReportCells, reportIsSettled } from "./evals/EvalReportEvidence";

/** The frozen view shows at most six trial rows (two candidates, up to three trials each). */
const MAX_TRIAL_ROWS = 6;

const CANCELLABLE = new Set(["draft", "running", "grading"]);
const DELETABLE = new Set(["draft", "completed", "cancelled", "failed"]);
const TERMINAL = new Set(["completed", "cancelled", "failed"]);

export function EvalView() {
  const { id = "" } = useParams();
  const ownerID = useOptionalAuth()?.user?.id;
  return <EvalViewPage key={`${ownerID ?? ""}:${id}`} id={id} ownerId={ownerID ?? ""} />;
}

type Notice = { tone: "success" | "info" | "danger"; text: string };

function reasonLine(err: unknown): string {
  const text = evalReasonText(err);
  return text.nextStep ? `${text.message} ${text.nextStep}` : text.message;
}

// The shared reason table's next step for a state conflict is page-neutral; on this page the
// refetched status is right there. A refused cancel and a refused delete say it the same way.
function stateRefusalLine(err: unknown): string {
  const text = evalReasonText(err);
  if (text.reason === "eval_state_conflict") return `${text.message} Its current status is shown below.`;
  return reasonLine(err);
}

// Delete is refused while holdout cleanup is pending. The shared reason text follows the draft
// confirmation table; on this page the action to repeat is the deletion itself.
function deleteRefusalLine(err: unknown): string {
  if (evalReasonText(err).reason === "holdout_teardown_pending") {
    return "Holdout cleanup is still pending. Retry deletion after cleanup finishes.";
  }
  return stateRefusalLine(err);
}

function EvalViewPage({ id, ownerId }: { id: string; ownerId: string }) {
  const navigate = useNavigate();
  const location = useLocation();
  const repoLabel = useRepoLabels();
  // Every draft read reports its revision to the draft review (M2), rendered or not: the
  // confirmation gates track the highest revision any response showed.
  const observeRef = useRef<(view: EvalViewData) => void>(() => {});
  const snap = useEvalSnapshot<EvalViewData>(id, {
    fetcher: (evalId, signal) =>
      api.getEval(evalId, signal).then((view) => {
        if (!signal.aborted) observeRef.current(view);
        return view;
      }),
    idOf: (view) => view.id,
    isSettled: isEvalSettled,
    handoffWhen: (view) => TERMINAL.has(view.status),
  });
  const reportPhase = snap.view !== null && TERMINAL.has(snap.view.status);
  const reportSnap = useEvalSnapshot<EvalReport>(id, {
    enabled: reportPhase,
    report: true,
    fetcher: (evalId, signal) => api.getEvalReport(evalId, signal),
    idOf: (report) => report.id,
    isSettled: reportIsSettled,
  });
  const reportPhaseRef = useRef(reportPhase);
  reportPhaseRef.current = reportPhase;
  const refresh = () => reportPhaseRef.current ? reportSnap.refresh() : snap.refresh();
  const [confirm, setConfirm] = useState<"cancel" | "delete" | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<Notice | null>(null);
  const [extendOpen, setExtendOpen] = useState(false);
  // Issue #5142. The extend response applies at once (the next poll would show it five seconds
  // later); a request with no clear answer stays remembered under this owner and eval, whatever
  // the eval does meanwhile: only a definite answer or an explicit discard forgets it.
  const extend = useExtendTimeLimit(id, ownerId, {
    onExtended: (next, seconds) => {
      // Polling can hand off while the request is outstanding, as it can for Cancel.
      if (reportPhaseRef.current) reportSnap.refresh();
      else snap.applyView(next);
      // The server replays a recorded request with a 200 even after the eval left running, so this
      // answer can describe an eval whose trials no longer run.
      setNotice({
        tone: "success",
        text:
          next.status === "running"
            ? `Time limit extended by ${formatDuration(seconds)}. Trials now run up to ${formatWall(effectiveWallSeconds(next))}.`
            : `Time limit extended by ${formatDuration(seconds)}. The request had been recorded before the eval stopped running.`,
      });
      setExtendOpen(false);
    },
    onEvalMoved: (text) => {
      // Not running any more (or not there): show what the server says, then its current state.
      setNotice({ tone: "danger", text: text.nextStep ? `${text.message} ${text.nextStep}` : `${text.message} Its current status is shown below.` });
      setExtendOpen(false);
      refresh();
    },
  });
  // Each new notice takes focus: the button that opened the dialog may be gone (a cancelled eval
  // offers no Cancel), and focus must not fall to <body>.
  const noticeRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (notice) noticeRef.current?.focus();
  }, [notice]);
  // Arriving from the create form, the new draft's heading takes focus once it is shown, so focus
  // does not stay on <body> after the form's button went away.
  const arrivedFromCreate = (location.state as { evalCreated?: unknown } | null)?.evalCreated === true;
  const headingRef = useRef<HTMLHeadingElement>(null);
  const arrivalFocusedRef = useRef(false);
  const shown = snap.view !== null;
  useEffect(() => {
    if (!arrivedFromCreate || !shown || arrivalFocusedRef.current) return;
    arrivalFocusedRef.current = true;
    headingRef.current?.focus();
    // Clear the one-shot flag from history so a reload or Back does not move focus again.
    navigate({ pathname: location.pathname, search: location.search, hash: location.hash }, { replace: true, state: null });
  }, [arrivedFromCreate, shown, navigate, location.pathname, location.search, location.hash]);
  // The extend dialog gives focus back to the control that opened it. When the owner discards a
  // request after the eval stopped running, that control (the notice's Review button) is gone and
  // no notice follows, so the heading takes focus rather than <body>. This runs after the dialog's
  // own restore, so it only acts when that restore had nothing to land on.
  const extendWasOpenRef = useRef(false);
  useEffect(() => {
    const active = document.activeElement;
    if (extendWasOpenRef.current && !extendOpen && (active === null || active === document.body)) headingRef.current?.focus();
    extendWasOpenRef.current = extendOpen;
  }, [extendOpen]);

  if (snap.unavailable || reportSnap.unavailable) return <Unavailable />;

  const report = reportSnap.view;
  const view = report ?? snap.view;
  if (!view) {
    return (
      <div className="space-y-6">
        <PageHeader title="Eval" backTo="/evals" backLabel="Evals" />
        <ReconnectStatus reconnecting={snap.reconnecting} />
        <ListSkeleton rows={4} />
      </div>
    );
  }

  const repo = repoLabel(view.repo_id);
  const summary = view.admission_summary;

  const cancel = () => {
    setBusy(true);
    api.cancelEval(view.id).then(
      (next) => {
        // Polling can hand off while Cancel is outstanding. Refresh the current report so it
        // sees any publication authority revoked by the mutation.
        if (reportPhaseRef.current) reportSnap.refresh();
        else snap.applyView(next);
        // Cancel answers 200 for an eval that already finished (control.go treats a terminal eval
        // as success), so the returned status, not the 200, says what happened.
        setNotice(
          next.status === "cancelled"
            ? { tone: "success", text: "Eval cancelled." }
            : { tone: "info", text: "This eval had already finished; its current status is shown below." },
        );
        setBusy(false);
        setConfirm(null);
      },
      (err: unknown) => {
        // A 409 eval_state_conflict means the eval's state changed under the cancel: say so, then
        // show its current state, which the refetch below renders on this page.
        setNotice({ tone: "danger", text: stateRefusalLine(err) });
        refresh();
        setBusy(false);
        setConfirm(null);
      },
    );
  };

  const remove = () => {
    setBusy(true);
    api.deleteEval(view.id).then(
      () => navigate("/evals", { replace: true, state: { evalDeleted: true } }),
      (err: unknown) => {
        // holdout_teardown_pending: the eval stays until cleanup is confirmed.
        setNotice({ tone: "danger", text: deleteRefusalLine(err) });
        refresh();
        setBusy(false);
        setConfirm(null);
      },
    );
  };

  const canCancel = CANCELLABLE.has(view.status);
  const canDelete = DELETABLE.has(view.status);
  const canExtend = view.status === "running";
  const openExtend = () => {
    setNotice(null);
    // The last answer belongs to the dialog that drew it; a dialog opened again starts clean.
    extend.clearAnswer();
    setExtendOpen(true);
  };

  return (
    <div className="space-y-6">
      <PageHeader
        titleNode={
          <div className="space-y-2">
            <h1 ref={headingRef} tabIndex={-1} className="text-xl font-semibold tracking-tight break-words outline-hidden">
              <Link to="/evals" className="text-muted underline-offset-2 hover:text-fg hover:underline">
                Evals
              </Link>
              <span className="text-faint">{" / "}</span>
              {repo} · Issue #{view.issue_iid}
            </h1>
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-sm text-muted">
              <EvalStatusBadge status={view.status} />
              <span>Revision {view.revision}</span>
              <ReconnectStatus reconnecting={reportPhase ? reportSnap.reconnecting : snap.reconnecting} inline />
            </div>
          </div>
        }
        actions={
          (reportPhase || canCancel || canDelete || canExtend) && (
            <>
              {reportPhase && (
                <Button variant="secondary" onClick={refresh}>Refresh report</Button>
              )}
              {canExtend && (
                <Button variant="secondary" onClick={openExtend}>
                  Extend time limit…
                </Button>
              )}
              {canCancel && (
                <Button variant="secondary" onClick={() => { setNotice(null); setConfirm("cancel"); }}>
                  Cancel eval
                </Button>
              )}
              {canDelete && (
                <Button variant="danger" onClick={() => { setNotice(null); setConfirm("delete"); }}>
                  Delete eval
                </Button>
              )}
            </>
          )
        }
      />

      {notice && (
        <div ref={noticeRef} tabIndex={-1} className="outline-hidden">
          <Alert tone={notice.tone} message={notice.text} />
        </div>
      )}
      {view.failure_reason && (
        <p className="text-sm text-danger">This eval failed: {humanReason(view.failure_reason)}.</p>
      )}

      {view.status === "draft" && <DraftBanner revision={view.revision} />}

      <NearLimitNotice view={view} onExtend={openExtend} />
      {/* Not gated on canExtend: a request the server may have recorded is reviewed and retried after the eval left running too. */}
      {extend.intent && !extendOpen && <PendingExtendNotice intent={extend.intent} onReview={openExtend} />}

      <FrozenIdentity view={view} repo={repo} />
      <Candidates candidates={summary.candidates ?? (summary.candidate ? [summary.candidate] : [])} counts={report?.candidate_counts} />
      {reportPhase && !report && !reportSnap.reconnecting && <p role="status" className="text-sm text-muted">Loading report…</p>}
      <Trials trials={view.trials ?? []} settled={reportPhase} report={report} />
      {report && <ReportEvidence report={report} refresh={reportSnap.refresh} />}

      <div className="grid gap-4 lg:grid-cols-2">
        <LimitsAndSpend view={view} />
        <Reviewers summary={summary} />
        {summary.publication && <Publication disclosure={summary.publication} draft={view.status === "draft"} />}
      </div>

      {view.status === "draft" && (
        <DraftReview
          evalId={id}
          view={view}
          renderedSeq={snap.renderedSeq}
          refresh={snap.refresh}
          applyView={snap.applyView}
          observeRef={observeRef}
          onConfirmed={(next, revision) => {
            snap.applyView(next);
            setNotice(confirmedNotice(next, revision));
          }}
        />
      )}

      {extendOpen && <ExtendDialog view={view} extend={extend} onClose={() => setExtendOpen(false)} />}

      {confirm === "cancel" && (
        <ConfirmDialog
          title="Cancel this eval?"
          body="Trials that are running stop, and no further trials start. A cancelled eval cannot be resumed."
          keepLabel="Keep the eval"
          actLabel={busy ? "Cancelling…" : "Cancel eval"}
          busy={busy}
          onKeep={() => setConfirm(null)}
          onAct={cancel}
        />
      )}
      {confirm === "delete" && (
        <ConfirmDialog
          title="Delete this eval?"
          body="The eval, its frozen configuration and its trial rows leave your eval list. Runs it started stay in Runs. This cannot be undone."
          keepLabel="Keep the eval"
          actLabel={busy ? "Deleting…" : "Delete eval"}
          busy={busy}
          onKeep={() => setConfirm(null)}
          onAct={remove}
        />
      )}
    </div>
  );
}

// A confirm can succeed without starting anything (a spend threshold already reached admits no
// trial), so the notice says what the returned view shows rather than what usually happens.
function confirmedNotice(next: EvalViewData, revision: number): Notice {
  const trials = next.trials ?? [];
  if (trials.some((t) => t.run_id)) {
    return {
      tone: "success",
      text: next.admission_summary.paired
        ? `Revision ${revision} confirmed. The first round's trials were admitted together; later rounds follow once each round finishes.`
        : `Revision ${revision} confirmed. The first trial has started; the others follow one at a time.`,
    };
  }
  const reasons = [...new Set(trials.map((t) => t.failure_reason).filter((r): r is string => Boolean(r)))];
  if (reasons.includes("spend_threshold")) {
    return {
      tone: "info",
      text: `Revision ${revision} confirmed, but no trial started: the spend threshold was already reached.`,
    };
  }
  if (reasons.length === 1) {
    return { tone: "info", text: `Revision ${revision} confirmed, but no trial started: ${humanReason(reasons[0]).toLowerCase()}.` };
  }
  return { tone: "info", text: `Revision ${revision} confirmed. No trial has started yet; the trial table shows when one does.` };
}

// One generic state for a missing id, a foreign id and a malformed id: it names no reason and
// echoes nothing the server said.
function Unavailable() {
  return (
    <div className="space-y-6">
      <PageHeader title="Eval unavailable" backTo="/evals" backLabel="Evals" />
      <div className="max-w-prose space-y-3 rounded-xl border border-dashed border-edge p-6 text-sm text-muted">
        <p>This eval does not exist, or it is not yours to view.</p>
        <Link to="/evals" className="inline-block font-medium text-brand underline-offset-2 hover:underline">
          Back to Evals
        </Link>
      </div>
    </div>
  );
}

// The polite live region is always mounted, so the word is announced when it appears.
function ReconnectStatus({ reconnecting, inline = false }: { reconnecting: boolean; inline?: boolean }) {
  return (
    <span role="status" aria-live="polite" className={inline ? "text-warn" : "block text-sm text-warn"}>
      {reconnecting ? "Reconnecting…" : ""}
    </span>
  );
}

function FrozenIdentity({ view, repo }: { view: EvalViewData; repo: string }) {
  const s = view.admission_summary;
  return (
    <Card>
      <section aria-labelledby="frozen-heading" className="space-y-4">
        <SectionHeading id="frozen-heading">Frozen source</SectionHeading>
        <Facts
          rows={[
            ["Repository", repo],
            [
              "Issue",
              <Link
                key="issue"
                to={`/repos/${encodeURIComponent(view.repo_id)}/issues/${view.issue_iid}`}
                className="font-medium text-brand underline-offset-2 hover:underline"
              >
                #{view.issue_iid}
              </Link>,
            ],
            ["Issue digest", <Mono key="digest">{s.issue_digest}</Mono>],
            ["Base commit", <Mono key="base">{s.base_sha}</Mono>],
            ["Status", <EvalStatusBadge key="status" status={view.status} />],
            ["Revision", String(view.revision)],
          ]}
        />
      </section>
    </Card>
  );
}

const HARNESS: Record<string, string> = { claude: "Claude", codex: "Codex" };
const harnessName = (harness: string) => HARNESS[harness] ?? harness;

function Candidates({ candidates, counts }: { candidates: EvalAdmissionCandidate[]; counts?: EvalReportCandidate[] | null }) {
  if (candidates.length === 0) return null;
  return (
    <section aria-labelledby="candidates-heading" className="space-y-3">
      <SectionHeading id="candidates-heading">Candidates</SectionHeading>
      <ul className="grid gap-4 sm:grid-cols-2">
        {candidates.map((c) => (
          <li key={c.label} className="rounded-xl border border-edge bg-surface p-5">
            <div className="mb-4 flex items-center gap-3">
              <CandidateMark label={c.label} size="lg" />
              <div className="min-w-0">
                <h3 className="text-sm font-semibold text-fg">Candidate {c.label.toUpperCase()}</h3>
                <p className="text-xs text-muted">{c.trials === 1 ? "1 trial" : `${c.trials} trials`}</p>
              </div>
            </div>
            <Facts
              rows={[
                ["Harness", harnessName(c.harness)],
                ["Model", <Mono key="model">{c.model}</Mono>],
                ["Effort", c.effort ?? "Default"],
                ...(c.provider_id ? ([["Provider", <Mono key="provider">{c.provider_id}</Mono>]] as [string, ReactNode][]) : []),
              ]}
            />
            <CandidateEvidence count={counts?.find((count) => count.label === c.label)} />
          </li>
        ))}
      </ul>
    </section>
  );
}

// The pinned trial column. Its divider is an inset shadow, not a border: under border-collapse a
// sticky cell's border belongs to the table grid and stays behind when the column scrolls, so the
// scrolled cells would slide under a borderless edge.
const STICKY_CELL =
  "sticky left-0 z-10 w-px whitespace-nowrap bg-surface px-4 py-3 shadow-[inset_-1px_0_0_0_rgb(var(--edge))]";

// settled: the eval is terminal, so a trial without a run will never get one.
function Trials({ trials, settled, report }: { trials: EvalTrial[]; settled: boolean; report: EvalReport | null }) {
  const rows = trials.slice(0, MAX_TRIAL_ROWS);
  // The server adds these fields only to a report with a holdout.
  const showHoldout = report?.trials?.some((trial) =>
    trial.holdout !== undefined || trial.model_verdict !== undefined || trial.joined_verdict !== undefined,
  ) ?? false;
  return (
    <section aria-labelledby="trials-heading" className="space-y-3">
      <SectionHeading id="trials-heading">Trials</SectionHeading>
      {rows.length === 0 ? (
        <p className="text-sm text-muted">No trial rows yet.</p>
      ) : (
        // Scrolls sideways on a narrow screen; the trial label column stays pinned so every row
        // keeps its name. Focusable so a keyboard user can scroll it.
        <div
          role="region"
          aria-label="Trial table"
          tabIndex={0}
          data-testid="trial-scroller"
          onFocus={(event) => {
            if (event.target !== event.currentTarget && event.target instanceof HTMLElement) {
              event.target.scrollIntoView?.({ block: "nearest", inline: "nearest" });
            }
          }}
          className="overflow-x-auto scroll-pl-24 scroll-pr-2 rounded-xl border border-edge bg-surface"
        >
          <table className="w-full min-w-[34rem] text-left text-sm">
            <thead>
              <tr className="border-b border-edge text-[12.5px] text-muted">
                <th scope="col" className={`${STICKY_CELL} font-medium`}>
                  Trial
                </th>
                <th scope="col" className="px-4 py-3 font-medium">Status</th>
                <th scope="col" className="px-4 py-3 font-medium">Reason</th>
                <th scope="col" className="px-4 py-3 font-medium">Run</th>
                {report && ["Implementation", "Lead grade", ...(report.admission_summary.grading?.cross_reviewer ? ["Cross grade"] : []), ...(showHoldout ? ["Holdout and joined verdict"] : []), "Patch"].map((header) => (
                  <th key={header} scope="col" className="px-4 py-3 font-medium">{header}</th>
                ))}
              </tr>
            </thead>
            <tbody className="divide-y divide-edge">
              {rows.map((t) => {
                const label = trialLabel(t);
                return (
                  <tr key={t.id}>
                    <th
                      scope="row"
                      className={`${STICKY_CELL} font-semibold text-fg`}
                    >
                      <span className="inline-flex items-center gap-2">
                        <CandidateMark label={t.candidate} />
                        {label}
                      </span>
                    </th>
                    <td className="px-4 py-3">
                      <TrialStatusBadge status={t.status} reason={t.failure_reason} />
                      {t.time_limit && <TrialTimeLimitInfo limit={t.time_limit} />}
                    </td>
                    <td className="px-4 py-3 text-muted">{t.failure_reason ? humanReason(t.failure_reason) : ""}</td>
                    <td className="px-4 py-3">
                      {t.run_id ? (
                        <Link
                          to={`/runs/${encodeURIComponent(t.run_id)}`}
                          aria-label={`Open the run for trial ${label}`}
                          className="font-medium text-brand underline-offset-2 hover:underline"
                        >
                          Open run
                        </Link>
                      ) : (
                        <span className="text-faint">{settled || t.failure_reason ? "No run" : "No run yet"}</span>
                      )}
                    </td>
                    {report && <TrialReportCells report={report} trial={t} showHoldout={showHoldout} />}
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}

const usd = (amount: number) =>
  amount.toLocaleString(undefined, { style: "currency", currency: "USD", minimumFractionDigits: 2, maximumFractionDigits: 2 });

// null means a candidate has no cost history: the estimate is unknown, never zero.
function spendText(amount: number | null): string {
  return amount === null || !Number.isFinite(amount) ? "No estimate" : `≈ ${usd(amount)} (estimate)`;
}

function More({ summary, children }: { summary: string; children: ReactNode }) {
  return (
    <details className="group text-sm">
      {/* The global focus ring (index.css) does not cover <summary>; this gives it the same one. */}
      <summary className="cursor-pointer select-none rounded font-medium text-muted outline-hidden hover:text-fg focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-ink">
        {summary}
      </summary>
      <div className="mt-2 space-y-2 break-words text-muted">{children}</div>
    </details>
  );
}

function LimitsAndSpend({ view }: { view: EvalViewData }) {
  const summary = view.admission_summary;
  const extensions = view.wall_extensions ?? [];
  return (
    <Card>
      <section aria-labelledby="limits-heading" className="space-y-4">
        <SectionHeading id="limits-heading">Limits and spend</SectionHeading>
        <Facts
          rows={[
            ["Admission", summary.paired ? "Paired: each round's A and B trials together" : "Sequential: one trial at a time"],
            ["Max trials", String(summary.max_trials)],
            ["Trial wall time", formatWall(summary.trial_wall_seconds)],
            // The frozen limit above is the base; the ledger below is what the owner added since.
            ...(extensions.length > 0
              ? ([
                  ["Current trial wall time", formatWall(effectiveWallSeconds(view))],
                  ["Extensions", <ExtensionList key="extensions" extensions={extensions} />],
                ] as [string, ReactNode][])
              : []),
            ["Estimated spend", spendText(summary.estimated_spend_usd)],
            ...(summary.spend_threshold_usd !== undefined
              ? ([["Spend threshold", usd(summary.spend_threshold_usd)]] as [string, ReactNode][])
              : []),
            ...(summary.max_iterations !== undefined
              ? ([["Max iterations per trial", String(summary.max_iterations)]] as [string, ReactNode][])
              : []),
            ...(summary.plan_max_revisions !== undefined
              ? ([["Max plan revisions per trial", String(summary.plan_max_revisions)]] as [string, ReactNode][])
              : []),
          ]}
        />
        <p className="text-sm text-fg">In-run cross-check: off for trials</p>
        {summary.has_repo_env && (
          <p className="text-sm text-warn">This repository has environment variables. Eval trials run without them.</p>
        )}
        <More summary="Spend and capacity notices">
          <p>{summary.spend_notice}</p>
          <p>{summary.capacity_notice}</p>
        </More>
      </section>
    </Card>
  );
}

function reviewerText(r: EvalReviewer): string {
  const parts = [harnessName(r.harness), r.model];
  if (r.effort) parts.push(`${r.effort} effort`);
  if (r.provider) parts.push(`provider ${r.provider}`);
  return parts.join(", ");
}

function Reviewers({ summary }: { summary: EvalAdmissionSummary }) {
  const g = summary.grading;
  return (
    <Card>
      <section aria-labelledby="reviewers-heading" className="space-y-4">
        <SectionHeading id="reviewers-heading">Reviewers</SectionHeading>
        {!g ? (
          <p className="text-sm text-muted">This eval has no model grading.</p>
        ) : (
          <>
            <Facts
              rows={[
                ["Lead reviewer", reviewerText(g.lead_reviewer)],
                ["Cross reviewer", g.cross_reviewer ? reviewerText(g.cross_reviewer) : "None"],
                ["Rubric version", String(g.rubric_version)],
                ["Max grading runs", String(g.max_runs)],
                ...(g.max_pairwise_runs
                  ? ([["Max pairwise runs", String(g.max_pairwise_runs)]] as [string, ReactNode][])
                  : []),
              ]}
            />
            <More summary="Grading endpoints and notice">
              <p>
                Lead reviewer endpoint: <Mono>{g.endpoint}</Mono>
              </p>
              {g.cross_endpoint && (
                <p>
                  Cross reviewer endpoint: <Mono>{g.cross_endpoint}</Mono>
                </p>
              )}
              <p>{g.admission_notice}</p>
            </More>
          </>
        )}
      </section>
    </Card>
  );
}

const LOCAL_REASON: Record<string, string> = {
  repository_opted_out: "The repository opted out of draft pull requests.",
  local_requested: "Local publication was requested.",
};

// pending: the eval is an unconfirmed draft, so the disclosure is part of what the owner is about
// to agree to and the exposure notice shows in full rather than behind a disclosure.
function Publication({ disclosure: d, draft: pending }: { disclosure: EvalPublicationDisclosure; draft: boolean }) {
  // The repository path is a display value: demo mode masks it like the heading and frozen source.
  const demo = useDemoMode();
  const draft = d.mode === "draft_pr";
  const checks = d.expected_check_pairs ?? [];
  const rows: [string, ReactNode][] = [["Mode", draft ? "Draft pull requests" : "Local only"]];
  if (d.reason) rows.push(["Why", LOCAL_REASON[d.reason] ?? humanReason(d.reason)]);
  if (d.repository) rows.push(["Repository", maskRepoPath(d.repository, demo)]);
  if (draft && d.target_ref) rows.push(["Target", <Mono key="target">{d.target_ref}</Mono>]);
  if (draft) rows.push(["Max draft pull requests", String(d.max_drafts)]);
  if (draft && d.audience) rows.push(["Audience", humanReason(d.audience)]);
  if (draft) {
    rows.push([
      "Expected checks",
      checks.length === 0 ? (
        "None"
      ) : (
        <ul key="checks" className="space-y-0.5">
          {checks.map((c) => (
            <li key={`${c.app_id}:${c.name}`}>
              {c.name} <span className="text-muted">(app {c.app_id})</span>
            </li>
          ))}
        </ul>
      ),
    ]);
  }
  return (
    <Card>
      <section aria-labelledby="publication-heading" className="space-y-4">
        <SectionHeading id="publication-heading">Publication</SectionHeading>
        <Facts rows={rows} />
        {d.automation_notice &&
          (pending ? (
            <p className="text-sm text-warn">{d.automation_notice}</p>
          ) : (
            <More summary="What draft pull requests expose">
              <p>{d.automation_notice}</p>
            </More>
          ))}
      </section>
    </Card>
  );
}

function ConfirmDialog({
  title,
  body,
  keepLabel,
  actLabel,
  busy,
  onKeep,
  onAct,
}: {
  title: string;
  body: string;
  keepLabel: string;
  actLabel: string;
  busy: boolean;
  onKeep: () => void;
  onAct: () => void;
}) {
  return (
    <Modal label={title} onClose={() => !busy && onKeep()} closeOnBackdrop={!busy}>
      <div className="my-8 w-full max-w-md overflow-hidden rounded-2xl border border-edge-strong bg-surface shadow-2xl">
        <div className="border-b border-edge px-5 py-4">
          <h2 className="text-base font-semibold">{title}</h2>
        </div>
        <p className="px-5 py-5 text-sm text-muted">{body}</p>
        <div className="inset-panel flex items-center justify-end gap-2 border-t border-edge bg-ink/40 px-5 py-3.5">
          <Button variant="ghost" size="sm" disabled={busy} onClick={onKeep}>
            {keepLabel}
          </Button>
          <Button variant="dangerSolid" size="sm" disabled={busy} onClick={onAct}>
            {actLabel}
          </Button>
        </div>
      </div>
    </Modal>
  );
}
