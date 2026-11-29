-- name: NextLeadEvalGrade :one
SELECT t.id, t.patch
FROM eval_trials t
JOIN eval_candidates c ON c.id = t.candidate_id
WHERE t.eval_id = @eval_id AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
  AND t.patch_size > 0
  AND NOT EXISTS (
      SELECT 1 FROM eval_gradings g WHERE g.eval_id = t.eval_id
      AND (g.trial_id = t.id AND g.reviewer = 'lead' OR g.run_id IS NOT NULL AND g.finished_at IS NULL)
  )
ORDER BY t.ordinal, c.label
LIMIT 1;

-- name: RecordSkippedLeadEvalGrade :exec
INSERT INTO eval_gradings (eval_id, trial_id, reviewer, result, finished_at)
VALUES (@eval_id, @trial_id, 'lead', @result, clock_timestamp());

-- name: AdmitLeadEvalGrade :one
-- The caller holds the eval lock and checks the activation gate, spend, and
-- frozen credentials before entering this query. Any binding must commit with
-- the new run.
WITH grade_run AS (
    INSERT INTO runs (user_id, repo_id, kind, issue_title, issue_description, report_only, harness, model, effort, auto_approve, wait_on_limit)
    SELECT e.owner_user_id, e.repo_id, 'eval_grade', 'Eval grade', '', true, @harness, @model, @effort, false, false
    FROM evals e JOIN eval_trials t ON t.eval_id = e.id
    WHERE e.id = @eval_id AND t.id = @trial_id AND e.status IN ('running', 'grading')
      AND e.confirmed_at IS NOT NULL AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
    RETURNING id
)
INSERT INTO eval_gradings (eval_id, trial_id, reviewer, run_id, deadline_at)
SELECT @eval_id, @trial_id, 'lead', id, clock_timestamp() + interval '15 minutes'
FROM grade_run
RETURNING run_id;

-- name: FinishEvalAfterLeadGrades :exec
UPDATE evals e
SET status = 'completed', finished_at = clock_timestamp()
WHERE e.id = @eval_id AND e.status = 'grading'
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials t
      WHERE t.eval_id = e.id AND t.status = 'completed' AND t.patch_size > 0
        AND NOT EXISTS (
            SELECT 1 FROM eval_gradings g
            WHERE g.eval_id = e.id AND g.trial_id = t.id AND g.reviewer = 'lead' AND g.finished_at IS NOT NULL
        )
  );

-- name: GetClaimedEvalGrade :one
SELECT e.grade_config, g.deadline_at
FROM eval_gradings g
JOIN evals e ON e.id = g.eval_id
JOIN runs r ON r.id = g.run_id
JOIN workers w ON w.id = r.worker_id
WHERE r.id = @run_id AND r.kind = 'eval_grade' AND r.user_id = @owner_id AND e.owner_user_id = @owner_id
  AND r.worker_id = @worker_id AND w.user_id = @owner_id
  AND w.snapshot_register_nonce = @registration_nonce
  AND w.token_hash = @worker_token_hash
  AND g.claiming_registration_nonce = w.snapshot_register_nonce
  AND r.claim_generation = 1 AND r.claim_released_at IS NULL AND r.stop_kind IS NULL
  AND r.pause_requested_at IS NULL AND r.credential_switch_requested_at IS NULL
  AND r.status IN ('claimed', 'running') AND e.status IN ('running', 'grading')
  AND g.finished_at IS NULL AND g.deadline_at > clock_timestamp();

-- name: ListEvalGradings :many
SELECT g.trial_id, g.reviewer, g.result, g.finished_at, g.cost_usd, g.usage_snapshot
FROM eval_gradings g JOIN evals e ON e.id = g.eval_id
WHERE g.eval_id = @eval_id AND e.owner_user_id = @owner_id
ORDER BY g.trial_id, g.reviewer;
