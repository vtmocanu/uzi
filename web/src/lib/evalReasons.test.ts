import { describe, expect, it } from "vitest";
import { ApiError } from "./apiError";
import { evalReasonText } from "./evalReasons";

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
