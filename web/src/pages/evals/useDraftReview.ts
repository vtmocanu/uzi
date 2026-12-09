// useDraftReview: the I/O half of a draft's review and confirmation (PRD #4814 M2). The decisions
// live in confirmGates.ts; this hook feeds it every revision a response reports, turns its
// invalidations into reads, owns the holdout attach/verify lifecycle and sends the confirm.
//
// Reads it starts:
//  - the draft itself, through the page snapshot's refresh() (one readSeq space for every read);
//  - the PLAIN holdout metadata (GET …/holdout), the only read that says whether a holdout is
//    attached (404 = none) and which version it is: an upload's own answer only reports the
//    revision it moved to. It is refetched on every invalidation and every floor raise, and only
//    the newest plain read is shown;
//  - the EXACT verification attempt a verify request returned (GET …/holdout?attempt=<id>), every
//    few seconds while it is pending or active. Never a different attempt, never the latest one.
//    Its answer is the receipt shown until a plain read started after the verify names a newer
//    attempt on the same version (another client verified again); from then on the plain read is.
//
// Bundle bytes travel only in the upload request: the File is handed straight to the API and the
// input that held it is remounted empty afterwards. Nothing here touches browser storage.
//
// Accepted limitation: owners cannot read the instance's holdout policy flag, so an attached draft
// shows as blocked only after an owner operation (upload, verify or confirm) answers
// holdouts_disabled. A verify is never sent just to find out.

import { useCallback, useEffect, useReducer, useRef, useState } from "react";
import { api } from "../../lib/api";
import { ApiError } from "../../lib/apiError";
import type { EvalHoldoutMetadata, EvalView } from "../../lib/apiTypes";
import { evalReasonText } from "../../lib/evalReasons";
import {
  gateReducer,
  gateStatus,
  initialGates,
  nextPolicyBlock,
  requiredConsents,
  type ConsentFlag,
  type ConsentFlags,
  type GateAction,
  type GateState,
  type GateStatus,
  type HoldoutOperation,
} from "./confirmGates";

/** How often a pending verification attempt is re-read. */
const ATTEMPT_POLL_MS = 3000;

export type HoldoutState =
  | { kind: "loading" }
  | { kind: "none" }
  /** seq: the plain read that reported it, to order it against the followed attempt. */
  | { kind: "attached"; meta: EvalHoldoutMetadata; seq: number }
  | { kind: "error" };

export interface FollowedAttempt {
  id: string;
  meta: EvalHoldoutMetadata;
  /** The last plain read started before the verify answered; only a later one can name a newer attempt. */
  since: number;
}

export type ReviewNotice = { tone: "success" | "info" | "warning" | "danger"; text: string };

interface Options {
  evalId: string;
  /** The rendered draft (the snapshot's view). */
  view: EvalView;
  renderedSeq: number;
  refresh: () => number;
  applyView: (view: EvalView) => number;
  /** A confirm succeeded; the page renders the returned (running) eval. */
  onConfirmed: (view: EvalView, revision: number) => void;
}

export interface DraftReview {
  status: GateStatus;
  required: ConsentFlags;
  floor: number;
  policyBlocked: boolean;
  setConsent: (flag: ConsentFlag, checked: boolean, revision: number) => void;
  confirm: () => void;
  confirming: boolean;
  confirmNotice: ReviewNotice | null;
  holdout: HoldoutState;
  attempt: FollowedAttempt | null;
  /** The verification receipt the panel shows for the attached version, if one is attached. */
  receipt: EvalHoldoutMetadata | undefined;
  holdoutBusy: "upload" | "verify" | null;
  holdoutNotice: ReviewNotice | null;
  /** The red receipt shown no longer counts (a confirm refused it, or the holdout policy changed since). */
  receiptStale: boolean;
  /**
   * Why the bundle must be uploaded again, or null: the draft's base moved away from the bundle's
   * pinned base, or the server answered holdout_reupload_required for the version shown (a moved
   * base or an expired stored bundle, which the page cannot tell apart).
   */
  needsReupload: "base_moved" | "required" | null;
  /** Remount key for the file input, so it is empty after every upload. */
  fileInputKey: number;
  upload: (file: File) => void;
  verify: () => void;
  /** Called by the snapshot's fetcher for every draft read that lands, rendered or not. */
  observeView: (view: EvalView) => void;
}

const isAbort = (err: unknown) =>
  typeof err === "object" && err !== null && (err as { name?: unknown }).name === "AbortError";

const reasonOf = (err: unknown) => evalReasonText(err).reason;

function line(err: unknown): string {
  const text = evalReasonText(err);
  return text.nextStep ? `${text.message} ${text.nextStep}` : text.message;
}

/** The refreshed draft a confirm 409 carries when the publication admission changed under it. */
function refreshedDraftOf(err: unknown, evalId: string, submitted: number): EvalView | null {
  if (!(err instanceof ApiError) || err.status !== 409 || typeof err.body !== "object" || err.body === null) return null;
  const body = err.body as Partial<EvalView> & { error?: unknown };
  if (body.status !== "draft" || body.id !== evalId || typeof body.revision !== "number" || !body.admission_summary) {
    return null;
  }
  if (body.revision <= submitted) return null;
  const view = { ...body } as EvalView & { error?: unknown };
  delete view.error;
  return view;
}

const pending = (meta: EvalHoldoutMetadata | undefined) =>
  meta?.verification === "pending" || meta?.verification === "active";

// A confirm 404 is not "this eval is gone": the eval read still answers. It means the repository,
// the issue or a provider the draft needs is no longer the owner's.
const CONFIRM_NOT_FOUND =
  "The repository, issue or provider this draft needs is no longer available to you. Create a new draft once it is.";

// holdouts_disabled on a draft with nothing attached blocks nothing: the draft confirms without one.
const HOLDOUTS_OFF_UNATTACHED =
  "Holdouts are turned off on this instance. You can confirm this draft without one, or ask an administrator to turn them on.";

export function useDraftReview({ evalId, view, renderedSeq, refresh, applyView, onConfirmed }: Options): DraftReview {
  // The gate state is read synchronously by several async callbacks between renders, so it lives in
  // a ref and a counter re-renders after each change.
  const gatesRef = useRef<GateState>(initialGates(evalId));
  const [, rerender] = useReducer((n: number) => n + 1, 0);
  const dispatch = useCallback((action: GateAction) => {
    const next = gateReducer(gatesRef.current, action);
    if (next !== gatesRef.current) {
      gatesRef.current = next;
      rerender();
    }
  }, []);

  const renderedRef = useRef({ seq: renderedSeq, revision: view.revision });
  renderedRef.current = { seq: renderedSeq, revision: view.revision };
  const refreshRef = useRef(refresh);
  refreshRef.current = refresh;
  const applyRef = useRef(applyView);
  applyRef.current = applyView;
  const confirmedRef = useRef(onConfirmed);
  confirmedRef.current = onConfirmed;

  const [holdout, setHoldout] = useState<HoldoutState>({ kind: "loading" });
  const holdoutRef = useRef<HoldoutState>(holdout);
  holdoutRef.current = holdout;
  const [attempt, setAttempt] = useState<FollowedAttempt | null>(null);
  const attemptRef = useRef<FollowedAttempt | null>(null);
  attemptRef.current = attempt;
  const [holdoutBusy, setHoldoutBusy] = useState<"upload" | "verify" | null>(null);
  const [holdoutNotice, setHoldoutNotice] = useState<ReviewNotice | null>(null);
  // The attempt whose red receipt the server no longer accepts. Keyed by attempt, so a later
  // attempt's red is never mistaken for it.
  const [staleAttempt, setStaleAttempt] = useState<string | null>(null);
  // The holdout version the server said must be uploaded again. Keyed by version, like the stale
  // receipt by attempt: a newer version (uploaded here or by another client) is not covered by it.
  const [reuploadVersion, setReuploadVersion] = useState<number | null>(null);
  const flagReupload = useCallback(() => {
    const h = holdoutRef.current;
    setReuploadVersion(h.kind === "attached" ? h.meta.version : null);
  }, []);
  const [fileInputKey, setFileInputKey] = useState(0);
  const [confirming, setConfirming] = useState(false);
  const [confirmNotice, setConfirmNotice] = useState<ReviewNotice | null>(null);
  const confirmingRef = useRef(false);
  const busyRef = useRef(false);

  // One controller for every request this review starts; aborted when the page leaves the eval.
  const ctrlRef = useRef<AbortController>(new AbortController());
  const liveRef = useRef(true);
  useEffect(() => {
    liveRef.current = true;
    const ctrl = new AbortController();
    ctrlRef.current = ctrl;
    return () => {
      liveRef.current = false;
      ctrl.abort();
    };
  }, []);

  // ── Plain holdout metadata ────────────────────────────────────────────────
  const plainSeqRef = useRef(0);
  const evidenceRef = useRef<(revision: number | undefined, invalidate: boolean) => void>(() => {});

  const refetchPlain = useCallback(() => {
    const seq = ++plainSeqRef.current;
    api.getEvalHoldout(evalId, undefined, ctrlRef.current.signal).then(
      (meta) => {
        if (!liveRef.current) return;
        evidenceRef.current(meta.revision, false);
        if (seq !== plainSeqRef.current) return;
        setHoldout({ kind: "attached", meta, seq });
      },
      (err: unknown) => {
        if (!liveRef.current || isAbort(err) || seq !== plainSeqRef.current) return;
        setHoldout(err instanceof ApiError && err.status === 404 ? { kind: "none" } : { kind: "error" });
      },
    );
  }, [evalId]);

  // Every revision a response reports goes through here. `invalidate` marks the events that make the
  // rendered summary suspect even at the same revision (the refresh gate).
  const evidence = useCallback(
    (revision: number | undefined, invalidate: boolean) => {
      const before = gatesRef.current.floor;
      if (revision !== undefined) dispatch({ type: "observe", revision });
      const raised = revision !== undefined && revision > before && revision > renderedRef.current.revision;
      if (invalidate) {
        // refresh() starts the read now and returns its seq: every read started before this point
        // has a lower one and so can never clear the gate.
        const afterSeq = refreshRef.current();
        dispatch({ type: "invalidate", afterSeq });
        refetchPlain();
      } else if (raised) {
        dispatch({ type: "clearConsent" });
        refreshRef.current();
        refetchPlain();
      }
    },
    [dispatch, refetchPlain],
  );
  evidenceRef.current = evidence;

  const observeView = useCallback((v: EvalView) => {
    if (liveRef.current && v.id === evalId) evidenceRef.current(v.revision, false);
  }, [evalId]);

  // The receipt the panel shows: the followed attempt's answer for the current version, else the
  // plain read's latest attempt. A plain read started after the verify answered that names another
  // attempt on the same version means a newer attempt superseded the followed one (the server
  // reuses an open attempt, so that one was started after ours finished): the plain read decides.
  const shownReceipt = (): EvalHoldoutMetadata | undefined => {
    const h = holdoutRef.current;
    if (h.kind !== "attached") return undefined;
    const a = attemptRef.current;
    if (!a || a.meta.version !== h.meta.version) return h.meta;
    const superseded = h.seq > a.since && h.meta.attempt_id !== a.id;
    return superseded ? h.meta : a.meta;
  };
  const shownReceiptRef = useRef(shownReceipt);
  shownReceiptRef.current = shownReceipt;

  // Marks the red receipt on screen as one the server will not accept. A pending attempt is not a
  // receipt yet, so it is left alone: its own answer decides.
  const markReceiptStale = useCallback(() => {
    const shown = shownReceiptRef.current();
    if (shown?.verification === "red" && shown.attempt_id) setStaleAttempt(shown.attempt_id);
  }, []);

  const setPolicy = useCallback(
    (op: HoldoutOperation, outcome: { ok: true } | { ok: false; reason?: string }) => {
      const attached = holdoutRef.current.kind === "attached";
      const before = gatesRef.current.policyBlocked;
      const blocked = nextPolicyBlock(before, op, outcome, attached);
      dispatch({ type: "policy", blocked });
      // A receipt from before the switch was turned off does not count after it is turned back on.
      if (blocked && !before) markReceiptStale();
    },
    [dispatch, markReceiptStale],
  );

  // The first plain read, and a re-read of the draft and its holdout when the owner returns to the
  // tab (they may have changed the holdout from the CLI meanwhile). A draft is a settled view, so
  // the snapshot itself does not poll it.
  useEffect(() => {
    refetchPlain();
    const onVisible = () => {
      if (document.visibilityState === "hidden") return;
      refreshRef.current();
      refetchPlain();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, [refetchPlain]);

  // ── The exact verification attempt ────────────────────────────────────────
  useEffect(() => {
    if (!attempt || !pending(attempt.meta)) return;
    const followed = attempt.id;
    const timer = setTimeout(() => {
      api.getEvalHoldout(evalId, followed, ctrlRef.current.signal).then(
        (meta) => {
          if (!liveRef.current || attemptRef.current?.id !== followed) return;
          evidenceRef.current(meta.revision, false);
          setAttempt((a) => (a && a.id === followed ? { ...a, meta } : a));
          if (!pending(meta)) refetchPlain();
        },
        (err: unknown) => {
          if (!liveRef.current || isAbort(err) || attemptRef.current?.id !== followed) return;
          if (err instanceof ApiError && err.status === 404) {
            // The attempt is gone (a newer bundle superseded it): what the page shows may be stale.
            setAttempt(null);
            setHoldoutNotice({
              tone: "warning",
              text: "That verification attempt is no longer current. The holdout shown below is the latest one.",
            });
            evidenceRef.current(undefined, true);
            return;
          }
          // A transient failure: keep the last result and try again on the next tick.
          setAttempt((a) => (a && a.id === followed ? { ...a, meta: { ...a.meta } } : a));
        },
      );
    }, ATTEMPT_POLL_MS);
    return () => clearTimeout(timer);
  }, [attempt, evalId, refetchPlain]);

  // ── Owner operations ──────────────────────────────────────────────────────
  const upload = useCallback(
    (file: File) => {
      if (busyRef.current) return;
      busyRef.current = true;
      setHoldoutBusy("upload");
      setHoldoutNotice(null);
      api.putEvalHoldout(evalId, file).then(
        (meta) => {
          if (!liveRef.current) return;
          setPolicy("put", { ok: true });
          // The answer moves the revision and says what was uploaded; what is attached now comes from
          // the plain read this invalidation starts (another client may already have replaced it).
          setHoldout({ kind: "loading" });
          setAttempt(null);
          setReuploadVersion(null);
          setHoldoutNotice({
            tone: "success",
            text: `Uploaded holdout version ${meta.version}; refreshing. The draft is now revision ${meta.revision}; review it and consent again before confirming.`,
          });
          evidenceRef.current(meta.revision, true);
        },
        (err: unknown) => {
          if (!liveRef.current) return;
          const reason = reasonOf(err);
          setPolicy("put", { ok: false, reason });
          setHoldoutNotice(
            reason === "holdouts_disabled" && holdoutRef.current.kind === "none"
              ? { tone: "warning", text: HOLDOUTS_OFF_UNATTACHED }
              : { tone: "danger", text: line(err) },
          );
        },
      ).finally(() => {
        busyRef.current = false;
        if (!liveRef.current) return;
        setHoldoutBusy(null);
        setFileInputKey((k) => k + 1);
      });
    },
    [evalId, setPolicy],
  );

  const verify = useCallback(() => {
    if (busyRef.current) return;
    busyRef.current = true;
    setHoldoutBusy("verify");
    setHoldoutNotice(null);
    api.verifyEvalHoldout(evalId).then(
      (meta) => {
        if (!liveRef.current) return;
        setPolicy("verify", { ok: true });
        if (meta.attempt_id) setAttempt({ id: meta.attempt_id, meta, since: plainSeqRef.current });
        setHoldoutNotice({ tone: "info", text: "Verification started. This page follows that attempt until it finishes." });
        evidenceRef.current(meta.revision, false);
      },
      (err: unknown) => {
        if (!liveRef.current) return;
        const reason = reasonOf(err);
        setPolicy("verify", { ok: false, reason });
        if (reason === "holdout_reupload_required") flagReupload();
        setHoldoutNotice({ tone: "danger", text: line(err) });
      },
    ).finally(() => {
      busyRef.current = false;
      if (liveRef.current) setHoldoutBusy(null);
    });
  }, [evalId, flagReupload, setPolicy]);

  const required = requiredConsents(view.admission_summary.grading);
  const status = gateStatus(gatesRef.current, { evalId: view.id, seq: renderedSeq, revision: view.revision }, required);

  const setConsent = useCallback(
    (flag: ConsentFlag, checked: boolean, revision: number) => {
      dispatch({ type: "consent", revision, flag, checked });
    },
    [dispatch],
  );

  const confirm = () => {
    if (!status.canConfirm || confirmingRef.current || view.id !== evalId) return;
    confirmingRef.current = true;
    setConfirming(true);
    setConfirmNotice(null);
    const revision = view.revision;
    const flags = status.consent;
    api
      .confirmEval(evalId, {
        revision,
        confirm_grading: required.grading && flags.grading,
        confirm_cross_grading: required.cross && flags.cross,
        ...(required.pairwise ? { confirm_pairwise_grading: flags.pairwise } : {}),
      })
      .then(
        (next) => {
          // A late answer for an eval this page no longer shows changes nothing.
          if (!liveRef.current || next.id !== evalId) return;
          setPolicy("confirm", { ok: true });
          dispatch({ type: "clearConsent" });
          confirmedRef.current(next, revision);
        },
        (err: unknown) => {
          if (!liveRef.current) return;
          const refreshed = refreshedDraftOf(err, evalId, revision);
          if (refreshed) {
            applyRef.current(refreshed);
            setConfirmNotice({
              tone: "warning",
              text: `The draft was refreshed to revision ${refreshed.revision} because its publication admission changed. Review the refreshed summary and consent again.`,
            });
            evidenceRef.current(refreshed.revision, true);
            return;
          }
          const reason = reasonOf(err);
          if (err instanceof ApiError && err.status === 409) {
            setPolicy("confirm", { ok: false, reason });
            if (reason === "holdout_verification_required") markReceiptStale();
            if (reason === "holdout_reupload_required") flagReupload();
            setConfirmNotice({ tone: "danger", text: line(err) });
            evidenceRef.current(undefined, true);
            return;
          }
          if (err instanceof ApiError && err.status === 404) {
            setConfirmNotice({ tone: "danger", text: CONFIRM_NOT_FOUND });
            evidenceRef.current(undefined, true);
            return;
          }
          // A missing consent (400 invalid_eval_request) or a transient failure: nothing about the
          // draft changed, so the consent and the gates stay as they are.
          setConfirmNotice({ tone: "danger", text: line(err) });
        },
      )
      .finally(() => {
        confirmingRef.current = false;
        if (liveRef.current) setConfirming(false);
      });
  };

  const meta = holdout.kind === "attached" ? holdout.meta : undefined;
  const shown = shownReceipt();
  const receiptStale = staleAttempt !== null && shown?.attempt_id === staleAttempt;
  const needsReupload: DraftReview["needsReupload"] =
    meta === undefined
      ? null
      : Boolean(view.admission_summary.base_sha) && meta.base_sha !== view.admission_summary.base_sha
        ? "base_moved"
        : reuploadVersion === meta.version
          ? "required"
          : null;

  return {
    status,
    required,
    floor: gatesRef.current.floor,
    policyBlocked: gatesRef.current.policyBlocked,
    setConsent,
    confirm,
    confirming,
    confirmNotice,
    holdout,
    attempt,
    receipt: shown,
    holdoutBusy,
    holdoutNotice,
    receiptStale,
    needsReupload,
    fileInputKey,
    upload,
    verify,
    observeView,
  };
}
