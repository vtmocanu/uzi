import { describe, expect, it } from "vitest";
import type { EvalReport } from "../../lib/apiTypes";
import { evalsApi } from "../../mocks/mockApi/evals";
import { reportIsSettled } from "./EvalReportEvidence";

async function base() {
  const report = await evalsApi.getEvalReport("eval-completed");
  const [published] = report.publications!;
  const ci = published.ci_on_live_target!;
  const check = (patch: Record<string, unknown>): EvalReport => ({
    ...report,
    publications: [{ ...published, ci_on_live_target: { ...ci, checks: [{ ...ci.checks[0], ...patch }] } }],
  });
  return { report, check };
}

describe("reportIsSettled", () => {
  it("treats the completed mock as settled", async () => {
    expect(reportIsSettled((await base()).report)).toBe(true);
  });

  it("is unsettled on a pending reservation", async () => {
    const { report } = await base();
    expect(reportIsSettled({ ...report, publications: [], publication_reservation_pending: true })).toBe(false);
  });

  it("is unsettled on a published check awaiting observation or pending", async () => {
    const { check } = await base();
    expect(reportIsSettled(check({ awaiting_observation: true }))).toBe(false);
    expect(reportIsSettled(check({ status: "pending" }))).toBe(false);
  });

  it("ignores CI evidence and reservations once authority is revoked", async () => {
    const { report, check } = await base();
    const revoked = { publication_reason: "authority_revoked" };
    expect(reportIsSettled({ ...check({ status: "pending" }), ...revoked })).toBe(true);
    expect(reportIsSettled({ ...check({ awaiting_observation: true }), ...revoked })).toBe(true);
    expect(reportIsSettled({ ...report, publications: [], publication_reservation_pending: true, ...revoked })).toBe(true);
  });

  it("still polls in-flight stages when revoked", async () => {
    const { report } = await base();
    for (const stage of ["reserved", "ref_pending", "ref_created", "draft_pending", "cleanup_pending"]) {
      expect(reportIsSettled({ ...report, publication_reason: "authority_revoked", publications: [{ trial_id: "t", stage }] })).toBe(false);
    }
    expect(reportIsSettled({ ...report, publication_reason: "authority_revoked", publications: [{ trial_id: "t", stage: "released" }] })).toBe(true);
  });
});
