import { describe, expect, it } from "vitest";
import type { EvalGradingConsent } from "../../lib/apiTypes";
import {
  gateReducer,
  gateStatus,
  initialGates,
  nextPolicyBlock,
  requiredConsents,
  type ConsentFlags,
  type GateAction,
  type GateState,
} from "./confirmGates";

const GRADING_ONLY: ConsentFlags = { grading: true, cross: false, pairwise: false };
const run = (state: GateState, ...actions: GateAction[]) => actions.reduce(gateReducer, state);
const at = (seq: number, revision: number, evalId = "e1") => ({ evalId, seq, revision });

describe("confirm gates", () => {
  it("never lowers the floor", () => {
    const s = run(initialGates("e1"), { type: "observe", revision: 4 }, { type: "observe", revision: 2 });
    expect(s.floor).toBe(4);
  });

  it("disables confirm while the rendered revision is below the floor, even with consent", () => {
    const s = run(
      initialGates("e1"),
      { type: "observe", revision: 3 },
      { type: "consent", revision: 3, flag: "grading", checked: true },
      { type: "observe", revision: 4 },
    );
    expect(gateStatus(s, at(5, 3), GRADING_ONLY)).toMatchObject({ floorMet: false, canConfirm: false, blocker: "loading" });
    // The consent was for 3; at 4 it no longer counts.
    expect(gateStatus(s, at(6, 4), GRADING_ONLY)).toMatchObject({ floorMet: true, canConfirm: false, blocker: "consent" });
  });

  it("clears the refresh gate only with a rendered read started after the invalidation that meets the floor", () => {
    let s = run(initialGates("e1"), { type: "observe", revision: 2 }, { type: "consent", revision: 2, flag: "grading", checked: true });
    expect(gateStatus(s, at(3, 2), GRADING_ONLY).canConfirm).toBe(true);
    s = gateReducer(s, { type: "invalidate", afterSeq: 5 });
    expect(s.consent).toBeNull();
    s = gateReducer(s, { type: "consent", revision: 2, flag: "grading", checked: true });
    // A read started before the invalidation (seq 4) renders the same revision: still gated.
    expect(gateStatus(s, at(4, 2), GRADING_ONLY)).toMatchObject({ refreshClear: false, canConfirm: false });
    // The fresh read (seq 5) at the same revision clears it.
    expect(gateStatus(s, at(5, 2), GRADING_ONLY)).toMatchObject({ refreshClear: true, canConfirm: true });
  });

  it("needs the fresh read to meet the floor too", () => {
    const s = run(initialGates("e1"), { type: "invalidate", afterSeq: 5 }, { type: "observe", revision: 3 });
    expect(gateStatus(s, at(5, 2), GRADING_ONLY).refreshClear).toBe(false);
    expect(gateStatus(s, at(6, 3), GRADING_ONLY).refreshClear).toBe(true);
  });

  it("only moves the required read forward", () => {
    const s = run(initialGates("e1"), { type: "invalidate", afterSeq: 9 }, { type: "invalidate", afterSeq: 7 });
    expect(s.refreshAfterSeq).toBe(9);
  });

  it("ties consent to the eval and the rendered revision", () => {
    const s = run(initialGates("e1"), { type: "consent", revision: 1, flag: "grading", checked: true });
    expect(gateStatus(s, at(1, 1), GRADING_ONLY).consent.grading).toBe(true);
    // Another eval at the same revision sees none of it.
    expect(gateStatus(s, at(1, 1, "e2"), GRADING_ONLY)).toMatchObject({ consent: { grading: false }, canConfirm: false });
    // Ticking at a new revision starts from nothing rather than inheriting the old flags.
    const next = run(s, { type: "consent", revision: 2, flag: "pairwise", checked: true });
    expect(next.consent).toEqual({ evalId: "e1", revision: 2, flags: { grading: false, cross: false, pairwise: true } });
  });

  it("requires every disclosed consent: cross exactly with a cross endpoint, pairwise exactly with pairwise runs", () => {
    const g = { endpoint: "https://lead", max_runs: 4, rubric_version: 1, admission_notice: "" } as EvalGradingConsent;
    expect(requiredConsents(undefined)).toEqual({ grading: false, cross: false, pairwise: false });
    expect(requiredConsents(g)).toEqual({ grading: true, cross: false, pairwise: false });
    expect(requiredConsents({ ...g, cross_endpoint: "https://cross", max_pairwise_runs: 0 })).toEqual({ grading: true, cross: true, pairwise: false });
    expect(requiredConsents({ ...g, max_pairwise_runs: 4 })).toEqual({ grading: true, cross: false, pairwise: true });
    const all = { grading: true, cross: true, pairwise: true };
    const partial = run(initialGates("e1"), { type: "consent", revision: 1, flag: "grading", checked: true }, { type: "consent", revision: 1, flag: "cross", checked: true });
    expect(gateStatus(partial, at(1, 1), all).blocker).toBe("consent");
    const full = gateReducer(partial, { type: "consent", revision: 1, flag: "pairwise", checked: true });
    expect(gateStatus(full, at(1, 1), all).canConfirm).toBe(true);
  });

  it("a draft without grading needs no consent", () => {
    expect(gateStatus(initialGates("e1"), at(1, 1), requiredConsents(undefined)).canConfirm).toBe(true);
  });

  it("blocks confirm while the holdout policy block is set, after the refresh gate", () => {
    const s = run(initialGates("e1"), { type: "policy", blocked: true }, { type: "consent", revision: 1, flag: "grading", checked: true });
    expect(gateStatus(s, at(1, 1), GRADING_ONLY)).toMatchObject({ canConfirm: false, blocker: "policy" });
    expect(gateStatus(run(s, { type: "policy", blocked: false }), at(1, 1), GRADING_ONLY).canConfirm).toBe(true);
  });
});

describe("holdout policy block", () => {
  const disabled = { ok: false as const, reason: "holdouts_disabled" };

  it("is set by holdouts_disabled from an upload, a verify or a confirm, on an attached draft only", () => {
    for (const op of ["put", "verify", "confirm"] as const) expect(nextPolicyBlock(false, op, disabled, true)).toBe(true);
    for (const op of ["put", "verify"] as const) expect(nextPolicyBlock(false, op, disabled, false)).toBe(false);
  });

  it("is set by a confirm's holdouts_disabled before the plain holdout read has loaded (the reason proves an attachment)", () => {
    expect(nextPolicyBlock(false, "confirm", disabled, false)).toBe(true);
  });

  it("is cleared by a successful upload, an accepted verify, a successful confirm or a verify refused for the image", () => {
    for (const op of ["put", "verify", "confirm"] as const) expect(nextPolicyBlock(true, op, { ok: true }, true)).toBe(false);
    expect(nextPolicyBlock(true, "verify", { ok: false, reason: "holdout_image_not_allowed" }, true)).toBe(false);
  });

  it("is kept by every other refusal, including an earlier-stage confirm refusal and an image refusal of a confirm", () => {
    for (const reason of ["eval_revision_conflict", "issue_not_open", "holdout_verification_required", "holdout_image_not_allowed"]) {
      expect(nextPolicyBlock(true, "confirm", { ok: false, reason }, true)).toBe(true);
    }
    for (const reason of ["holdout_verifier_unavailable", "holdout_reupload_required", undefined]) {
      expect(nextPolicyBlock(true, "verify", { ok: false, reason }, true)).toBe(true);
      expect(nextPolicyBlock(true, "put", { ok: false, reason }, true)).toBe(true);
    }
  });
});
