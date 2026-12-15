// What a refused eval request says and what to do next (PRD #4814). The eval API answers a
// refusal as { error, reason } and the reason code is the contract: this module keys on
// `payload.reason` only, never on the HTTP status (a disabled holdout is a 503 on upload and a
// 409 on confirm, and both carry `holdouts_disabled`). The next steps follow the "Confirmation
// reason" table in docs/evals.md.

import { ApiError } from "./apiError";
import { formatDuration } from "./evalDuration";

export interface EvalReasonText {
  /** What happened, in a sentence a person can read without the reason code. */
  message: string;
  /** What to do about it, when there is something to do. */
  nextStep?: string;
  /** The server's reason code, kept for a details line or a test id. */
  reason?: string;
}

type Entry = { message: string; nextStep?: string };

const TWO_ACTIVE_NEXT_STEP = "Cancel or delete a stale draft, then retry.";

const BY_REASON: Record<string, Entry> = {
  eval_resource_not_found: {
    message: "This eval is not available.",
    nextStep: "Check the link, or go back to the eval list.",
  },
  issue_not_open: {
    message: "The issue is no longer open.",
    nextStep: "Choose an open issue, then create a new draft.",
  },
  issue_too_large: {
    message: "The issue is too large to freeze for an eval.",
    nextStep: "Shorten the issue description, then create the draft again.",
  },
  eval_base_lookup_unavailable: {
    message: "The base commit could not be verified.",
    nextStep: "Try again in a moment. If it keeps failing, check the repository connection.",
  },
  eval_idempotency_conflict: {
    message: "That submission was already used for a different request.",
    nextStep: "Submit the form again, or open the draft that was already created.",
  },
  eval_revision_conflict: {
    message: "The draft changed since you loaded it.",
    nextStep: "Fetch the current draft and review its revision before confirming again.",
  },
  eval_admission_changed: {
    message: "The draft's admission changed.",
    nextStep: "Reload the draft and review the refreshed summary before confirming.",
  },
  eval_state_conflict: {
    message: "The eval's state changed before this action applied.",
    nextStep: "Check its current status before trying again.",
  },
  no_credential_for_harness: {
    message: "No usable credential for the selected harness.",
    nextStep: "Connect a credential for that harness, or choose another harness.",
  },
  eval_credential_binding_unavailable: {
    message: "The credential for a candidate could not be bound.",
    nextStep: "Check the credential or provider selection, then create the draft again.",
  },
  eval_publication_policy_conflict: {
    message: "The repository's publication policy changed since you loaded it.",
    nextStep: "Reload the policy and apply your change again.",
  },
  holdouts_disabled: {
    message: "Holdouts are turned off on this instance.",
    nextStep: "A draft with a holdout attached cannot be confirmed until an administrator turns them on.",
  },
  holdout_image_not_allowed: {
    message: "The holdout image is not approved.",
    nextStep: "Choose an approved image, then upload and verify the replacement bundle.",
  },
  holdout_verifier_unavailable: {
    message: "Holdout verification is unavailable.",
    nextStep: "Hosted workers are off for this instance. Ask an administrator to enable them, then verify again.",
  },
  holdout_verification_required: {
    message: "The holdout has not been verified red against the pinned base.",
    nextStep:
      "Verify red for the current bundle and pinned base under the current policy. A green, pending, ungradable or stale receipt cannot authorize a start.",
  },
  holdout_teardown_pending: {
    message: "Holdout cleanup is still pending.",
    nextStep:
      "Wait for the controller to confirm cleanup, then retry. A draft being deleted refuses upload, confirmation and verification.",
  },
  holdout_reupload_required: {
    message: "The holdout bundle must be uploaded again.",
    nextStep: "Upload the manifest again and verify the new revision.",
  },
  holdout_verification_attempts_exhausted: {
    message: "This bundle has used all of its verification attempts.",
    nextStep: "Upload a revised bundle to start a new set of attempts.",
  },
  holdout_placement_busy: {
    message: "Holdout placement is busy.",
    nextStep: "Try again in a moment.",
  },
  paired_admission_disabled: {
    message: "Paired admission is not enabled on this instance.",
    nextStep: "Clear \"Run A and B together\" to admit trials one at a time, or ask an administrator to enable paired admission.",
  },
  instance_intake_paused: {
    message: "This instance is not accepting new work right now.",
    nextStep: "Try again after an administrator resumes intake.",
  },
  holdout_too_large: {
    message: "The holdout manifest is too large.",
    nextStep: "Keep the manifest under 2 MiB, then upload it again.",
  },
  invalid_digest: {
    message: "That image digest is not valid.",
    nextStep: "Use the form sha256: followed by 64 lowercase hexadecimal characters.",
  },
};

// The manifest parser's closed set of refusals (evalholdout.Failure). One message; the reason code names the defect.
const MANIFEST_INVALID: Entry = {
  message: "The holdout manifest is not valid.",
  nextStep: "Fix the manifest, then upload it again.",
};
for (const reason of [
  "holdout_read_failed",
  "holdout_invalid_json",
  "holdout_unsupported_version",
  "holdout_invalid_image_digest",
  "holdout_invalid_assertion",
  "holdout_invalid_argv",
  "holdout_invalid_files",
  "holdout_invalid_path",
  "holdout_overlapping_paths",
  "holdout_configuration_path",
]) {
  BY_REASON[reason] = MANIFEST_INVALID;
}

// The refusals of POST /api/evals/{id}/extend (issue #5142). A refusal that names a limit also carries
// limit_seconds and room_seconds (never below 0), which these sentences use when the server sent them.
interface Limits {
  limit?: number;
  room?: number;
}

const roomLine = (room: number | undefined, none: string): string =>
  room === undefined ? "" : room > 0 ? `At most ${formatDuration(room)} more fits.` : none;

const EXTEND_BY_REASON: Record<string, (limits: Limits) => Entry> = {
  eval_extend_disabled: () => ({
    message: "Extending a trial's time limit is turned off on this instance.",
    nextStep: "Ask an administrator to turn it on, or let the trials finish within their current limit.",
  }),
  eval_extend_contended: () => ({
    message: "The eval is busy, so the server could not tell whether this request was recorded.",
    nextStep: "Retry sends the same request, so it will not extend twice.",
  }),
  eval_extend_wall_exceeded: () => ({
    message: "A trial already failed at its time limit, so the limit can no longer be extended.",
    nextStep: "Let the eval finish or cancel it. A new eval can start with a longer trial time limit.",
  }),
  eval_extend_deadline_passed: () => ({
    message: "A running trial is already past its time limit, so the limit can no longer be extended.",
    nextStep: "The trial stops on its own. A new eval can start with a longer trial time limit.",
  }),
  eval_extend_worker_unsupported: () => ({
    message: "A worker running a trial cannot extend its time limit.",
    nextStep: "Wait for the trial to finish on a worker that can, or cancel the eval.",
  }),
  eval_extend_cap_disabled: () => ({
    message: "Extending a trial's time limit is turned off: one extension may add no time.",
    nextStep: "Ask an administrator to raise the extension limit above zero.",
  }),
  eval_extend_over_cap: ({ limit }) => ({
    message:
      limit === undefined
        ? "That is more time than one extension may add."
        : `That is more than one extension may add, ${formatDuration(limit)}.`,
    nextStep: limit === undefined ? "Choose a shorter duration." : `Choose ${formatDuration(limit)} or less.`,
  }),
  eval_extend_over_ceiling: ({ limit, room }) => ({
    message:
      limit === undefined
        ? "That would take the time limit over the instance's maximum."
        : `That would take the time limit over the instance's maximum of ${formatDuration(limit)}.`,
    nextStep: roomLine(room, "The limit is already at the maximum.") || "Choose a shorter duration.",
  }),
  eval_extend_over_timer_limit: ({ limit, room }) => ({
    message:
      limit === undefined
        ? "That would take the time limit over the longest a worker can time."
        : `That would take the time limit over the longest a worker can time, ${formatDuration(limit)}.`,
    nextStep: roomLine(room, "The limit is already as long as a worker can time.") || "Choose a shorter duration.",
  }),
};

const GENERIC: EvalReasonText = {
  message: "The request could not be completed.",
  nextStep: "Try again. If it keeps failing, reload the page.",
};

function payloadOf(err: unknown): { error?: string; reason?: string; limit?: number; room?: number } {
  if (!(err instanceof ApiError) || typeof err.body !== "object" || err.body === null) return {};
  const body = err.body as { error?: unknown; reason?: unknown; limit_seconds?: unknown; room_seconds?: unknown };
  const seconds = (v: unknown) => (typeof v === "number" && Number.isSafeInteger(v) && v >= 0 ? v : undefined);
  return {
    error: typeof body.error === "string" && body.error !== "" ? body.error : undefined,
    reason: typeof body.reason === "string" && body.reason !== "" ? body.reason : undefined,
    limit: seconds(body.limit_seconds),
    room: seconds(body.room_seconds),
  };
}

/**
 * evalReasonText maps an eval API failure to a message and a next step by the server's `reason`
 * code. An unknown or missing reason falls back to the server's own `error` text, then to a generic
 * message. It never reads the HTTP status.
 */
export function evalReasonText(err: unknown): EvalReasonText {
  const { error, reason, limit, room } = payloadOf(err);
  if (reason === "invalid_eval_request") {
    // The server's detail follows the code ("invalid_eval_request: owner already has two non-terminal evals").
    const detail = error?.replace(/^invalid_eval_request:?\s*/, "").trim();
    if (detail?.includes("two non-terminal evals")) {
      return {
        message: "You already have two active evals.",
        nextStep: TWO_ACTIVE_NEXT_STEP,
        reason,
      };
    }
    return {
      message: detail ? `The eval request was not accepted: ${detail.replace(/\.$/, "")}.` : "The eval request was not accepted.",
      nextStep: "Review the form, then try again.",
      reason,
    };
  }
  // An own-key lookup: a reason named "constructor" or "__proto__" must not hit the prototype.
  if (reason && Object.prototype.hasOwnProperty.call(EXTEND_BY_REASON, reason)) {
    return { ...EXTEND_BY_REASON[reason]({ limit, room }), reason };
  }
  const entry = reason && Object.prototype.hasOwnProperty.call(BY_REASON, reason) ? BY_REASON[reason] : undefined;
  if (entry) return { ...entry, reason };
  if (error) return { message: error, ...(reason ? { reason } : {}) };
  return { ...GENERIC, ...(reason ? { reason } : {}) };
}

/**
 * The same as evalReasonText for a refused extend, where two reasons mean something the shared table's
 * draft wording does not: a reused idempotency key (the request was already sent with another duration)
 * and a state conflict (the eval is no longer running).
 */
export function extendRefusalText(err: unknown): EvalReasonText {
  const text = evalReasonText(err);
  if (text.reason === "eval_idempotency_conflict") {
    return {
      message: "That request was already used for a different duration.",
      nextStep: "Choose a duration and start a new extend.",
      reason: text.reason,
    };
  }
  if (text.reason === "eval_state_conflict") {
    return { message: "The eval is no longer running, so its trials cannot be extended.", reason: text.reason };
  }
  return text;
}

/**
 * What a failure that is NOT a definite answer says (a lost connection, a timeout, a 5xx, a busy eval, a
 * sign-out, a refused write). Each one leaves open whether the extension was recorded, so each ends
 * with the retry that cannot extend twice.
 */
export function extendUnclearText(err: unknown): EvalReasonText {
  const retry = "Retry sends the same request, so it will not extend twice.";
  if (!(err instanceof ApiError)) {
    return { message: "The request did not get an answer.", nextStep: `Check your connection. ${retry}` };
  }
  const { reason } = payloadOf(err);
  if (reason === "eval_extend_contended") return { ...EXTEND_BY_REASON.eval_extend_contended({}), reason };
  if (err.status === 401) return { message: "Your session ended before the request got an answer.", nextStep: `Sign in again. ${retry}` };
  if (err.status === 403) return { message: "The server did not accept the request.", nextStep: `Reload the page. ${retry}` };
  if (err.status >= 500) return { message: "The server hit an error before it answered.", nextStep: retry };
  return { message: "The server did not give a clear answer.", nextStep: retry };
}
