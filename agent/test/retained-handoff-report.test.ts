// Issue #4158: the TypeScript retainedHandoffReport builder against the api's shared fixture.
import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { retainedHandoffReport, isRetainedHandoffClaim, type RetainedHandoffClaim } from "../src/retained-handoff.js";

interface Case { name: string; claim: RetainedHandoffClaim; report: Record<string, unknown> }
const cases = (JSON.parse(readFileSync(new URL("../../fixtures/retained-gate-handoff/wire-report.json", import.meta.url), "utf8")) as { cases: Case[] }).cases;

describe("retainedHandoffReport", () => {
  it("loads the three shared cases", () => assert.equal(cases.length, 3));
  for (const c of cases) {
    it(`matches the fixture: ${c.name}`, () => {
      const got = retainedHandoffReport(c.claim);
      assert.deepEqual(got, c.report);
      assert.deepEqual(Object.keys(got!).sort(), Object.keys(c.report).sort());
      assert.equal("milestones" in got!, "milestones" in c.claim);
    });
  }

  it("does not alias the claim's milestones", () => {
    const c = cases[2]!;
    const got = retainedHandoffReport(c.claim)!;
    got.milestones![0]!.title = "changed";
    assert.equal(c.claim.milestones![0]!.title, "First");
  });

  it("fails closed on any missing or blank required input", () => {
    const base = cases[0]!.claim;
    const broken: Partial<RetainedHandoffClaim>[] = [
      { claim_generation: undefined }, { claim_generation: 0 }, { session_id: undefined }, { session_id: "  " },
      { session_id: null }, { plan_md: undefined }, { plan_md: "" }, { resume_gate_presentation_id: undefined },
      { resume_gate_presentation_id: "" }, { resume_gate_presented: undefined },
    ];
    for (const patch of broken) assert.equal(retainedHandoffReport({ ...base, ...patch }), undefined, JSON.stringify(patch));
  });

  it("normalises null requirement lists to empty, like the api", () => {
    const got = retainedHandoffReport({ ...cases[0]!.claim, resume_gate_presented: { required_capabilities: null, required_tools: null } });
    assert.deepEqual(got?.required_capabilities, []);
    assert.deepEqual(got?.required_tools, []);
  });

  it("never carries an adoption or minted id", () => {
    for (const c of cases) assert.equal("adopt_gate_revision" in retainedHandoffReport(c.claim)!, false);
  });

  it("retainability is decided by the literal true, outside the builder", () => {
    assert.equal(isRetainedHandoffClaim({ resume_gate_retainable: true }), true);
    for (const v of [false, undefined, null, "true", 1]) assert.equal(isRetainedHandoffClaim({ resume_gate_retainable: v as never }), false);
    assert.ok(retainedHandoffReport({ ...cases[0]!.claim, resume_gate_retainable: false }));
  });
});
