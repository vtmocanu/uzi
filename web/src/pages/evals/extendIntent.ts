// The owner's pending extend of a running eval's trial time limit (issue #5142).
//
// An extend is safe to repeat: the server keys it by an idempotency key, so a request sent again
// with the same key and seconds answers 200 with the eval and extends nothing twice. That is what
// lets a lost answer be retried, and it is why the page must remember WHICH request it sent. This
// module holds that memory and decides when it may be dropped.
//
//  - Only a DEFINITE answer clears the request: a 200, or a 4xx whose reason the server emits at or
//    after its replay step or for the request body (the refusals below), or not found. Cancel's
//    failure handler closes its confirmation whatever went wrong; an extend that may have been
//    recorded must not, because forgetting it makes the next click a second, different request.
//  - Everything else is unclear and keeps {key, seconds}: a network error, a timeout, a 5xx,
//    eval_extend_contended (the one ambiguous 409), a 401, a CSRF or read-only 403, a 429, and any
//    other 4xx but a 404 whose reason this page does not know.
//  - The request is stored in sessionStorage under uzi.evalExtendPending.<userId>.<evalId>, so a
//    reload or a reopened dialog still offers the same retry. When storage rejects the write it is
//    held in memory instead (the ForgeTokenBanner pattern), which survives the page remounting but
//    not a reload.

import { ApiError } from "../../lib/apiError";
import { evalReasonText } from "../../lib/evalReasons";

export interface ExtendIntent {
  key: string;
  seconds: number;
}

/** The server accepts seconds from 60 to the largest int32. */
const MAX_EXTEND_SECONDS = 2_147_483_647;
const MAX_EXTEND_MINUTES = Math.floor(MAX_EXTEND_SECONDS / 60);

/**
 * Whole minutes of a valid custom duration, or null. The server's floor is 60 seconds, so one
 * minute is the smallest custom duration, and a decimal or a unit is not one.
 */
export function parseExtendMinutes(raw: string): number | null {
  const v = raw.trim();
  if (!/^\d{1,8}$/.test(v)) return null;
  const n = Number(v);
  return n >= 1 && n <= MAX_EXTEND_MINUTES ? n : null;
}

/** A fresh idempotency key. crypto.randomUUID needs a secure context; getRandomValues does not. */
export function newExtendKey(): string {
  if (typeof crypto.randomUUID === "function") return crypto.randomUUID();
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

// The reasons the server emits at or after its locked replay step, or for the body. A request that
// drew one of these was decided: nothing was recorded (or, for a replay of a recorded one, the
// answer was a 200 and never reaches here).
const DEFINITE_REASONS: ReadonlySet<string> = new Set([
  "eval_idempotency_conflict",
  "eval_extend_disabled",
  "eval_state_conflict",
  "eval_extend_wall_exceeded",
  "eval_extend_deadline_passed",
  "eval_extend_worker_unsupported",
  "eval_extend_cap_disabled",
  "eval_extend_over_cap",
  "eval_extend_over_ceiling",
  "eval_extend_over_timer_limit",
  "invalid_eval_request",
  "eval_resource_not_found",
]);

/** True when err settles the request: it was refused, or the eval is gone. False when it may still be recorded. */
export function isDefiniteExtendAnswer(err: unknown): boolean {
  if (!(err instanceof ApiError)) return false;
  if (err.status === 404) return true;
  if (err.status < 400 || err.status >= 500) return false;
  const { reason } = evalReasonText(err);
  return reason !== undefined && DEFINITE_REASONS.has(reason);
}

const STORAGE_PREFIX = "uzi.evalExtendPending.";
const storageKey = (userId: string, evalId: string) => `${STORAGE_PREFIX}${userId}.${evalId}`;

// Requests whose write sessionStorage rejected. Only a failed write lands here, so a read finds the
// stored copy first whenever storage works.
const held = new Map<string, ExtendIntent>();

function parseIntent(raw: string | null): ExtendIntent | null {
  if (raw === null) return null;
  try {
    const value: unknown = JSON.parse(raw);
    if (typeof value !== "object" || value === null) return null;
    const { key, seconds } = value as { key?: unknown; seconds?: unknown };
    if (typeof key !== "string" || key === "" || typeof seconds !== "number" || !Number.isSafeInteger(seconds)) return null;
    return { key, seconds };
  } catch {
    return null;
  }
}

export function readIntent(userId: string, evalId: string): ExtendIntent | null {
  const k = storageKey(userId, evalId);
  const inMemory = held.get(k);
  if (inMemory) return inMemory;
  try {
    return parseIntent(window.sessionStorage.getItem(k));
  } catch {
    return null;
  }
}

export function writeIntent(userId: string, evalId: string, intent: ExtendIntent): void {
  const k = storageKey(userId, evalId);
  try {
    window.sessionStorage.setItem(k, JSON.stringify(intent));
    held.delete(k);
  } catch {
    // Storage is unavailable or full: keep the request for this page session instead.
    held.set(k, intent);
  }
}

/**
 * Forgets the stored request. With `key`, only when it is still that request: an answer can arrive
 * after its page has gone and a newer request has been stored, and it settles only its own.
 */
export function clearIntent(userId: string, evalId: string, key?: string): void {
  if (key !== undefined && readIntent(userId, evalId)?.key !== key) return;
  const k = storageKey(userId, evalId);
  held.delete(k);
  try {
    window.sessionStorage.removeItem(k);
  } catch {
    // Nothing stored that could be read back either.
  }
}
