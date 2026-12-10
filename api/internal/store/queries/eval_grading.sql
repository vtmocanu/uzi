-- name: NextEvalGrade :one
WITH expected AS (
    SELECT 'lead'::text AS reviewer, 1 AS priority
    UNION ALL SELECT 'cross'::text, 2
)
SELECT t.id, t.patch, expected.reviewer
FROM eval_trials t
JOIN eval_candidates c ON c.id = t.candidate_id
JOIN evals e ON e.id = t.eval_id
CROSS JOIN expected
WHERE t.eval_id = @eval_id AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
  AND t.patch_size > 0
  AND (expected.reviewer = 'lead' OR e.grade_config ? 'cross_reviewer')
  AND NOT EXISTS (
      SELECT 1 FROM eval_gradings g WHERE g.eval_id = t.eval_id
      AND (g.mode = 'single' AND g.trial_id = t.id AND g.reviewer = expected.reviewer OR g.run_id IS NOT NULL AND g.finished_at IS NULL)
  )
ORDER BY t.ordinal, c.label, expected.priority
LIMIT 1;

-- name: RecordSkippedEvalGrade :exec
INSERT INTO eval_gradings (eval_id, trial_id, reviewer, result, finished_at)
VALUES (@eval_id, @trial_id, @reviewer, @result, clock_timestamp());

-- name: AdmitLeadEvalGrade :one
-- The caller holds the eval lock and checks the activation gate, spend, and
-- frozen credentials before entering this query. Any binding must commit with
-- the new run.
WITH pair AS (
    SELECT * FROM eval_expected_preferences p
    WHERE p.eval_id = @eval_id AND p.x_trial_id = @trial_id::uuid
      AND p.ordinal = sqlc.narg(pair_ordinal)::integer
      AND p.comparison_order = sqlc.narg(pair_order)::integer
      AND p.reviewer = sqlc.narg(reviewer)::text
), grade_run AS (
    INSERT INTO runs (
        user_id, repo_id, kind, issue_title, issue_description, report_only, harness, model, effort, auto_approve, wait_on_limit,
        model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev
    )
    SELECT e.owner_user_id, e.repo_id, 'eval_grade', 'Eval grade', '', true, @harness, @model, @effort, false, false,
        sqlc.narg(provider_id)::uuid, sqlc.narg(provider_revision)::int,
        CASE WHEN sqlc.narg(provider_id)::uuid IS NOT NULL THEN sqlc.narg(provider_key_mode)::text END,
        sqlc.narg(provider_key_secret_id)::uuid, sqlc.narg(provider_key_rev)::bigint
    FROM evals e JOIN eval_trials t ON t.eval_id = e.id
    WHERE e.id = @eval_id AND t.id = @trial_id::uuid AND e.status IN ('running', 'grading')
      AND e.confirmed_at IS NOT NULL AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
      AND (sqlc.narg(reviewer)::text IS DISTINCT FROM 'cross' OR e.grade_config ? 'cross_reviewer')
      AND (sqlc.narg(pair_order)::integer IS NULL OR (e.status = 'grading' AND EXISTS (
          SELECT 1 FROM pair JOIN eval_trials y ON y.id = pair.y_trial_id AND y.eval_id = e.id
          WHERE y.status = 'completed' AND y.usage_finalized_at IS NOT NULL
      )))
    RETURNING id
), ledger AS (
    INSERT INTO eval_gradings (eval_id, trial_id, reviewer, run_id, deadline_at, mode, comparison_order)
    SELECT @eval_id, @trial_id::uuid, COALESCE(sqlc.narg(reviewer)::text, 'lead'), id, clock_timestamp() + interval '15 minutes',
           CASE WHEN sqlc.narg(pair_order)::integer IS NULL THEN 'single' ELSE 'pairwise' END,
           COALESCE(sqlc.narg(pair_order)::integer, 0)
    FROM grade_run
    RETURNING run_id
), preference AS (
    INSERT INTO eval_preferences (eval_id, ordinal, reviewer, comparison_order, x_trial_id, y_trial_id, run_id)
    SELECT pair.eval_id, pair.ordinal, pair.reviewer, pair.comparison_order, pair.x_trial_id, pair.y_trial_id, ledger.run_id
    FROM pair CROSS JOIN ledger
)
SELECT run_id FROM ledger;

-- name: FinishEvalAfterGrades :exec
UPDATE evals e
SET status = 'completed', finished_at = clock_timestamp()
WHERE e.id = @eval_id AND e.status = 'grading'
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id
        AND (t.status = 'running' OR (t.status = 'not_started' AND t.failure_reason IS NULL)
             OR (t.run_id IS NOT NULL AND t.usage_finalized_at IS NULL))
  )
  AND (e.holdout_version IS NULL OR NOT EXISTS (
      SELECT 1 FROM eval_trials t
      WHERE t.eval_id = e.id AND t.status = 'completed'
        AND NOT EXISTS (SELECT 1 FROM eval_trial_holdout_outcomes o WHERE o.eval_id = e.id AND o.trial_id = t.id)
  ))
  AND NOT EXISTS (
      SELECT 1 FROM eval_gradings g WHERE g.eval_id = e.id AND g.finished_at IS NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM eval_expected_preferences expected
      LEFT JOIN eval_preferences p USING (eval_id, ordinal, reviewer, comparison_order)
      LEFT JOIN eval_gradings g ON g.run_id = p.run_id AND g.mode = 'pairwise'
      WHERE expected.eval_id = e.id AND p.skip_reason IS NULL AND g.finished_at IS NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials t
      CROSS JOIN (VALUES ('lead'::text), ('cross'::text)) AS expected(reviewer)
      WHERE t.eval_id = e.id AND e.grade_config IS NOT NULL AND t.status = 'completed' AND t.patch_size > 0
        AND (expected.reviewer = 'lead' OR e.grade_config ? 'cross_reviewer')
        AND NOT EXISTS (
            SELECT 1 FROM eval_gradings g
            WHERE g.eval_id = e.id AND g.mode = 'single' AND g.trial_id = t.id AND g.reviewer = expected.reviewer AND g.finished_at IS NOT NULL
        )
  );

-- name: GetClaimedEvalGrade :one
SELECT (CASE WHEN g.reviewer = 'cross' THEN e.grade_config -> 'cross_binding'
             ELSE e.grade_config END)::jsonb AS grade_config, g.deadline_at, g.mode,
       COALESCE(CASE WHEN g.reviewer = 'cross' THEN e.grade_config ->> 'cross_endpoint'
                     ELSE e.grade_config ->> 'endpoint' END, '')::text AS endpoint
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
  AND g.finished_at IS NULL AND g.deadline_at > clock_timestamp()
  AND fn_eval_grade_run_protocol_admits(w.protocol_capabilities, r.harness, r.model_provider_key_mode IS NOT NULL, r.model_provider_key_mode, r.id)
  AND (r.model_provider_id IS NULL OR (
      CASE WHEN g.reviewer = 'cross' THEN e.grade_config -> 'cross_reviewer' ->> 'provider'
           ELSE e.grade_config -> 'lead_reviewer' ->> 'provider' END = r.model_provider_id::text
      AND CASE WHEN g.reviewer = 'cross' THEN e.grade_config ->> 'cross_provider_revision'
               ELSE e.grade_config ->> 'lead_provider_revision' END = r.model_provider_revision::text
  ));

-- name: ListEvalGradings :many
SELECT g.trial_id, g.reviewer, g.result, g.finished_at, g.cost_usd, g.usage_snapshot
FROM eval_gradings g JOIN evals e ON e.id = g.eval_id
WHERE g.eval_id = @eval_id AND e.owner_user_id = @owner_id AND g.mode = 'single'
ORDER BY g.trial_id, CASE g.reviewer WHEN 'lead' THEN 1 ELSE 2 END;

-- name: ListEvalGradeIdentities :many
-- Each identity is read through its owner-scoped eval and the actual run's frozen provider revision.
SELECT g.trial_id, g.reviewer,
       c.harness AS trial_harness, (c.provider_id IS NOT NULL)::boolean AS trial_provider_bound,
       lc.requested_model AS trial_requested_model, lc.observed_model AS trial_observed_model,
       tp.base_url AS trial_provider_url, tp.model_map AS trial_provider_models,
       COALESCE(gr.harness, '')::text AS grade_harness,
       (gr.model_provider_id IS NOT NULL)::boolean AS grade_provider_bound,
       gr.model AS grade_requested_model, g.resolved_model AS grade_observed_model,
       gp.base_url AS grade_provider_url, gp.model_map AS grade_provider_models
FROM eval_gradings g
JOIN evals e ON e.id = g.eval_id
JOIN eval_trials t ON t.eval_id = e.id AND t.id = g.trial_id
JOIN eval_candidates c ON c.eval_id = e.id AND c.id = t.candidate_id
LEFT JOIN runs tr ON tr.id = t.run_id
LEFT JOIN runs gr ON gr.id = g.run_id
LEFT JOIN LATERAL (
    SELECT requested_model, observed_model
    FROM run_lead_configs
    WHERE run_id = tr.id AND claim_generation = tr.claim_generation AND phase = 'implement'
    ORDER BY seq DESC LIMIT 1
) lc ON true
LEFT JOIN model_provider_revisions tp ON tp.provider_id = tr.model_provider_id AND tp.revision = tr.model_provider_revision
LEFT JOIN model_provider_revisions gp ON gp.provider_id = gr.model_provider_id AND gp.revision = gr.model_provider_revision
WHERE e.id = @eval_id AND e.owner_user_id = @owner_id AND g.mode = 'single';

-- name: NextEvalPreference :one
SELECT p.ordinal::integer AS ordinal, p.reviewer, p.comparison_order, x.id AS x_trial_id, x.patch AS x_patch, y.patch AS y_patch,
       CASE
           WHEN x.id IS NULL OR y.id IS NULL THEN 'missing_trial'
           WHEN x.status <> 'completed' OR y.status <> 'completed'
             OR COALESCE(x.patch_size, 0) = 0 OR COALESCE(y.patch_size, 0) = 0 THEN 'trial_failed'
           WHEN EXISTS (
               SELECT 1 FROM eval_gradings g WHERE g.eval_id = e.id AND g.mode = 'single'
                 AND g.trial_id IN (x.id, y.id)
                 AND COALESCE(g.result ->> 'verdict', '') NOT IN ('pass', 'fail')
           ) THEN 'trial_ungraded'
           WHEN prior.skip_reason = 'artifact_mismatch' OR prior_grade.result ->> 'reason' = 'artifact_mismatch'
             OR x.patch IS NULL OR y.patch IS NULL OR x.tree_sha IS NULL OR y.tree_sha IS NULL THEN 'artifact_mismatch'
           ELSE ''
       END::text AS skip_reason
FROM eval_expected_preferences p
JOIN evals e ON e.id = p.eval_id
LEFT JOIN eval_trials x ON x.id = p.x_trial_id
LEFT JOIN eval_trials y ON y.id = p.y_trial_id
LEFT JOIN eval_preferences saved ON saved.eval_id = p.eval_id AND saved.ordinal = p.ordinal
    AND saved.reviewer = p.reviewer AND saved.comparison_order = p.comparison_order
LEFT JOIN eval_preferences prior ON p.comparison_order = 2 AND prior.eval_id = p.eval_id
    AND prior.ordinal = p.ordinal AND prior.reviewer = p.reviewer AND prior.comparison_order = 1
LEFT JOIN eval_gradings prior_grade ON prior_grade.run_id = prior.run_id
WHERE p.eval_id = @eval_id AND e.status = 'grading' AND saved.eval_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id
        AND (t.status = 'running' OR (t.status = 'not_started' AND t.failure_reason IS NULL)
             OR (t.run_id IS NOT NULL AND t.usage_finalized_at IS NULL))
  )
  AND NOT EXISTS (
      SELECT 1 FROM eval_gradings g WHERE g.eval_id = e.id AND g.finished_at IS NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials t
      CROSS JOIN (VALUES ('lead'::text), ('cross'::text)) AS expected(reviewer)
      WHERE t.eval_id = e.id AND t.status = 'completed' AND t.patch_size > 0
        AND (expected.reviewer = 'lead' OR e.grade_config ? 'cross_reviewer')
        AND NOT EXISTS (
            SELECT 1 FROM eval_gradings g WHERE g.eval_id = e.id AND g.trial_id = t.id
              AND g.mode = 'single' AND g.reviewer = expected.reviewer AND g.finished_at IS NOT NULL
        )
  )
ORDER BY p.ordinal, CASE p.reviewer WHEN 'lead' THEN 1 ELSE 2 END, p.comparison_order
LIMIT 1;

-- name: RecordSkippedEvalPreference :exec
INSERT INTO eval_preferences (eval_id, ordinal, reviewer, comparison_order, x_trial_id, y_trial_id, skip_reason)
SELECT p.eval_id, p.ordinal, p.reviewer, p.comparison_order, p.x_trial_id, p.y_trial_id, @skip_reason
FROM eval_expected_preferences p
WHERE p.eval_id = @eval_id AND p.ordinal = @ordinal::integer AND p.reviewer = @reviewer AND p.comparison_order = @comparison_order;

-- name: ListEvalPreferences :many
SELECT p.ordinal::integer AS ordinal, p.reviewer, p.comparison_order, x.id AS x_trial_id, y.id AS y_trial_id, saved.run_id, saved.skip_reason,
       g.result, g.cost_usd, g.usage_snapshot
FROM eval_expected_preferences p
JOIN evals e ON e.id = p.eval_id
LEFT JOIN eval_preferences saved ON saved.eval_id = p.eval_id AND saved.ordinal = p.ordinal
    AND saved.reviewer = p.reviewer AND saved.comparison_order = p.comparison_order
LEFT JOIN eval_trials x ON x.id = p.x_trial_id
LEFT JOIN eval_trials y ON y.id = p.y_trial_id
LEFT JOIN eval_gradings g ON g.run_id = saved.run_id
WHERE p.eval_id = @eval_id AND e.owner_user_id = @owner_id
ORDER BY p.ordinal, CASE p.reviewer WHEN 'lead' THEN 1 ELSE 2 END, p.comparison_order;
