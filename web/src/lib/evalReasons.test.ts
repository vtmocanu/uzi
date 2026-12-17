import { describe, expect, it } from "vitest";
import { ApiError } from "./apiError";
import { evalReasonText, extendRefusalText, extendUnclearText } from "./evalReasons";

const refusal = (status: number, reason: string, error = "server text") => new ApiError(status, error, { error, reason });

describe("evalReasonText", () => {
  it.each([
    "eval_resource_not_found",
    "issue_not_open",
    "issue_too_large",
    "eval_base_lookup_unavailable",
    "eval_idempotency_conflict",
    "eval_revision_conflict",
    "eval_admission_changed",
    "eval_state_conflict",
    "no_credential_for_harness",
    "eval_credential_binding_unavailable",
    "eval_publication_policy_conflict",
    "holdouts_disabled",
    "holdout_image_not_allowed",
    "holdout_verifier_unavailable",
    "holdout_verification_required",
    "holdout_teardown_pending",
    "holdout_reupload_required",
    "holdout_verification_attempts_exhausted",
    "holdout_placement_busy",
    "instance_intake_paused",
    "paired_admission_disabled",
  ])("maps %s to its own message and a next step, ignoring the server text", (reason) => {
    const text = evalReasonText(refusal(409, reason));
    expect(text.reason).toBe(reason);
    expect(text.message).not.toBe("server text");
    expect(text.nextStep).toBeTruthy();
  });

  it("keys on the reason, never the status", () => {
    // holdouts_disabled is a 503 on upload and a 409 on confirm.
    expect(evalReasonText(refusal(503, "holdouts_disabled"))).toEqual(evalReasonText(refusal(409, "holdouts_disabled")));
    // A status with no reason is not guessed at.
    const bare = evalReasonText(new ApiError(409, "conflict", { error: "conflict" }));
    expect(bare).toEqual({ message: "conflict" });
  });

  it("follows the docs/evals.md confirmation table for the next steps", () => {
    expect(evalReasonText(refusal(409, "eval_revision_conflict")).nextStep).toBe(
      "Fetch the current draft and review its revision before confirming again.",
    );
    expect(evalReasonText(refusal(409, "holdout_reupload_required")).nextStep).toBe(
      "Upload the manifest again and verify the new revision.",
    );
    expect(evalReasonText(refusal(409, "holdout_image_not_allowed")).nextStep).toMatch(/approved image/);
    expect(evalReasonText(refusal(409, "holdout_verification_required")).nextStep).toMatch(/Verify red/);
    expect(evalReasonText(refusal(409, "holdout_teardown_pending")).nextStep).toMatch(/Wait for the controller/);
    expect(evalReasonText(refusal(503, "holdouts_disabled")).nextStep).toBe(
      "A draft with a holdout attached cannot be confirmed until an administrator turns them on.",
    );
  });

  it("explains the two-active-evals refusal with the stale-draft next step", () => {
    const text = evalReasonText(
      refusal(400, "invalid_eval_request", "invalid_eval_request: owner already has two non-terminal evals"),
    );
    expect(text).toEqual({
      message: "You already have two active evals.",
      nextStep: "Cancel or delete a stale draft, then retry.",
      reason: "invalid_eval_request",
    });
  });

  it("shows the server's detail for any other invalid request, without the code prefix", () => {
    const text = evalReasonText(
      refusal(400, "invalid_eval_request", "invalid_eval_request: confirm_grading is required for this revision"),
    );
    expect(text.message).toBe("The eval request was not accepted: confirm_grading is required for this revision.");
    expect(text.nextStep).toBe("Review the form, then try again.");
    expect(evalReasonText(refusal(400, "invalid_eval_request", "invalid_eval_request")).message).toBe(
      "The eval request was not accepted.",
    );
  });

  it("names every manifest refusal as one invalid-manifest message and keeps the code", () => {
    for (const reason of ["holdout_invalid_json", "holdout_invalid_image_digest", "holdout_overlapping_paths"]) {
      expect(evalReasonText(refusal(400, reason))).toMatchObject({ message: "The holdout manifest is not valid.", reason });
    }
    expect(evalReasonText(refusal(413, "holdout_too_large")).message).toBe("The holdout manifest is too large.");
  });

  it("falls back to the server text for an unknown reason, then to a generic message", () => {
    expect(evalReasonText(refusal(422, "some_new_reason", "something specific"))).toEqual({
      message: "something specific",
      reason: "some_new_reason",
    });
    const generic = evalReasonText(new ApiError(500, "request failed (500)"));
    expect(generic.message).toBe("The request could not be completed.");
    expect(generic.nextStep).toBeTruthy();
    expect(generic.reason).toBeUndefined();
    expect(evalReasonText(new Error("boom")).message).toBe("The request could not be completed.");
    expect(evalReasonText(undefined).message).toBe("The request could not be completed.");
  });

  it("looks a reason up by own key only, so a prototype name falls back to the server text", () => {
    for (const reason of ["constructor", "__proto__", "toString", "hasOwnProperty"]) {
      expect(evalReasonText(refusal(409, reason, "server says no"))).toEqual({ message: "server says no", reason });
    }
  });

  it("gives a state conflict a page-neutral next step, without asking for a reload", () => {
    const text = evalReasonText(refusal(409, "eval_state_conflict"));
    expect(text.message).toBe("The eval's state changed before this action applied.");
    expect(text.nextStep).toBe("Check its current status before trying again.");
    // Where the status is shown is the page's to say (EvalView's cancel notice), not the shared table's.
    expect(text.nextStep).not.toMatch(/below|above/i);
    expect(`${text.message} ${text.nextStep}`).not.toMatch(/reload/i);
  });
});

// Issue #5142: the refusals of POST /api/evals/{id}/extend. A refusal that names a limit also carries
// limit_seconds and room_seconds, which the copy uses.
const limited = (reason: string, limit?: number, room?: number) =>
  new ApiError(409, "server text", {
    error: "server text",
    reason,
    ...(limit === undefined ? {} : { limit_seconds: limit }),
    ...(room === undefined ? {} : { room_seconds: room }),
  });

describe("extend refusals", () => {
  it.each([
    ["eval_extend_disabled", "Extending a trial's time limit is turned off on this instance."],
    ["eval_extend_contended", "The eval is busy, so the server could not tell whether this request was recorded."],
    ["eval_extend_wall_exceeded", "A trial already failed at its time limit, so the limit can no longer be extended."],
    ["eval_extend_deadline_passed", "A running trial is already past its time limit, so the limit can no longer be extended."],
    ["eval_extend_worker_unsupported", "A worker running a trial cannot extend its time limit."],
    ["eval_extend_cap_disabled", "Extending a trial's time limit is turned off: one extension may add no time."],
    ["eval_extend_over_cap", "That is more time than one extension may add."],
    ["eval_extend_over_ceiling", "That would take the time limit over the instance's maximum."],
    ["eval_extend_over_timer_limit", "That would take the time limit over the longest a worker can time."],
  ])("says %s in its own words and gives a next step, ignoring the server text", (reason, message) => {
    const text = evalReasonText(limited(reason));
    expect(text.reason).toBe(reason);
    expect(text.message).toBe(message);
    expect(text.nextStep).toBeTruthy();
    expect(`${text.message} ${text.nextStep}`).not.toContain("server text");
  });

  it("names the cap and what to choose when the server sends the limit", () => {
    expect(evalReasonText(limited("eval_extend_over_cap", 14400, 14400))).toEqual({
      message: "That is more than one extension may add, 4 hours.",
      nextStep: "Choose 4 hours or less.",
      reason: "eval_extend_over_cap",
    });
    expect(evalReasonText(limited("eval_extend_over_cap")).nextStep).toBe("Choose a shorter duration.");
  });

  it("names the ceiling and the room it leaves, or says the limit is already at it", () => {
    expect(evalReasonText(limited("eval_extend_over_ceiling", 86400, 3600))).toMatchObject({
      message: "That would take the time limit over the instance's maximum of 24 hours.",
      nextStep: "At most 1 hour more fits.",
    });
    expect(evalReasonText(limited("eval_extend_over_ceiling", 86400, 0)).nextStep).toBe("The limit is already at the maximum.");
    expect(evalReasonText(limited("eval_extend_over_ceiling")).nextStep).toBe("Choose a shorter duration.");
  });

  it("names the longest a worker can time and the room left", () => {
    expect(evalReasonText(limited("eval_extend_over_timer_limit", 2073600, 2070000))).toMatchObject({
      message: "That would take the time limit over the longest a worker can time, 576 hours.",
      nextStep: "At most 575 hours more fits.",
    });
    expect(evalReasonText(limited("eval_extend_over_timer_limit", 2073600, 0)).nextStep).toBe(
      "The limit is already as long as a worker can time.",
    );
  });

  it("ignores a limit that is not a whole number of seconds", () => {
    const bad = new ApiError(409, "x", { error: "x", reason: "eval_extend_over_cap", limit_seconds: "4h", room_seconds: -1 });
    expect(evalReasonText(bad).message).toBe("That is more time than one extension may add.");
  });

  it("gives a reused key and a state conflict wording that fits an extend, not a draft", () => {
    expect(extendRefusalText(refusal(409, "eval_idempotency_conflict"))).toEqual({
      message: "That request was already used for a different duration.",
      nextStep: "Choose a duration and start a new extend.",
      reason: "eval_idempotency_conflict",
    });
    expect(extendRefusalText(refusal(409, "eval_state_conflict"))).toEqual({
      message: "The eval is no longer running, so its trials cannot be extended.",
      reason: "eval_state_conflict",
    });
    // Every other reason is the shared table's.
    expect(extendRefusalText(limited("eval_extend_disabled"))).toEqual(evalReasonText(limited("eval_extend_disabled")));
    expect(extendRefusalText(new Error("boom")).message).toBe("The request could not be completed.");
  });
});

describe("extendUnclearText", () => {
  const retry = "Retry sends the same request, so it will not extend twice.";

  it.each([
    ["a lost connection", new TypeError("Failed to fetch"), "The request did not get an answer.", `Check your connection. ${retry}`],
    ["a sign-out", new ApiError(401, "request failed (401)"), "Your session ended before the request got an answer.", `Sign in again. ${retry}`],
    ["a refused write", new ApiError(403, "forbidden", { error: "forbidden" }), "The server did not accept the request.", `Reload the page. ${retry}`],
    ["a server error", new ApiError(502, "bad gateway"), "The server hit an error before it answered.", retry],
    ["an unrecognized answer", new ApiError(429, "slow down", { error: "slow down" }), "The server did not give a clear answer.", retry],
  ])("words %s and ends with the retry that cannot extend twice", (_name, err, message, nextStep) => {
    expect(extendUnclearText(err)).toEqual({ message, nextStep });
  });

  it("words the busy eval as the one ambiguous refusal", () => {
    expect(extendUnclearText(limited("eval_extend_contended"))).toEqual({
      message: "The eval is busy, so the server could not tell whether this request was recorded.",
      nextStep: retry,
      reason: "eval_extend_contended",
    });
  });
});
