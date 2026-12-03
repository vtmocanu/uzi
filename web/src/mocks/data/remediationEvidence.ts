import type { Run } from "../../lib/api";
import { minsAgo } from "./time";
import { mockRuns } from "./runs";

// ?mock=remediation-evidence (issue #4976): two of the demo user's own runs held at
// recovery_wait / retained_recovery_adoption_failed / secret_remediation_active, so the run
// page's "What was flagged" panel (issue #4918, runView/RemediationEvidence.tsx) and its honest
// fallback are reachable in the demo. Seeded only under that scenario (store.ts).
//
//   - run-remediation-evidence: its single-run read carries a reason and one Gitleaks finding.
//   - run-remediation-no-evidence: no evidence, so the panel shows its fallback.
//
// The evidence never sits on the stored run: the list projection copies the whole run, and the
// server sends evidence on the single-run read only. mockApi.getRun overlays it from
// remediationEvidenceById while the run still holds the matching park.

const template = mockRuns.find((r) => r.id === "run-pool-wait")!;

function remediationHeldRun(over: Pick<Run, "id" | "issue_iid" | "issue_title" | "created_at" | "updated_at">): Run {
  return {
    ...template,
    issue_description: "Remediation-evidence demo fixture.",
    branch: `agent/issue-${over.issue_iid}`,
    status: "recovery_wait",
    recovery_wait_cause: "retained_recovery_adoption_failed",
    recovery_wait_detail: "secret_remediation_active",
    recovery_wait_phase: null,
    // An adoption-refusal hold never carries a retry clock.
    recovery_retry_not_before: null,
    anthropic_select_reason: null,
    wait_on_limit: false,
    health: "ok",
    health_reason: null,
    health_since: null,
    finished_at: null,
    status_since: over.updated_at,
    ...over,
  };
}

export const remediationEvidenceRuns: Run[] = [
  remediationHeldRun({
    id: "run-remediation-evidence",
    issue_iid: 4918,
    issue_title: "Rotate the staging deploy key",
    created_at: minsAgo(95),
    updated_at: minsAgo(30),
  }),
  remediationHeldRun({
    id: "run-remediation-no-evidence",
    issue_iid: 4919,
    issue_title: "Move the release notes generator to the shared runner",
    created_at: minsAgo(80),
    updated_at: minsAgo(25),
  }),
];

// Single-run-read evidence by run id. Only run A has an entry. The reason pairs with the
// secret_remediation_active detail (apiTypes.ts recovery_wait_reason); a detector_commit
// attribution carries no qualifier, and there is no `more`.
export const remediationEvidenceById: Record<string, Pick<Run, "recovery_wait_reason" | "recovery_wait_finding">> = {
  "run-remediation-evidence": {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: {
      commit: "4c1e9b07d2a3",
      detector: "gitleaks_rule",
      rule_id: "generic-api-key",
      attribution: "detector_commit",
    },
  },
};
