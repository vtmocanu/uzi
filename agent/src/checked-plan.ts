// The plan-gate contract shared by the runner and both lead executors:
// the validated server candidate approved by a checker or a human, the implement-prompt context
// that carries it, and the bound on automatic revision rounds. One copy, so the two harnesses
// cannot drift on what "exactly the approved candidate" means.

import type { Milestone } from "./protocol.js";
import { TrustedExecutionRefusal } from "./trusted-execution-refusal.js";

/** The most automatic (checker-requested) revision rounds a plan gate accepts (PRD #2150). */
const MAX_AUTOMATIC_ROUND = 4;

/** One tuple for the human gate and its approved bundle. Semantic plan bytes retain
 * their raw PlanHash identity; structural plans use the checker's normalized text. */
export function gatedPlanPresentation(
  raw: { plan: string; milestones: Milestone[] | undefined },
  checked: { plan: string; milestones: Milestone[]; candidate_digest: string },
  semanticDigest?: string,
) {
  return {
    plan: semanticDigest ? raw.plan : checked.plan,
    milestones: checked.milestones,
    candidate_digest: semanticDigest ?? checked.candidate_digest,
  };
}

/**
 * Validate the whole canonical approval bundle before adopting any of it. The digest is an opaque
 * server SHA-256 identity, not a locally recomputed proof of approval; the bundle must belong to
 * the claim generation this execution holds. Throws TrustedExecutionRefusal on any defect.
 */
export function validateCheckedPlanBundle(
  canonical: { plan: string; milestones: Milestone[]; candidate_digest: string; claimGeneration: number } | undefined,
  executionGeneration: number | undefined,
): { plan: string; milestones: Milestone[] } {
  if (
    !canonical || typeof canonical !== "object" ||
    typeof canonical.plan !== "string" || !canonical.plan.trim() ||
    !Array.isArray(canonical.milestones) ||
    !Array.from(canonical.milestones).every((m) =>
      m !== null && typeof m === "object" &&
      typeof m.id === "string" && m.id.trim().length > 0 &&
      typeof m.title === "string" && m.title.trim().length > 0
    ) ||
    typeof canonical.candidate_digest !== "string" ||
    canonical.candidate_digest.length !== 64 ||
    !/^[0-9a-f]{64}$/.test(canonical.candidate_digest) ||
    !Number.isSafeInteger(canonical.claimGeneration) || canonical.claimGeneration <= 0 ||
    !Number.isSafeInteger(executionGeneration) || (executionGeneration ?? 0) <= 0 ||
    canonical.claimGeneration !== executionGeneration
  ) throw new TrustedExecutionRefusal("invalid checked plan approval bundle");
  // Server values verbatim, including nested keys and explicit [].
  return { plan: canonical.plan, milestones: canonical.milestones };
}

/** The implement-prompt prefix that repeats the approved server contract on every attempt: an
 *  interrupted first attempt may not have delivered it to the model or updated the old session.
 *  The entire approved milestone list is serialized, including nested values and explicit []. */
export function checkedImplementationContext(plan: string, milestones: unknown, issuesMode?: boolean): string {
  return `The following server contract is explicitly ${issuesMode ? "accepted" : "approved"} for implementation and supersedes the local plan in this session. Follow its prose and full milestone contract.\n\n${plan}\n\n<approved_milestone_contract>\n${JSON.stringify(milestones)}\n</approved_milestone_contract>\n\n`;
}

/** Added to the implement prompt of a plan no one approved (#5338): such a run writes proposals
 *  that people read, and the plan check is no part of what is proposed. */
export const PLAN_CHECK_UNMENTIONED_NOTE = "Do not mention or quote the plan check in any proposal you write.\n\n";

/** Validate one automatic revision round: strictly increasing and within the bound. Returns it. */
export function nextAutomaticRound(round: number, previous: number): number {
  if (!Number.isInteger(round) || round <= previous || round > MAX_AUTOMATIC_ROUND)
    throw new TrustedExecutionRefusal("invalid automatic plan revision round");
  return round;
}
