// The draft confirmation gates (PRD #4814 M2), as a pure state machine the draft review hook drives.
//
// Confirm is enabled only when all four hold for the RENDERED draft:
//
//  1. Revision floor. `floor` is the highest eval revision seen in ANY response for this eval (a
//     draft read, a plain or exact-attempt holdout read, a holdout upload, a verify request, a
//     confirm 409 carrying a refreshed draft). It never decreases. While the rendered revision is
//     below it, the page is showing a summary the server has already moved past.
//  2. Refresh gate. Some events say "what you are looking at may be stale" even at the same
//     revision: any confirm 409 without a draft body, a refreshed-draft 409, an exact-attempt 404 and
//     a successful holdout upload. Each sets `refreshAfterSeq` to the readSeq of a read started
//     after it; the gate clears only once a draft read with that seq or later, which also meets the
//     floor, is rendered. A read that started before the event (one still in flight included) never
//     clears it, because it cannot reflect what the event changed.
//  3. Holdout policy block. Set when an upload, a verify or a confirm on an ATTACHED draft answers
//     `holdouts_disabled`; cleared only by evidence that the policy allows holdouts again.
//  4. Consent. Each exposure the draft discloses needs its own tick, held as
//     {evalId, revision, flags} and valid only for the rendered revision of this eval.
//
// The reducer never calls the network; the hook turns its decisions into reads.

import type { EvalGradingConsent } from "../../lib/apiTypes";

export type ConsentFlag = "grading" | "cross" | "pairwise";
export type ConsentFlags = Record<ConsentFlag, boolean>;

const NO_CONSENT: ConsentFlags = { grading: false, cross: false, pairwise: false };

export interface Consent {
  evalId: string;
  revision: number;
  flags: ConsentFlags;
}

export interface GateState {
  evalId: string;
  /** The highest revision any response reported; 0 before the first. */
  floor: number;
  /** A rendered read must have at least this seq to clear the refresh gate; 0 = nothing pending. */
  refreshAfterSeq: number;
  consent: Consent | null;
  policyBlocked: boolean;
}

export type GateAction =
  | { type: "observe"; revision: number }
  | { type: "invalidate"; afterSeq: number }
  | { type: "consent"; revision: number; flag: ConsentFlag; checked: boolean }
  | { type: "clearConsent" }
  | { type: "policy"; blocked: boolean };

export function initialGates(evalId: string): GateState {
  return { evalId, floor: 0, refreshAfterSeq: 0, consent: null, policyBlocked: false };
}

export function gateReducer(state: GateState, action: GateAction): GateState {
  switch (action.type) {
    case "observe":
      return Number.isFinite(action.revision) && action.revision > state.floor ? { ...state, floor: action.revision } : state;
    case "invalidate":
      // A later event can only push the required read forward, never back to an older one.
      return { ...state, refreshAfterSeq: Math.max(state.refreshAfterSeq, action.afterSeq), consent: null };
    case "consent": {
      const held = state.consent;
      const base =
        held && held.evalId === state.evalId && held.revision === action.revision ? held.flags : NO_CONSENT;
      return {
        ...state,
        consent: { evalId: state.evalId, revision: action.revision, flags: { ...base, [action.flag]: action.checked } },
      };
    }
    case "clearConsent":
      return state.consent === null ? state : { ...state, consent: null };
    case "policy":
      return state.policyBlocked === action.blocked ? state : { ...state, policyBlocked: action.blocked };
  }
}

/** Which consents the draft's grading disclosure requires: cross exactly with a cross endpoint, pairwise exactly with pairwise runs. */
export function requiredConsents(grading: EvalGradingConsent | undefined): ConsentFlags {
  if (!grading) return NO_CONSENT;
  return {
    grading: true,
    cross: Boolean(grading.cross_endpoint),
    pairwise: (grading.max_pairwise_runs ?? 0) > 0,
  };
}

/** What the page has rendered: the eval it belongs to, the read that produced it and its revision. */
export interface Rendered {
  evalId: string;
  seq: number;
  revision: number;
}

export type ConfirmBlocker = "loading" | "policy" | "consent" | null;

export interface GateStatus {
  floorMet: boolean;
  refreshClear: boolean;
  /** The ticks that count for the rendered revision of this eval (none for any other). */
  consent: ConsentFlags;
  consentsComplete: boolean;
  canConfirm: boolean;
  /** The first unmet condition, in the order the page explains them. */
  blocker: ConfirmBlocker;
}

export function gateStatus(state: GateState, rendered: Rendered, required: ConsentFlags): GateStatus {
  const sameEval = rendered.evalId === state.evalId;
  const floorMet = sameEval && rendered.revision >= state.floor;
  const refreshClear = floorMet && rendered.seq >= state.refreshAfterSeq;
  const held = state.consent;
  const consent =
    sameEval && held && held.evalId === rendered.evalId && held.revision === rendered.revision ? held.flags : NO_CONSENT;
  const consentsComplete = (Object.keys(required) as ConsentFlag[]).every((flag) => !required[flag] || consent[flag]);
  const blocker: ConfirmBlocker = !refreshClear
    ? "loading"
    : state.policyBlocked
      ? "policy"
      : !consentsComplete
        ? "consent"
        : null;
  return { floorMet, refreshClear, consent, consentsComplete, canConfirm: blocker === null, blocker };
}

export type HoldoutOperation = "put" | "verify" | "confirm";

/**
 * The holdout policy block after an owner operation. `holdouts_disabled` (a 503 from upload and
 * verify, a 409 from confirm, keyed by reason) sets it, but only on a draft that has a holdout
 * attached (a confirm answering it proves one): an unattached draft confirms normally. Only evidence that holdouts are allowed again
 * clears it: a successful upload, an accepted verify, a verify refused for the IMAGE (the policy
 * check that comes after the instance switch), or a successful confirm. Every other refusal,
 * including a confirm refused at an earlier stage, keeps it as it was.
 */
export function nextPolicyBlock(
  blocked: boolean,
  op: HoldoutOperation,
  outcome: { ok: true } | { ok: false; reason?: string },
  attached: boolean,
): boolean {
  if (outcome.ok) return false;
  // Confirm checks the holdout policy only for a draft with a holdout attached, so its
  // holdouts_disabled proves an attachment even before the plain holdout read has loaded.
  if (outcome.reason === "holdouts_disabled") return attached || op === "confirm" ? true : blocked;
  if (op === "verify" && outcome.reason === "holdout_image_not_allowed") return false;
  return blocked;
}
