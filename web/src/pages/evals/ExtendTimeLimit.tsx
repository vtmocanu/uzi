// The owner's extend of a running eval's trial time limit (issue #5142): the hook that sends the
// request, the dialog that offers it, the near-limit notice and the per-trial and per-extension
// text. The detail page (EvalView.tsx) mounts these; the rules about WHEN a request may be
// forgotten live in extendIntent.ts.
//
// Every number here is the server's: the limit, the percentage used and the delivery states come
// from the eval view and are rendered as text. The one value the page computes is the preview in
// the dialog ("the new limit is ..."), which is the view's current limit plus what the owner picks.

import { useCallback, useId, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { api } from "../../lib/api";
import type { EvalExtensionDelivery, EvalTrialTimeLimit, EvalView, EvalWallExtension } from "../../lib/apiTypes";
import { formatDuration } from "../../lib/evalDuration";
import { extendRefusalText, extendUnclearText, type EvalReasonText } from "../../lib/evalReasons";
import { Alert, Badge, Button, Input, cx } from "../../components/ui";
import { Modal } from "../../components/Modal";
import { formatWall, LocalTime, trialLabel } from "./evalParts";
import {
  clearIntent,
  isDefiniteExtendAnswer,
  newExtendKey,
  parseExtendMinutes,
  readIntent,
  writeIntent,
  type ExtendIntent,
} from "./extendIntent";

const lineOf = (text: EvalReasonText): string => (text.nextStep ? `${text.message} ${text.nextStep}` : text.message);

/** What a trial that starts now would be stamped with. A server that sends no effective limit leaves the frozen one. */
export function effectiveWallSeconds(view: EvalView): number {
  const effective = view.effective_trial_wall_seconds;
  return Number.isSafeInteger(effective) && effective > 0 ? effective : view.admission_summary.trial_wall_seconds;
}

// ── The request ──────────────────────────────────────────────────────────────

/** The newest answer the dialog still has to show: a refusal, or a failure that left the request open. */
interface Answer {
  kind: "refused" | "unclear";
  text: EvalReasonText;
}

export interface ExtendControl {
  /** The request that may or may not have been recorded; null when nothing is outstanding. */
  intent: ExtendIntent | null;
  busy: boolean;
  /** True while the first try of a request just started is out: it has not failed to answer yet, so nothing is unclear. */
  fresh: boolean;
  answer: Answer | null;
  /** Sends a new request: a fresh key, stored before it goes out so a reload can retry it. */
  start: (seconds: number) => void;
  /** Sends the outstanding request again, unchanged. The server replays it rather than extending twice. */
  retry: () => void;
  /** Forgets the outstanding request. A later request is a new one and can add time a second time. */
  discard: () => void;
  /** Forgets the last answer, so a dialog opened again does not show one that an earlier opening drew. */
  clearAnswer: () => void;
}

export function useExtendTimeLimit(
  evalId: string,
  ownerId: string,
  handlers: {
    /** A 200: the view after the extension (a replay of a recorded request answers it too). */
    onExtended: (view: EvalView, seconds: number) => void;
    /** The eval is no longer running, or no longer there: there is nothing to extend. */
    onEvalMoved: (text: EvalReasonText) => void;
  },
): ExtendControl {
  const [intent, setIntent] = useState<ExtendIntent | null>(() => readIntent(ownerId, evalId));
  const [busy, setBusy] = useState(false);
  const [fresh, setFresh] = useState(false);
  const [answer, setAnswer] = useState<Answer | null>(null);
  const handlersRef = useRef(handlers);
  handlersRef.current = handlers;

  const send = (next: ExtendIntent, firstTry: boolean) => {
    setBusy(true);
    setFresh(firstTry);
    setAnswer(null);
    // A throw before the request leaves is as unclear as one after it, so it takes the same path.
    Promise.resolve()
      .then(() => api.extendEval(evalId, { seconds: next.seconds, idempotency_key: next.key }))
      .then(
        (view) => {
          clearIntent(ownerId, evalId, next.key);
          setIntent(null);
          setBusy(false);
          setFresh(false);
          handlersRef.current.onExtended(view, next.seconds);
        },
        (err: unknown) => {
          setBusy(false);
          setFresh(false);
          if (!isDefiniteExtendAnswer(err)) {
            // Keep {key, seconds}: it may have been recorded, and only a retry can find out.
            setAnswer({ kind: "unclear", text: extendUnclearText(err) });
            return;
          }
          clearIntent(ownerId, evalId, next.key);
          setIntent(null);
          const text = extendRefusalText(err);
          if (text.reason === "eval_state_conflict" || text.reason === "eval_resource_not_found") {
            handlersRef.current.onEvalMoved(text);
            return;
          }
          setAnswer({ kind: "refused", text });
        },
      );
  };

  const start = (seconds: number) => {
    const next: ExtendIntent = { key: newExtendKey(), seconds };
    writeIntent(ownerId, evalId, next);
    setIntent(next);
    send(next, true);
  };

  const retry = () => {
    if (intent) send(intent, false);
  };

  const discard = useCallback(() => {
    clearIntent(ownerId, evalId);
    setIntent((current) => (current === null ? current : null));
    setAnswer((current) => (current === null ? current : null));
  }, [ownerId, evalId]);

  const clearAnswer = useCallback(() => setAnswer(null), []);

  return { intent, busy, fresh, answer, start, retry, discard, clearAnswer };
}

// ── The dialog ───────────────────────────────────────────────────────────────

const PRESETS = [
  { value: "1h", seconds: 3600, label: "1 hour" },
  { value: "2h", seconds: 7200, label: "2 hours" },
  { value: "4h", seconds: 14400, label: "4 hours" },
] as const;
const OPTIONS: { value: string; label: string }[] = [...PRESETS, { value: "custom", label: "Custom" }];

export function ExtendDialog({ view, extend, onClose }: { view: EvalView; extend: ExtendControl; onClose: () => void }) {
  const { busy, fresh, answer } = extend;
  // The request is stored before it is sent, but it is unclear only once a try has failed to answer.
  const intent = fresh ? null : extend.intent;
  const [choice, setChoice] = useState<string>("1h");
  const [custom, setCustom] = useState("");
  const [discarding, setDiscarding] = useState(false);
  // Names why the stopped view has nothing to extend, so the Close button that takes focus there reads it.
  const stoppedReasonId = useId();
  // Names what Retry does once the eval is not running (no new extend can start, and a request the server
  // never recorded is refused), so the Retry button that takes focus when the earlier-request view is
  // reached from the picker or the discard warning reads it. Running, Retry's own name says enough.
  const retryNotRunningId = useId();
  const current = effectiveWallSeconds(view);
  // Only a running eval has a trial to extend. Once it is not running no new duration is offered; a
  // request that may have been recorded is still reviewed, retried and discarded here.
  const running = view.status === "running";

  const customMinutes = parseExtendMinutes(custom);
  const customInvalid = choice === "custom" && custom.trim() !== "" && customMinutes === null;
  const seconds =
    choice === "custom"
      ? customMinutes === null
        ? null
        : customMinutes * 60
      : (PRESETS.find((p) => p.value === choice)?.seconds ?? null);

  const close = () => {
    if (!busy) onClose();
  };

  // The dialog has four views. Each is keyed below, so a switch mounts new elements: the discard
  // view's "Discard the earlier request" and the picker's "Extend time limit" are both the last
  // button of a footer, and React would otherwise reuse the one <button> for both, so a second
  // activation of Discard would press Extend and send a request nobody chose. The picker stays
  // while a first try is out, so the view does not change under a request that is still pending.
  const mode = intent && discarding ? "discard" : intent ? "intent" : running || busy ? "picker" : "stopped";
  // A switch also removes the button that had focus, which leaves focus on <body>, outside the
  // dialog's Tab trap. The control a view marks with takeFocus gets it, and that is never an Extend
  // button. The view shown on open is skipped: Modal's own effect, which runs after this one, records
  // what had focus as the element to return it to on close and then focuses the dialog, so focusing a
  // control here first would make Modal return focus to that control, gone by then, not to the opener.
  const focusTarget = useRef<HTMLElement | null>(null);
  const takeFocus = useCallback((el: HTMLElement | null) => {
    focusTarget.current = el;
  }, []);
  const shownMode = useRef(mode);
  useLayoutEffect(() => {
    if (shownMode.current === mode) return;
    shownMode.current = mode;
    focusTarget.current?.focus();
  }, [mode]);

  let body: ReactNode;
  let footer: ReactNode;
  if (intent && discarding) {
    body = (
      <>
        <p>
          The earlier request to extend by <span className="font-medium text-fg">{formatDuration(intent.seconds)}</span> may
          already have been recorded.
        </p>
        <Alert
          tone="warning"
          message={
            running
              ? "A new extend is a separate request, so both can add time. Check Extensions under Limits and spend before you start one."
              : "Discarding only forgets the request here; it does not undo it. Keep the request and Retry to learn whether the server recorded it."
          }
        />
      </>
    );
    footer = (
      <>
        <Button ref={takeFocus} variant="ghost" size="sm" onClick={() => setDiscarding(false)}>
          Keep the earlier request
        </Button>
        <Button
          variant="dangerSolid"
          size="sm"
          onClick={() => {
            setDiscarding(false);
            extend.discard();
          }}
        >
          Discard the earlier request
        </Button>
      </>
    );
  } else if (intent) {
    body = (
      <>
        <p>
          An earlier request to extend each trial's time limit by{" "}
          <span className="font-medium text-fg">{formatDuration(intent.seconds)}</span> did not get a clear answer. The server may
          or may not have recorded it.
        </p>
        {answer?.kind === "unclear" && <Alert tone="danger" message={lineOf(answer.text)} />}
        {running ? (
          <p>
            Retry sends the same request, so a request the server already recorded is not added a second time. To add a different
            duration, discard it and start a new extend.
          </p>
        ) : (
          <p id={retryNotRunningId}>
            The eval is no longer running, so no new extend can start. Retry sends the same request: one the server already
            recorded is not added a second time, and one it did not record is refused. To forget this request, discard it.
          </p>
        )}
      </>
    );
    footer = (
      <div className="flex w-full flex-col items-stretch gap-2">
        <Button
          ref={takeFocus}
          className="h-auto! min-h-9 whitespace-normal py-1.5 text-center"
          disabled={busy}
          aria-describedby={running ? undefined : retryNotRunningId}
          onClick={extend.retry}
        >
          {busy ? "Retrying…" : "Retry (sends the same request; it will not extend twice)"}
        </Button>
        <Button variant="secondary" disabled={busy} onClick={() => setDiscarding(true)}>
          {running ? "Discard and start a new extend" : "Discard the earlier request…"}
        </Button>
        <Button variant="ghost" disabled={busy} onClick={close}>
          Close
        </Button>
      </div>
    );
  } else if (mode === "stopped") {
    body = (
      <>
        <p id={stoppedReasonId}>The eval is no longer running, so its trials cannot be extended.</p>
        {answer?.kind === "refused" && <Alert tone="danger" message={lineOf(answer.text)} />}
      </>
    );
    footer = (
      <Button ref={takeFocus} variant="secondary" size="sm" aria-describedby={stoppedReasonId} onClick={close}>
        Close
      </Button>
    );
  } else {
    body = (
      <>
        <p>The added time applies to every running trial and to trials that start later. It cannot be undone.</p>
        <p>
          Each trial's limit is now <span className="font-medium text-fg">{formatWall(current)}</span>.
        </p>
        {answer?.kind === "refused" && <Alert tone="danger" message={lineOf(answer.text)} />}
        <fieldset className="space-y-2">
          <legend className="mb-1 text-sm font-medium text-fg">Add time to each trial</legend>
          <div className="grid grid-cols-2 gap-2">
            {OPTIONS.map((o) => (
              <label
                key={o.value}
                className={cx(
                  "flex cursor-pointer items-center gap-2.5 rounded-lg border px-3 py-2 text-sm",
                  choice === o.value ? "border-brand/60 bg-brand/5 text-fg" : "border-edge text-muted hover:border-edge-strong",
                )}
              >
                <input
                  ref={choice === o.value ? takeFocus : undefined}
                  type="radio"
                  name="extend-duration"
                  value={o.value}
                  className="h-4 w-4 shrink-0 accent-brand"
                  checked={choice === o.value}
                  disabled={busy}
                  onChange={() => setChoice(o.value)}
                />
                <span className="font-medium text-fg">{o.label}</span>
              </label>
            ))}
          </div>
          <div className="space-y-1.5">
            <label htmlFor="extend-custom" className="block text-sm font-medium text-muted">
              Custom duration (minutes)
            </label>
            <Input
              id="extend-custom"
              type="text"
              inputMode="numeric"
              autoComplete="off"
              value={custom}
              disabled={choice !== "custom" || busy}
              aria-invalid={customInvalid ? true : undefined}
              aria-describedby={customInvalid ? "extend-custom-error" : "extend-custom-hint"}
              onChange={(e) => setCustom(e.target.value)}
            />
            {customInvalid ? (
              <p id="extend-custom-error" className="text-sm text-danger">
                Enter a whole number of minutes, 1 or more.
              </p>
            ) : (
              <p id="extend-custom-hint" className="text-xs text-faint">
                At least 1 minute. The instance sets the most one extension may add.
              </p>
            )}
          </div>
        </fieldset>
        {seconds !== null && (
          <p>
            The new limit is <span className="font-medium text-fg">{formatWall(current + seconds)}</span> per trial.
          </p>
        )}
      </>
    );
    footer = (
      <>
        <Button variant="ghost" size="sm" disabled={busy} onClick={close}>
          Close
        </Button>
        <Button size="sm" disabled={busy || seconds === null} onClick={() => seconds !== null && extend.start(seconds)}>
          {busy ? "Extending…" : "Extend time limit"}
        </Button>
      </>
    );
  }

  return (
    <Modal label="Extend the trial time limit" onClose={close} closeOnBackdrop={!busy}>
      <div className="my-8 w-full max-w-md overflow-hidden rounded-2xl border border-edge-strong bg-surface shadow-2xl">
        <div className="border-b border-edge px-5 py-4">
          <h2 className="text-base font-semibold">Extend the trial time limit</h2>
        </div>
        <div key={`body-${mode}`} className="space-y-4 px-5 py-5 text-sm text-muted">
          {body}
        </div>
        <div key={`footer-${mode}`} className="inset-panel flex items-center justify-end gap-2 border-t border-edge bg-ink/40 px-5 py-3.5">
          {footer}
        </div>
      </div>
    </Modal>
  );
}

// ── Notices ──────────────────────────────────────────────────────────────────

function joinLabels(labels: string[]): string {
  if (labels.length <= 2) return labels.join(" and ");
  return `${labels.slice(0, -1).join(", ")} and ${labels[labels.length - 1]}`;
}

/**
 * The warning that a running trial is close to its time limit, with the action that helps. Absent
 * unless the server flagged a running trial near_limit, and always absent while the threshold is
 * 0 (the server sets no flag then; the check here keeps a stale view from showing one).
 */
export function NearLimitNotice({ view, onExtend }: { view: EvalView; onExtend: () => void }) {
  if (view.status !== "running" || !(view.near_limit_percent > 0)) return null;
  const near = (view.trials ?? []).filter((t) => t.status === "running" && t.time_limit?.near_limit);
  if (near.length === 0) return null;
  const highest = Math.max(...near.map((t) => t.time_limit?.used_percent ?? 0));
  const lead =
    near.length === 1
      ? `Trial ${trialLabel(near[0])} has used ${highest}% of its time limit.`
      : `Trials ${joinLabels(near.map(trialLabel))} are near their time limit; the highest has used ${highest}%.`;
  return (
    <div
      data-testid="near-limit-notice"
      className="flex flex-wrap items-center gap-3 rounded-xl border border-warn/40 bg-warn/10 px-4 py-3"
    >
      <p role="status" aria-live="polite" className="min-w-0 flex-1 text-sm text-warn">
        {lead} A trial that reaches its limit stops and fails.
      </p>
      <Button variant="secondary" size="sm" onClick={onExtend}>
        Extend time limit…
      </Button>
    </div>
  );
}

/** Shown after a request that got no clear answer, once the dialog is closed or the page was reloaded. */
export function PendingExtendNotice({ intent, onReview }: { intent: ExtendIntent; onReview: () => void }) {
  return (
    <div
      data-testid="pending-extend-notice"
      className="flex flex-wrap items-center gap-3 rounded-xl border border-warn/40 bg-warn/10 px-4 py-3"
    >
      <p role="status" aria-live="polite" className="min-w-0 flex-1 text-sm text-warn">
        A request to extend the time limit by {formatDuration(intent.seconds)} did not get a clear answer. It may have been
        recorded.
      </p>
      <Button variant="secondary" size="sm" onClick={onReview}>
        Review the request
      </Button>
    </div>
  );
}

// ── Per-trial and per-extension text ─────────────────────────────────────────

const TRIAL_DELIVERY: Record<EvalExtensionDelivery, { text: string; warn?: boolean }> = {
  pending: { text: "Extension sent. Waiting for the worker to confirm it." },
  applied: { text: "Extension applied by the worker." },
  failed: { text: "The worker did not apply the extension. This trial may stop at its earlier limit.", warn: true },
};

/** A running trial's share of its time limit, and what became of the newest extension at its current claim. */
export function TrialTimeLimitInfo({ limit }: { limit: EvalTrialTimeLimit }) {
  const delivery = limit.extension_delivery ? TRIAL_DELIVERY[limit.extension_delivery] : undefined;
  return (
    <div className="mt-1.5 space-y-0.5 text-xs">
      <p className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <span className={limit.near_limit ? "font-medium text-warn" : "text-muted"}>
          {limit.used_percent}% of its time limit used
        </span>
        {limit.near_limit && <Badge tone="warning">Near limit</Badge>}
      </p>
      <p className="text-muted">Limit {formatWall(limit.wall_seconds)}</p>
      {limit.extension_delivery && (
        // A value this page does not know (a newer server) shows as itself, never as nothing.
        <p className={delivery?.warn ? "text-warn" : "text-muted"}>{delivery?.text ?? `Extension ${limit.extension_delivery}.`}</p>
      )}
    </div>
  );
}

const EXTENSION_DELIVERY: Record<EvalExtensionDelivery, string> = {
  pending: "Waiting for the workers to confirm it.",
  applied: "Applied.",
  // The server marks an extension failed when a worker refused it and also when a delivery can no
  // longer be acknowledged (the trial ended first), so all it knows is that it was not confirmed.
  failed: "Not confirmed by every worker.",
};

/** The owner's extensions, oldest first, for the Limits and spend card. */
export function ExtensionList({ extensions }: { extensions: EvalWallExtension[] }) {
  return (
    <ul className="space-y-2">
      {extensions.map((x) => (
        <li key={x.id}>
          <span className="block">
            Added {formatDuration(x.seconds)}, limit then {formatWall(x.wall_seconds_after)}
          </span>
          <span className={cx("block text-xs", x.delivery === "failed" ? "text-warn" : "text-muted")}>
            Requested <LocalTime iso={x.created_at} />. {EXTENSION_DELIVERY[x.delivery] ?? `Delivery ${x.delivery}.`}
          </span>
        </li>
      ))}
    </ul>
  );
}
