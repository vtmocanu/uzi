// Issue #4158: the retained same-gate handoff's wire body.
//
// retainedHandoffReport builds the awaiting_approval re-presentation the worker POSTs when it
// takes over an unchanged retained gate. It is the TypeScript twin of the api's handoffWireReport
// (api/internal/workersvc/retained_handoff.go); both are checked against the cases in
// fixtures/retained-gate-handoff/wire-report.json.
//
// It is pure and fail closed: a claim lacking any input the report cannot be built from yields
// undefined. It never mints an id (the presentation id is the claim's persisted one) and never
// sends adopt_gate_revision. Whether the claim may be handed off at all is NOT decided here: the
// runner admits the handoff only on `claim.resume_gate_retainable === true` (see
// isRetainedHandoffClaim), a fact the shared fixture's claims do not carry.
import type { ClaimResponse, Milestone } from "./protocol.js";

/** The exact JSON key order and set of the handoff re-presentation (milestones and size_class
 *  are the only optional keys). */
export interface RetainedHandoffReport {
  status: "awaiting_approval";
  claim_generation: number;
  session_id: string;
  presentation_id: string;
  plan_md: string;
  milestones?: Milestone[];
  required_capabilities: string[];
  required_tools: string[];
  size_class?: string;
  require_claimed_source: true;
}

export type RetainedHandoffClaim = Pick<ClaimResponse, "claim_generation" | "session_id" | "plan_md" |
  "milestones" | "resume_gate_presentation_id" | "resume_gate_presented" | "resume_gate_retainable">;

/** True only when the server proved the gate retainable: exactly the literal `true`. */
export function isRetainedHandoffClaim(claim: Pick<ClaimResponse, "resume_gate_retainable">): boolean {
  return claim.resume_gate_retainable === true;
}

const nonBlank = (v: unknown): v is string => typeof v === "string" && v.trim() !== "";

function stringList(v: unknown): string[] | undefined {
  if (v === undefined || v === null) return [];
  if (!Array.isArray(v) || v.some(item => typeof item !== "string")) return undefined;
  return [...v];
}

/** The re-presentation body for a claim, or undefined when any required input is missing or blank. */
export function retainedHandoffReport(claim: RetainedHandoffClaim): RetainedHandoffReport | undefined {
  const presented = claim.resume_gate_presented;
  if (!Number.isSafeInteger(claim.claim_generation) || (claim.claim_generation ?? 0) <= 0 ||
      !nonBlank(claim.session_id) || !nonBlank(claim.plan_md) ||
      !nonBlank(claim.resume_gate_presentation_id) ||
      presented === undefined || presented === null || typeof presented !== "object") return undefined;
  const capabilities = stringList(presented.required_capabilities);
  const tools = stringList(presented.required_tools);
  if (capabilities === undefined || tools === undefined) return undefined;
  if (presented.size_class !== undefined && presented.size_class !== null && typeof presented.size_class !== "string") return undefined;
  const report: RetainedHandoffReport = {
    status: "awaiting_approval",
    claim_generation: claim.claim_generation!,
    session_id: claim.session_id,
    presentation_id: claim.resume_gate_presentation_id,
    plan_md: claim.plan_md,
    required_capabilities: capabilities,
    required_tools: tools,
    require_claimed_source: true,
  };
  // Milestones exactly as delivered: absent stays absent, [] stays [], a list stays a list.
  if (claim.milestones !== undefined && claim.milestones !== null) report.milestones = structuredClone(claim.milestones);
  if (typeof presented.size_class === "string") report.size_class = presented.size_class;
  return report;
}
