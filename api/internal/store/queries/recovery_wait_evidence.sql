-- Issue #4918: diagnostics-only evidence for an adoption-refusal park. Nothing here gates a
-- decision: recovery_wait_detail stays the only value Resume and every SQL fence read.

-- name: UpsertRunRecoveryWaitEvidence :execrows
-- Written by the after-response job of an APPLIED park, never by the park transaction. The SELECT
-- filters on the statement's own snapshot: the run must be parked at the stamped episode
-- (recovery_wait_count = @stamp), at retained_recovery_adoption_failed, with the detail the reason
-- pairs with, as that snapshot sees it. A write whose snapshot predates a newer park (or an
-- uncommitted Resume) can therefore still insert a row stamped with the older episode, and the
-- statement can fail (a timeout, 23503 when the run is deleted mid-write, and 40001 only under a
-- REPEATABLE READ or SERIALIZABLE default, e.g. when a concurrent writer locked the run row or wrote
-- this evidence row first; nothing is written, and a park that is still current shows the fallback).
-- ON CONFLICT never
-- lets an older stamp replace a newer row. RecoveryWaitEvidenceForOwner shows a row only while its
-- stamp and pairing match the loaded run: that reader check is load-bearing and must not be removed.
-- The variable is kept only when it names a SECRET delivery receipt of THIS run (retired versions
-- included) and holds no AWS access-key-id shape (the api's worker-input validator, workersvc
-- evidenceAWSKeyIDRE; the agent's own check matches the AKIA prefix only);
-- otherwise it is omitted and the rest of the record is still written.
INSERT INTO run_recovery_wait_evidence (
    run_id, recovery_wait_count, reason, finding_commit, finding_detector, finding_rule_id,
    finding_attribution, finding_variable, finding_more, recorded_at)
SELECT r.id, r.recovery_wait_count, @reason::text,
       sqlc.narg('finding_commit')::text, sqlc.narg('finding_detector')::text,
       sqlc.narg('finding_rule_id')::text, sqlc.narg('finding_attribution')::text,
       CASE WHEN sqlc.narg('finding_rule_id')::text = 'uzi-run-env'
                 AND sqlc.narg('finding_variable')::text !~ '(AK|AS)IA[A-Z0-9]{16}'
                 AND EXISTS (SELECT 1 FROM run_env_receipts e
                              WHERE e.run_id = r.id AND e.name = sqlc.narg('finding_variable')::text AND e.secret)
            THEN sqlc.narg('finding_variable')::text END,
       sqlc.narg('finding_more')::int, now()
FROM runs r
WHERE r.id = @run_id::uuid
  AND r.recovery_wait_count = @stamp::int
  AND r.status = 'recovery_wait'
  AND r.recovery_wait_cause = 'retained_recovery_adoption_failed'
  AND ((@reason::text IN ('finding_on_source', 'restricted_root_reachable', 'restricted_root_on_related_tip')
        AND r.recovery_wait_detail = 'secret_remediation_active')
       OR (@reason::text = 'proof_unavailable' AND r.recovery_wait_detail = 'remediation_proof_unknown'))
ON CONFLICT (run_id) DO UPDATE SET
    recovery_wait_count = EXCLUDED.recovery_wait_count,
    reason = EXCLUDED.reason,
    finding_commit = EXCLUDED.finding_commit,
    finding_detector = EXCLUDED.finding_detector,
    finding_rule_id = EXCLUDED.finding_rule_id,
    finding_attribution = EXCLUDED.finding_attribution,
    finding_variable = EXCLUDED.finding_variable,
    finding_more = EXCLUDED.finding_more,
    recorded_at = EXCLUDED.recorded_at
WHERE run_recovery_wait_evidence.recovery_wait_count <= EXCLUDED.recovery_wait_count;

-- name: GetRunRecoveryWaitEvidence :one
-- The owner read: bound to the viewer through the run, so a row of another user's run is
-- never returned (ErrNoRows). The caller still shows it only for the run's current park episode.
SELECT e.run_id, e.recovery_wait_count, e.reason, e.finding_commit, e.finding_detector,
       e.finding_rule_id, e.finding_attribution, e.finding_variable, e.finding_more, e.recorded_at
FROM run_recovery_wait_evidence e
JOIN runs r ON r.id = e.run_id
WHERE e.run_id = @run_id::uuid AND r.user_id = @viewer_id::uuid;
