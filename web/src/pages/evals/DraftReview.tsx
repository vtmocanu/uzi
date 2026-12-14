// The draft review on /evals/:id (PRD #4814 M2): the holdout attach/verify panel and the consent
// ledger with its Confirm button. The page above it already shows the frozen admission summary
// (source, candidates, trials, limits, reviewers, publication); this is the last thing before
// confirmation, so the revision the owner consents to is printed next to every statement and on
// the button itself.
//
// Every server value (endpoints, digests, notices) renders as a React text node.

import { useEffect, useRef, type MutableRefObject } from "react";
import type { EvalGradingConsent, EvalHoldoutMetadata, EvalView } from "../../lib/apiTypes";
import { Alert, Button, Card, cx } from "../../components/ui";
import type { ConsentFlag } from "./confirmGates";
import { formatTrialWall } from "./createForm";
import { Facts, Mono, SectionHeading } from "./evalParts";
import { useDraftReview, type DraftReview as Review, type ReviewNotice } from "./useDraftReview";

const CONFIRM_ANCHOR = "confirm-draft";

/** The top-of-page banner for a draft: nothing runs until the owner confirms at the end of the page. */
export function DraftBanner({ revision }: { revision: number }) {
  return (
    <section aria-labelledby="draft-review-heading" className="rounded-xl border border-brand/40 bg-brand/5 p-5">
      <h2 id="draft-review-heading" className="text-sm font-semibold text-fg">
        Waiting for your confirmation
      </h2>
      <p className="mt-1 max-w-prose text-sm text-muted">
        No trial starts until you confirm revision {revision}. Review what will run below, attach a holdout if you use
        one, then consent and confirm at the end of the page.
      </p>
      <a
        href={`#${CONFIRM_ANCHOR}`}
        className="mt-2 inline-block rounded text-sm font-medium text-brand underline-offset-2 hover:underline"
      >
        Go to confirmation
      </a>
    </section>
  );
}

interface Props {
  evalId: string;
  view: EvalView;
  renderedSeq: number;
  refresh: () => number;
  applyView: (view: EvalView) => number;
  onConfirmed: (view: EvalView, revision: number) => void;
  /** The page's draft-read observer; this review fills it so every read reports its revision here. */
  observeRef: MutableRefObject<(view: EvalView) => void>;
}

export function DraftReview({ evalId, view, renderedSeq, refresh, applyView, onConfirmed, observeRef }: Props) {
  const review = useDraftReview({ evalId, view, renderedSeq, refresh, applyView, onConfirmed });
  const { observeView } = review;
  useEffect(() => {
    observeRef.current = observeView;
    return () => {
      observeRef.current = () => {};
    };
  }, [observeRef, observeView]);

  return (
    <>
      <HoldoutPanel review={review} />
      <ConfirmPanel review={review} view={view} />
    </>
  );
}

// ── Holdout ─────────────────────────────────────────────────────────────────

function NoticeLine({ notice }: { notice: ReviewNotice | null }) {
  if (!notice) return null;
  return <Alert tone={notice.tone} message={notice.text} />;
}

type Receipt = { tone: "ok" | "warn" | "muted"; text: string };

function receiptOf(meta: EvalHoldoutMetadata, review: Review): Receipt {
  if (review.needsReupload === "base_moved") {
    return { tone: "warn", text: "The pinned base moved, so this bundle must be uploaded again and verified." };
  }
  if (review.needsReupload === "required") {
    return {
      tone: "warn",
      text: "Upload the manifest again (the pinned base changed or the stored bundle expired) and verify the new revision.",
    };
  }
  // The hook picks the receipt: the followed attempt, unless a newer attempt superseded it.
  const shown = review.receipt ?? meta;
  switch (shown.verification) {
    case "pending":
    case "active":
      return { tone: "muted", text: "Verifying that the holdout fails on the pinned base…" };
    case "red":
      return review.receiptStale
        ? { tone: "warn", text: "This red receipt no longer counts under the current holdout policy. Verify again." }
        : { tone: "ok", text: "Verified red: the holdout fails on the pinned base. Ready to confirm." };
    case "green":
      return {
        tone: "warn",
        text: "The holdout passes on the pinned base, so it cannot tell a fix apart. Revise the bundle and upload it again.",
      };
    case "ungradable":
      return {
        tone: "warn",
        text: `Verification could not grade the holdout${shown.reason ? ` (${shown.reason})` : ""}. Verify again or revise the bundle.`,
      };
    case "revoked":
      return { tone: "warn", text: "The last verification was stopped before it finished. Verify again." };
    default:
      return { tone: "muted", text: "Not verified yet. Verify that it fails on the pinned base before you confirm." };
  }
}

const RECEIPT_TONE: Record<Receipt["tone"], string> = { ok: "text-ok", warn: "text-warn", muted: "text-muted" };

function HoldoutPanel({ review }: { review: Review }) {
  const { holdout } = review;
  const meta = holdout.kind === "attached" ? holdout.meta : undefined;
  const busy = review.holdoutBusy !== null;
  const receipt = meta ? receiptOf(meta, review) : null;
  const fileHelpId = "holdout-file-help";

  return (
    <Card>
      <section aria-labelledby="holdout-heading" className="space-y-4">
        <div className="space-y-1">
          <SectionHeading id="holdout-heading">Holdout</SectionHeading>
          <p className="max-w-prose text-sm text-muted">
            Optional. A holdout is a test suite the trials never see. Before you confirm, verification must show it fails
            on the pinned base. Each trial's holdout result then reports whether the suite passes on that trial's patch:
            evidence about the fix, not proof that the issue is fixed.
          </p>
        </div>

        {holdout.kind === "loading" && <p className="text-sm text-muted">Checking for an attached holdout…</p>}
        {holdout.kind === "none" && <p className="text-sm text-fg">No holdout is attached to this draft.</p>}
        {holdout.kind === "error" && (
          <p className="text-sm text-warn">The holdout status could not be read. It is read again when the draft changes.</p>
        )}
        {meta && receipt && (
          <>
            <Facts
              rows={[
                ["Version", String(meta.version)],
                ["Bundle digest", <Mono key="bundle">{meta.bundle_digest}</Mono>],
                ["Image digest", <Mono key="image">{meta.image_digest}</Mono>],
                ["Pinned base", <Mono key="base">{meta.base_sha}</Mono>],
                [
                  "Verification",
                  <span key="receipt" data-testid="holdout-receipt" className={RECEIPT_TONE[receipt.tone]}>
                    {receipt.text}
                  </span>,
                ],
              ]}
            />
            {review.attempt && (
              <p className="text-xs text-faint">
                Following verification attempt <Mono>{review.attempt.id}</Mono>
              </p>
            )}
          </>
        )}

        {review.policyBlocked && (
          <div role="alert" className="rounded-lg border border-warn/40 bg-warn/10 px-3 py-2 text-sm text-warn">
            <p className="font-medium">
              Holdouts are disabled by the administrator; this draft cannot be confirmed while a holdout is attached.
            </p>
            <p className="mt-1">
              Ask an administrator to turn holdouts back on, then upload the manifest or verify it again. Or delete this
              draft and create one without a holdout.
            </p>
          </div>
        )}

        <div className="flex flex-col gap-3 border-t border-edge pt-4 sm:flex-row sm:items-end sm:justify-between">
          <div className="min-w-0 space-y-1.5">
            <label htmlFor="holdout-file" className="block text-sm font-medium text-muted">
              {meta ? "Replace the holdout manifest" : "Attach a holdout manifest"}
            </label>
            <input
              key={review.fileInputKey}
              id="holdout-file"
              type="file"
              accept="application/json,.json"
              aria-describedby={fileHelpId}
              disabled={busy}
              onChange={(e) => {
                const file = e.target.files?.[0];
                if (file) review.upload(file);
              }}
              className="block w-full text-sm text-muted file:mr-3 file:rounded-lg file:border-0 file:bg-raised file:px-3 file:py-1.5 file:text-sm file:font-medium file:text-fg hover:file:bg-edge disabled:opacity-50"
            />
            <p id={fileHelpId} className="text-xs text-faint">
              A JSON manifest up to 2 MiB. Its image_digest must name an image your administrator approved. Uploading
              moves the draft to a new revision.
            </p>
          </div>
          {meta && (
            <Button
              variant="secondary"
              onClick={review.verify}
              disabled={busy || review.verifyWait || review.needsReupload !== null}
            >
              {review.holdoutBusy === "verify" ? "Starting verification…" : "Verify holdout"}
            </Button>
          )}
        </div>
        {review.holdoutBusy === "upload" && <p className="text-sm text-muted">Uploading the manifest…</p>}
        <NoticeLine notice={review.holdoutNotice} />
      </section>
    </Card>
  );
}

// ── Consent and confirm ─────────────────────────────────────────────────────

function endpointsOf(g: EvalGradingConsent): string {
  return g.cross_endpoint ? `${g.endpoint} (lead) and ${g.cross_endpoint} (cross)` : g.endpoint;
}

/**
 * The exposure statements. Grading and pairwise follow the CLI's words (api/cmd/uzi/eval.go
 * previewEvalGrading); the separate cross statement is the web's own, since the CLI folds the cross
 * endpoint into its grading line while the API asks for a separate cross consent.
 */
function statements(g: EvalGradingConsent, revision: number): Record<ConsentFlag, string> {
  const endpoints = endpointsOf(g);
  return {
    grading: `Revision ${revision} allows up to ${g.max_runs} grading runs and sends trial diffs to ${endpoints}.`,
    cross: `Revision ${revision} also sends trial diffs to the cross reviewer at ${g.cross_endpoint ?? ""}.`,
    pairwise: `Revision ${revision} also allows up to ${g.max_pairwise_runs ?? 0} pairwise grading runs sending both paired diffs to ${endpoints}.`,
  };
}

const ORDER: ConsentFlag[] = ["grading", "cross", "pairwise"];

function ConfirmPanel({ review, view }: { review: Review; view: EvalView }) {
  const { status, required } = review;
  const grading = view.admission_summary.grading;
  const revision = view.revision;
  const loading = status.blocker === "loading";
  const noticeRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (review.confirmNotice) noticeRef.current?.focus();
  }, [review.confirmNotice]);

  const text = grading ? statements(grading, revision) : null;
  const statusId = "confirm-status";
  const paired = view.admission_summary.paired === true;

  return (
    <section
      id={CONFIRM_ANCHOR}
      aria-labelledby="confirm-heading"
      className="scroll-mt-6 overflow-hidden rounded-xl border-2 border-brand/50 bg-surface"
    >
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-edge px-5 py-4">
        <h2 id="confirm-heading" className="text-sm font-semibold text-fg">
          Consent and confirm
        </h2>
        <RevisionStamp revision={revision} />
      </div>

      <div className="space-y-4 px-5 py-5">
        {/* What confirming starts: the frozen admission mode, chosen at create and not editable here. */}
        <p data-testid="confirm-admission" className="text-sm text-fg">
          {paired ? "Admission: paired (A and B together)" : "Admission: sequential (one trial at a time)"}
        </p>
        <p data-testid="confirm-trial-wall" className="text-sm text-fg">
          Trial time limit: {formatTrialWall(view.admission_summary.trial_wall_seconds)}
        </p>
        {grading && grading.admission_notice && <p className="max-w-prose text-sm text-muted">{grading.admission_notice}</p>}
        {text ? (
          <fieldset className="space-y-3" disabled={loading || review.confirming}>
            <legend className="mb-2 text-sm font-medium text-fg">What you agree to for revision {revision}</legend>
            {ORDER.filter((flag) => required[flag]).map((flag) => (
              <label
                key={flag}
                className={cx(
                  "flex items-start gap-3 rounded-lg border px-3 py-2.5 text-sm transition-colors",
                  status.consent[flag] ? "border-brand/60 bg-brand/5 text-fg" : "border-edge text-fg",
                  loading && "opacity-60",
                )}
              >
                <input
                  type="checkbox"
                  className="mt-0.5 h-4 w-4 shrink-0 accent-brand"
                  checked={status.consent[flag]}
                  onChange={(e) => review.setConsent(flag, e.target.checked, revision)}
                />
                <span className="min-w-0 break-words">{text[flag]}</span>
              </label>
            ))}
          </fieldset>
        ) : (
          <p className="text-sm text-muted">This draft has no model grading, so it needs no grading consent.</p>
        )}

        {review.confirmNotice && (
          <div ref={noticeRef} tabIndex={-1} className="outline-hidden">
            <NoticeLine notice={review.confirmNotice} />
          </div>
        )}

        <div className="flex flex-col gap-3 border-t border-edge pt-4 sm:flex-row sm:items-center sm:justify-between">
          <p id={statusId} role="status" aria-live="polite" className="max-w-prose text-sm text-muted">
            {blockerText(review, revision, paired)}
          </p>
          <Button
            onClick={review.confirm}
            disabled={!status.canConfirm || review.confirming}
            aria-describedby={statusId}
          >
            {review.confirming ? "Confirming…" : `Confirm revision ${revision}`}
          </Button>
        </div>
      </div>
    </section>
  );
}

function blockerText(review: Review, revision: number, paired: boolean): string {
  switch (review.status.blocker) {
    case "loading":
      return "Loading the latest revision of this draft. Consent opens once it is shown.";
    case "policy":
      return "Confirm is unavailable while holdouts are disabled for this attached draft.";
    case "consent":
      return `Tick every statement above to confirm revision ${revision}.`;
    default:
      return paired
        ? "Once confirmed, each round's A and B trials are admitted together, and a round opens only after the previous round's runs finish. None starts if the spend threshold is already reached."
        : "Once confirmed, trials are admitted one at a time. None starts if the spend threshold is already reached.";
  }
}

/**
 * The page's signature for a draft: the revision the owner is consenting to, set apart like a
 * stamp. It is the number the server checks, so it is the one thing the owner should see change.
 */
function RevisionStamp({ revision }: { revision: number }) {
  return (
    <span className="inline-flex items-baseline gap-1.5 rounded-md border border-brand/50 px-2.5 py-1 text-brand">
      <span className="text-xs font-medium">Revision</span>
      <span data-testid="confirm-revision" className="font-mono text-base font-semibold tabular-nums">
        {revision}
      </span>
    </span>
  );
}
