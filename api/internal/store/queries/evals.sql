-- name: LockEvalOwner :exec
-- Take inside the transaction that checks owner capacity or prunes owner retention.
SELECT pg_advisory_xact_lock(1970955638, hashtext(sqlc.arg(owner_user_id)::uuid::text));

-- name: CountNonTerminalEvalsForOwner :one
SELECT count(*) FROM evals
WHERE owner_user_id = $1 AND status IN ('draft', 'running', 'grading');

-- name: CreateEval :one
INSERT INTO evals (
    owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
    issue_digest, base_sha, max_trials, trial_wall_seconds, spend_threshold_usd,
    admission_summary
)
SELECT @owner_user_id, rp.id, @idempotency_key, @issue_iid, @issue_title, @issue_body,
       @issue_digest, @base_sha, @max_trials, @trial_wall_seconds, sqlc.narg(spend_threshold_usd),
       @admission_summary
FROM repos rp JOIN forge_connections fc ON fc.id = rp.connection_id
WHERE rp.id = @repo_id AND fc.user_id = @owner_user_id
ON CONFLICT (owner_user_id, idempotency_key) DO NOTHING
RETURNING *;

-- name: GetEvalByIdempotencyKey :one
SELECT * FROM evals WHERE owner_user_id = $1 AND idempotency_key = $2;

-- name: GetEvalForOwner :one
SELECT * FROM evals WHERE id = $1 AND owner_user_id = $2;

-- name: LockEvalForOwner :one
SELECT * FROM evals WHERE id = $1 AND owner_user_id = $2 FOR UPDATE;

-- name: ConfirmEval :one
UPDATE evals SET status = 'running', confirmed_at = now()
WHERE id = $1 AND owner_user_id = $2 AND revision = $3 AND status = 'draft'
RETURNING *;

-- name: DeleteEvalForOwner :execrows
DELETE FROM evals WHERE id = $1 AND owner_user_id = $2
  AND status IN ('draft', 'completed', 'cancelled', 'failed');

-- name: CreateEvalCandidate :one
INSERT INTO eval_candidates (
    eval_id, label, harness, model, effort, trials, provider_id, provider_revision,
    provider_key_mode, provider_key_secret_id, provider_key_rev,
    vendor_secret_id, vendor_auth_mode, vendor_enablement_rev
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING *;

-- name: ListEvalCandidates :many
SELECT * FROM eval_candidates WHERE eval_id = $1 ORDER BY label;

-- name: CreateEvalTrial :one
INSERT INTO eval_trials (eval_id, candidate_id, ordinal, base_sha)
SELECT c.eval_id, c.id, @ordinal::int, e.base_sha
FROM eval_candidates c JOIN evals e ON e.id = c.eval_id
WHERE c.id = @candidate_id AND @ordinal::int BETWEEN 1 AND c.trials
RETURNING *;

-- name: AdmitEvalTrial :one
-- Hold the eval row lock, owner's shared secret-mutation lock and frozen provider
-- share lock in the caller's admission transaction. For a vendor candidate,
-- bind its frozen alias to the new run before committing. Check spend there too.
WITH next_trial AS (
    SELECT t.id, e.owner_user_id, e.repo_id, e.issue_title, e.issue_body, e.trial_wall_seconds,
           c.harness, c.model, c.effort, c.provider_id, c.provider_revision, c.provider_key_mode,
           c.provider_key_secret_id, c.provider_key_rev
    FROM eval_trials t
    JOIN evals e ON e.id = t.eval_id
    JOIN eval_candidates c ON c.id = t.candidate_id
    WHERE t.id = @trial_id AND e.owner_user_id = @owner_user_id
      AND t.status = 'not_started' AND t.failure_reason IS NULL AND t.run_id IS NULL AND e.status = 'running'
      AND NOT EXISTS (
          SELECT 1 FROM eval_trials prev
          WHERE prev.eval_id = e.id AND prev.id <> t.id
            AND (prev.status = 'running' OR (prev.run_id IS NOT NULL AND prev.usage_finalized_at IS NULL))
      )
      AND (c.provider_id IS NULL OR EXISTS (
          SELECT 1
          FROM model_providers p
          JOIN model_provider_revisions r
            ON r.provider_id = p.id AND r.revision = c.provider_revision
          JOIN user_secrets k ON k.id = c.provider_key_secret_id
          WHERE p.id = c.provider_id AND p.engine = c.harness AND p.retired_at IS NULL
            AND (p.owner_user_id = e.owner_user_id OR (p.owner_user_id IS NULL AND p.credential_mode = 'per_user_key'))
            AND c.provider_key_mode = 'user_key'
            AND k.user_id = e.owner_user_id AND k.provider_id = p.id
            AND k.kind = CASE c.harness WHEN 'claude' THEN 'anthropic_compatible_key' WHEN 'codex' THEN 'openai_compatible_key' END
            AND k.disabled_at IS NULL AND k.enablement_rev = c.provider_key_rev
      ))
    FOR UPDATE OF t
), new_run AS (
    INSERT INTO runs (
        user_id, repo_id, kind, issue_title, issue_description, report_only, auto_approve,
        wait_on_limit, harness, model, effort, budget_wall_seconds, model_provider_id,
        model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev
    )
    SELECT owner_user_id, repo_id, 'eval_trial', issue_title, issue_body, true, true, true,
           harness, model, effort, trial_wall_seconds, provider_id, provider_revision,
           provider_key_mode, provider_key_secret_id, provider_key_rev
    FROM next_trial
    RETURNING id
)
UPDATE eval_trials SET run_id = new_run.id, status = 'running'
FROM new_run WHERE eval_trials.id = @trial_id
RETURNING eval_trials.*;

-- name: GetEvalTrialByRun :one
SELECT * FROM eval_trials WHERE run_id = $1;

-- name: GetEvalCandidateByRunForOwner :one
SELECT c.* FROM eval_candidates c
JOIN eval_trials t ON t.eval_id = c.eval_id AND t.candidate_id = c.id
JOIN evals e ON e.id = t.eval_id
WHERE t.run_id = @run_id AND e.owner_user_id = @owner_user_id;

-- name: LockEvalTrialByRun :one
SELECT * FROM eval_trials WHERE run_id = $1 FOR UPDATE;

-- name: StampEvalTrialDeadline :one
-- Stamp at first claim so cache preparation and limit waits use the same wall deadline.
UPDATE eval_trials t SET wall_deadline_at = COALESCE(t.wall_deadline_at,
    r.claimed_at + make_interval(secs => e.trial_wall_seconds))
FROM runs r, evals e
WHERE t.run_id = r.id AND e.id = t.eval_id AND t.run_id = $1
  AND t.status = 'running' AND r.claimed_at IS NOT NULL
RETURNING t.wall_deadline_at;
