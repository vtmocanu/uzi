-- name: GetEvalHoldoutAdmission :one
SELECT version, base_sha,
       COALESCE(has_bundle, false)::boolean AS has_bundle,
       COALESCE(image_allowed, false)::boolean AS image_allowed,
       COALESCE(verification_attempt_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS verification_attempt_id
FROM eval_holdout_admission WHERE eval_id = $1;

-- name: ConfirmEvalWithHoldout :one
UPDATE evals SET status = 'running', confirmed_at = now(),
    holdout_version = @holdout_version, holdout_verification_attempt_id = @holdout_verification_attempt_id
WHERE id = @id AND owner_user_id = @owner_user_id AND revision = @revision AND status = 'draft'
RETURNING *;

-- name: NextTrialHoldout :one
SELECT t.id, t.artifact_receipt_id, t.artifact_digest, t.tree_sha, t.patch_sha256,
       (t.patch IS NOT NULL AND t.artifacts_purged_at IS NULL)::boolean AS has_artifact
FROM eval_trials t JOIN eval_candidates c ON c.eval_id = t.eval_id AND c.id = t.candidate_id
WHERE t.eval_id = @eval_id AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM eval_trial_holdout_outcomes o WHERE o.eval_id = t.eval_id AND o.trial_id = t.id
  )
ORDER BY t.ordinal, c.label
LIMIT 1;

-- name: InsertTrialHoldoutOutcome :execrows
INSERT INTO eval_trial_holdout_outcomes (eval_id, trial_id, attempt_id, verdict, reason, elapsed_ms)
SELECT t.eval_id, t.id, sqlc.narg(attempt_id)::uuid, @verdict, sqlc.narg(reason)::text, @elapsed_ms
FROM eval_trials t JOIN evals e ON e.id = t.eval_id
WHERE t.eval_id = @eval_id AND t.id = @trial_id AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
  AND e.holdout_version IS NOT NULL AND e.status IN ('running', 'grading')
  AND (sqlc.narg(attempt_id)::uuid IS NULL OR EXISTS (
      SELECT 1 FROM eval_holdout_attempts a
      WHERE a.id = sqlc.narg(attempt_id)::uuid AND a.eval_id = t.eval_id AND a.trial_id = t.id
  ))
ON CONFLICT (eval_id, trial_id) DO NOTHING;

-- name: RecordStoppedTrialHoldouts :exec
INSERT INTO eval_trial_holdout_outcomes (eval_id, trial_id, attempt_id, verdict, reason, elapsed_ms)
SELECT t.eval_id, t.id, a.id, 'ungradable', @reason, 0
FROM eval_trials t JOIN evals e ON e.id = t.eval_id
LEFT JOIN LATERAL (
    SELECT id FROM eval_holdout_attempts
    WHERE eval_id = t.eval_id AND trial_id = t.id
    ORDER BY created_at DESC, id DESC
    LIMIT 1
) a ON true
WHERE t.eval_id = @eval_id AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
  AND e.holdout_version IS NOT NULL
ON CONFLICT (eval_id, trial_id) DO NOTHING;
