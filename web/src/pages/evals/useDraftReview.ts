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
//  - the EXACT verification attempt the panel displays (GET …/holdout?attempt=<id>), every few
//    seconds while it is pending or active. Never a different attempt, never the latest one. The
//    page follows the attempt the panel displays: the one its own verify returned, or a pending one
//    a plain read names, including one another client started. followTarget derives which one, on
//    every render, from the stored attempt and the newest plain read; its answer is the receipt
//    shown until a plain read names a newer attempt on the same version, from then on that is.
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
  /** Verify must wait: an attempt is open, or a plain read still names one a 404 just dropped. */
  verifyWait: boolean;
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

// Which attempt the page follows, derived from the stored one and the newest plain read.
//
// Invariant: `evidence` starts a plain read whenever a newer revision is first seen, so a read that
// names a lower holdout version than the target is older than it and is discarded (rule b).
//
// The rules, for an attached read `m` (plain read number `s`) against the stored target:
//  (a) a higher version takes over: adopt its pending attempt, else follow nothing;
//  (b) a lower version never displaces the target;
//  (c) the same version with another attempt takes over only when the read started after the
//      target was installed (s > since): adopt it when pending, else follow nothing;
//  (c') the same attempt, finished, settles a pending target (terminal is final, so no seq bound);
//  (d) with nothing followed, a pending plain attempt is adopted unless it is the one a 404 just
//      dropped (s <= droppedAtPlainSeq).
// When no rule fires the stored object is returned unchanged.
function followTarget(
  stored: FollowedAttempt | null,
  h: HoldoutState,
  droppedAtPlainSeq: number,
): FollowedAttempt | null {
  if (h.kind !== "attached") return stored;
  const m = h.meta;
  const s = h.seq;
  const adopt = (): FollowedAttempt | null =>
    pending(m) && m.attempt_id ? { id: m.attempt_id, meta: m, since: s } : null;
  if (!stored) return pending(m) && m.attempt_id && s > droppedAtPlainSeq ? adopt() : null;
  if (m.version > stored.meta.version) return adopt();
  if (m.version < stored.meta.version) return stored;
  if (m.attempt_id !== stored.id) return s > stored.since ? adopt() : stored;
  if (pending(stored.meta) && !pending(m)) return { id: stored.id, meta: m, since: Math.max(stored.since, s) };
  return stored;
}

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
  const [storedAttempt, setAttempt] = useState<FollowedAttempt | null>(null);
  // The plain read number current when a 404 dropped the followed attempt: that read (and any
  // older one) may still name the dropped attempt as pending, so it is not adopted again.
  const droppedAtPlainSeqRef = useRef(0);
  const attempt = followTarget(storedAttempt, holdout, droppedAtPlainSeqRef.current);
  const attemptRef = useRef<FollowedAttempt | null>(null);
  attemptRef.current = attempt;
  // Bumped by every run of the poll effect, so an answer to an earlier run's request is discarded.
  const pollGenRef = useRef(0);
  const [holdoutBusy, setHoldoutBusy] = useState<"upload" | "verify" | null>(null);
  const [holdoutNotice, setHoldoutNotice] = useState<ReviewNotice | null>(null);
  // The attempt whose red receipt the server no longer accepts. Keyed by attempt, so a later
  // attempt's red is never mistaken for it.
  const [staleAttempt, setStaleAttempt] = useState<string | null>(null);
  // The holdout version the server said must be uploaded again. Keyed by version, like the stale
  // receipt by attempt: a newer version (uploaded here or by another client) is not covered by it.
  const [reuploadVersion, setReuploadVersion] = useState<number | null>(null);
  // A server refusal names no version or attempt, so what it judged is inferred by bracketing: the
  // server only creates newer versions, and a plain read names the latest attempt of the latest
  // version. The coordinate attached when the request was SENT is therefore what the server judged
  // exactly when the first plain read started after the refusal still shows it. Each candidate
  // waits for that read (seq >= afterSeq) and is acted on or dropped by it; see settleCandidates.
  const reuploadCandidateRef = useRef<{ version: number; afterSeq: number } | null>(null);
  const staleCandidateRef = useRef<{ attemptId: string; version: number; afterSeq: number } | null>(null);
  const attachedVersion = useCallback(() => {
    const h = holdoutRef.current;
    return h.kind === "attached" ? h.meta.version : null;
  }, []);
  const raiseReupload = useCallback((startVersion: number | null, afterSeq: number) => {
    // A refusal sent without a visible version cannot replace an identified candidate.
    if (startVersion === null) return;
    reuploadCandidateRef.current = { version: startVersion, afterSeq };
  }, []);
  // Bumped by every outcome that proves the instance allows holdouts (nextPolicyBlock's clearing
  // evidence). A confirm sent before one of them cannot speak for the policy after it.
  const holdoutOkSeqRef = useRef(0);
  // An upload refused holdouts_disabled while the plain read was loading (first load or after an
  // upload): nextPolicyBlock cannot tell whether a holdout is attached yet, so the first settled
  // read decides (the effect on holdout).
  const pendingDisabledRef = useRef(false);
  // The notice that refusal set, so the unattached warning replaces only that one.
  const pendingNoticeRef = useRef<ReviewNotice | null>(null);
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

  // The first plain read that started after a refusal (seq >= afterSeq) settles the candidates it
  // raised, even when a newer read has since started: any such read is at least as late as the
  // judgment. `meta` is null for a 404 or an error, which names nothing, so the candidate is dropped.
  const settleCandidates = useCallback((seq: number, meta: EvalHoldoutMetadata | null) => {
    const re = reuploadCandidateRef.current;
    if (re && seq >= re.afterSeq) {
      reuploadCandidateRef.current = null;
      if (meta && meta.version === re.version) setReuploadVersion(re.version);
    }
    // The read-gated check below is defence in depth: needsReupload and receiptStale are already
    // keyed by version and attempt, so no rendered state distinguishes it. It keeps the hook's
    // internal state truthful (a candidate never outlives the read that could judge it).
    const stale = staleCandidateRef.current;
    if (stale && seq >= stale.afterSeq) {
      staleCandidateRef.current = null;
      if (meta && meta.version === stale.version && meta.attempt_id === stale.attemptId) setStaleAttempt(stale.attemptId);
    }
  }, []);

  const refetchPlain = useCallback(() => {
    const seq = ++plainSeqRef.current;
    api.getEvalHoldout(evalId, undefined, ctrlRef.current.signal).then(
      (meta) => {
        if (!liveRef.current) return;
        evidenceRef.current(meta.revision, false);
        settleCandidates(seq, meta);
        if (seq !== plainSeqRef.current) return;
        setHoldout({ kind: "attached", meta, seq });
      },
      (err: unknown) => {
        if (!liveRef.current || isAbort(err)) return;
        settleCandidates(seq, null);
        if (seq !== plainSeqRef.current) return;
        setHoldout(err instanceof ApiError && err.status === 404 ? { kind: "none" } : { kind: "error" });
      },
    );
  }, [evalId, settleCandidates]);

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
  // plain read's latest attempt. followTarget has already moved the followed attempt to any newer
  // attempt that a later plain read names, so no supersession check is needed here.
  const shownReceipt = (): EvalHoldoutMetadata | undefined => {
    const h = holdoutRef.current;
    if (h.kind !== "attached") return undefined;
    const a = attemptRef.current;
    return !a || a.meta.version !== h.meta.version ? h.meta : a.meta;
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
    (
      op: HoldoutOperation,
      outcome: { ok: true } | { ok: false; reason?: string },
      // What to do with the red receipt when this answer newly blocks. Upload and verify judge the
      // receipt on screen; a confirm routes through a candidate (it judged the receipt it SENT).
      onNewBlock: () => void = markReceiptStale,
    ) => {
      const attached = holdoutRef.current.kind === "attached";
      const before = gatesRef.current.policyBlocked;
      const blocked = nextPolicyBlock(before, op, outcome, attached);
      dispatch({ type: "policy", blocked });
      // The same outcomes nextPolicyBlock treats as evidence settle a refusal still waiting on the read.
      if (
        outcome.ok ||
        outcome.reason === "holdouts_disabled" ||
        (op === "verify" && outcome.reason === "holdout_image_not_allowed")
      ) {
        pendingDisabledRef.current = false;
        pendingNoticeRef.current = null;
      }
      // A receipt from before the switch was turned off does not count after it is turned back on.
      if (blocked && !before) onNewBlock();
    },
    [dispatch, markReceiptStale],
  );

  // An upload refused holdouts_disabled while the plain read was loading (first load or after an
  // upload): apply it to what the read shows once it settles.
  useEffect(() => {
    if (!pendingDisabledRef.current || holdout.kind === "loading") return;
    pendingDisabledRef.current = false;
    if (holdout.kind === "attached") {
      // No markReceiptStale: the refusal judged an upload, not the receipt.
      dispatch({ type: "policy", blocked: true });
    } else if (holdout.kind === "none") {
      const refusal = pendingNoticeRef.current;
      setHoldoutNotice((shown) => (shown === refusal ? { tone: "warning", text: HOLDOUTS_OFF_UNATTACHED } : shown));
    }
    pendingNoticeRef.current = null;
  }, [holdout, dispatch]);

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
  // Writes the derived target into the stored attempt so the poll effect follows it. Each derived
  // target is a fixed point on the next render (followTarget applied to it and the same read returns
  // it unchanged), so a write cannot start a loop. The id/since/terminal-ness check is defensive and
  // only avoids redundant writes.
  useEffect(() => {
    if (attempt === storedAttempt) return;
    const same =
      attempt !== null &&
      storedAttempt !== null &&
      attempt.id === storedAttempt.id &&
      attempt.since === storedAttempt.since &&
      pending(attempt.meta) === pending(storedAttempt.meta);
    if (!same) setAttempt(attempt);
  }, [attempt, storedAttempt]);

  useEffect(() => {
    const gen = ++pollGenRef.current;
    if (!storedAttempt || !pending(storedAttempt.meta)) return;
    const followed = storedAttempt.id;
    const current = () => liveRef.current && gen === pollGenRef.current && attemptRef.current?.id === followed;
    const timer = setTimeout(() => {
      api.getEvalHoldout(evalId, followed, ctrlRef.current.signal).then(
        (meta) => {
          if (!current()) return;
          // Terminal is final: a pending answer never reopens an attempt already shown finished.
          if (pending(meta) && attemptRef.current && !pending(attemptRef.current.meta)) return;
          evidenceRef.current(meta.revision, false);
          setAttempt((a) => (a && a.id === followed ? { ...a, meta } : a));
          if (!pending(meta)) refetchPlain();
        },
        (err: unknown) => {
          if (isAbort(err) || !current()) return;
          if (err instanceof ApiError && err.status === 404) {
            // The attempt is gone (a newer bundle superseded it): what the page shows may be stale.
            droppedAtPlainSeqRef.current = plainSeqRef.current;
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
  }, [storedAttempt, evalId, refetchPlain]);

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
          holdoutOkSeqRef.current += 1;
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
          const kind = holdoutRef.current.kind;
          const notice: ReviewNotice =
            reason === "holdouts_disabled" && kind === "none"
              ? { tone: "warning", text: HOLDOUTS_OFF_UNATTACHED }
              : { tone: "danger", text: line(err) };
          if (reason === "holdouts_disabled" && kind === "loading") {
            pendingDisabledRef.current = true;
            pendingNoticeRef.current = notice;
          }
          setHoldoutNotice(notice);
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
    const startVersion = attachedVersion();
    const sendSeq = plainSeqRef.current;
    const plainAtSend = holdoutRef.current;
    const plainAttemptAtSend = plainAtSend.kind === "attached" ? plainAtSend.meta.attempt_id : undefined;
    const followedAttemptAtSend = attemptRef.current?.id;
    api.verifyEvalHoldout(evalId).then(
      (meta) => {
        if (!liveRef.current) return;
        holdoutOkSeqRef.current += 1;
        setPolicy("verify", { ok: true });
        const named = meta.attempt_id;
        const t = attemptRef.current;
        const h = holdoutRef.current;
        // (iii) The named attempt already finished as far as the page knows: terminal is final.
        const finished =
          named !== undefined &&
          ((h.kind === "attached" && h.meta.attempt_id === named && !pending(h.meta)) ||
            (t?.id === named && !pending(t.meta)));
        // A read started before the send can first reveal another attempt while the POST is held.
        // Keep that receipt until a fresh read reconciles it with the reply, even if it is terminal.
        const newlyVisible = (id: string | undefined) =>
          id !== undefined && id !== named && id !== plainAttemptAtSend && id !== followedAttemptAtSend;
        const changedAttempt =
          (h.kind === "attached" && h.meta.version === meta.version && newlyVisible(h.meta.attempt_id)) ||
          (t !== null && t.meta.version === meta.version && newlyVisible(t.id));
        // (i)/(ii) Another attempt on this version was followed or read after the send. A read
        // of the same plain receipt seen at send may have reached the server before Verify did.
        // (iv) A different attempt on this same version is open in the target, at any seq: a version
        // cannot have two open attempts, so the target is newer than this reply (keep it), or older and
        // finished, in which case the refetch names this attempt and the plain read adopts it.
        const superseded =
          named !== undefined &&
          !finished &&
          ((t !== null && t.id !== named && t.meta.version === meta.version && t.since > sendSeq) ||
            (h.kind === "attached" &&
              h.seq > sendSeq &&
              h.meta.version === meta.version &&
              h.meta.attempt_id !== plainAttemptAtSend &&
              h.meta.attempt_id !== named) ||
            (t !== null && pending(t.meta) && t.id !== named && t.meta.version === meta.version) ||
            changedAttempt);
        // A reply for an older holdout version than the one shown: its attempt is not installed.
        const olderVersion =
          !finished &&
          !superseded &&
          ((h.kind === "attached" && h.meta.version > meta.version) || (t !== null && t.meta.version > meta.version));
        if (finished) {
          setHoldoutNotice({
            tone: "info",
            text: "That verification attempt has already finished; its result is shown below.",
          });
        } else if (olderVersion) {
          setHoldoutNotice({
            tone: "info",
            text: "That verification was for an older holdout version; the latest version is shown below.",
          });
        } else if (superseded) {
          refetchPlain();
          setHoldoutNotice({
            tone: "info",
            text: pending(shownReceiptRef.current())
              ? "Verification started; this page follows the attempt now in progress."
              : "That reply was for a different verification attempt. Refreshing the holdout status.",
          });
        } else {
          if (named) setAttempt({ id: named, meta, since: plainSeqRef.current });
          setHoldoutNotice({ tone: "info", text: "Verification started. This page follows that attempt until it finishes." });
        }
        evidenceRef.current(meta.revision, false);
      },
      (err: unknown) => {
        if (!liveRef.current) return;
        const reason = reasonOf(err);
        if (reason === "holdout_image_not_allowed") holdoutOkSeqRef.current += 1;
        setPolicy("verify", { ok: false, reason });
        if (reason === "holdout_reupload_required") {
          // The refusal judged the version this verify was sent for; a read started now says whether
          // that is still the one shown.
          refetchPlain();
          raiseReupload(startVersion, plainSeqRef.current);
        }
        setHoldoutNotice({ tone: "danger", text: line(err) });
      },
    ).finally(() => {
      busyRef.current = false;
      if (liveRef.current) setHoldoutBusy(null);
    });
  }, [evalId, attachedVersion, raiseReupload, refetchPlain, setPolicy]);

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
    // What the server will judge is what was on screen at this moment, whatever shows when it answers.
    const startVersion = attachedVersion();
    const okSeqAtSend = holdoutOkSeqRef.current;
    const sent = shownReceipt();
    const sentRed =
      sent?.verification === "red" && sent.attempt_id ? { attemptId: sent.attempt_id, version: sent.version } : null;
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
            setConfirmNotice({ tone: "danger", text: line(err) });
            // Starts the plain read the candidates below wait for.
            evidenceRef.current(undefined, true);
            const afterSeq = plainSeqRef.current;
            const markSentStale = () => {
              if (sentRed) staleCandidateRef.current = { ...sentRed, afterSeq };
            };
            // An operation answered after this confirm was sent is treated as newer evidence about
            // the policy than the confirm's own judgment, so the confirm's refusal does not block.
            // This is the accepted fail-open: the policy could in principle have been turned off
            // again between that operation and the confirm's judgment.
            if (okSeqAtSend === holdoutOkSeqRef.current) setPolicy("confirm", { ok: false, reason }, markSentStale);
            if (reason === "holdout_verification_required") markSentStale();
            if (reason === "holdout_reupload_required") raiseReupload(startVersion, afterSeq);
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
  // Verify waits while the followed attempt is open, or while a pending plain attempt is the one a
  // 404 just dropped (rule (d) refused it, and a read started after the drop settles it).
  const verifyWait =
    (attempt !== null && pending(attempt.meta)) ||
    (attempt === null &&
      holdout.kind === "attached" &&
      pending(holdout.meta) &&
      Boolean(holdout.meta.attempt_id) &&
      holdout.seq <= droppedAtPlainSeqRef.current);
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
    verifyWait,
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
