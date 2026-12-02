// Issue #4917: the predicate the runner hands the plan revision recovery's claimed-reclaim acknowledgment. It must
// name every typed stop or switch the flight's own report wrapper throws, and nothing that is an unknown outcome.
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { RequestError } from "../src/client.js";
import { DiskParkSignal } from "../src/cache-cap.js";
import { EvalTrialError } from "../src/eval-trial.js";
import { PlanRevisionRecoveryStoppedError } from "../src/plan-revision-retry.js";
import { CredentialSwitchSignal } from "../src/steering.js";
import {
  FreshReconcileStop, RetainedRecoveryStop, ServerWallParkedError, StaleClaimError, isReportControlOutcome,
} from "../src/runner.js";

describe("issue #4917 isReportControlOutcome", () => {
  for (const [name, make] of [
    ["a credential switch signal", () => new CredentialSwitchSignal()],
    ["a stale claim", () => new StaleClaimError()],
    ["a hard disk park signal", () => new DiskParkSignal(false)],
    ["a preventive disk park signal", () => new DiskParkSignal(true)],
    ["a server wall park", () => new ServerWallParkedError()],
    ["a retained recovery stop (the pending iteration park)", () => new RetainedRecoveryStop()],
    ["a fresh reconcile stop (a RetainedRecoveryStop subclass)", () => new FreshReconcileStop()],
    ["an eval trial error", () => new EvalTrialError("needs_human: approval_blocked")],
  ] as const satisfies readonly (readonly [string, () => Error])[]) {
    it(`${name} is a control outcome`, () => {
      assert.equal(isReportControlOutcome(make()), true);
    });
  }

  for (const [name, make] of [
    ["a plain error", () => new Error("reply lost")],
    ["a plan revision recovery stop", () => new PlanRevisionRecoveryStoppedError("plan revision recovery stopped at claimed", "claimed")],
    ["a request error", () => new RequestError("POST", "/state", 503, "try again")],
    ["a non-error value", () => "retained recovery stopped; custody retained"],
    ["undefined", () => undefined],
  ] as const satisfies readonly (readonly [string, () => unknown])[]) {
    it(`${name} is not a control outcome`, () => {
      assert.equal(isReportControlOutcome(make()), false);
    });
  }
});
