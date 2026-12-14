-- name: LockEvalOwner :exec
-- Take inside the transaction that checks owner capacity or prunes owner retention.
SELECT pg_advisory_xact_lock(1970955638, hashtext(sqlc.arg(owner_user_id)::uuid::text));

-- name: CountNonTerminalEvalsForOwner :one
SELECT count(*) FROM evals
WHERE owner_user_id = $1 AND status IN ('draft', 'running', 'grading');

-- name: CountInProgressEvalsForOwner :one
-- The Evals nav badge count (#5139): running/grading only. Drafts are excluded (the
-- owner just created them; counting them would blur "in progress"), unlike
-- CountNonTerminalEvalsForOwner, which is the admission capacity check. Owner-leading
-- indexes (the owner/idempotency unique index, evals_owner_created_idx) are available
-- to the planner; the plan it picks depends on table size and statistics.
SELECT count(*) FROM evals
WHERE owner_user_id = $1 AND status IN ('running', 'grading');

-- name: CreateEval :one
INSERT INTO evals (
    owner_user_id, repo_id, idempotency_key, issue_iid, issue_title, issue_body,
    issue_digest, base_sha, max_trials, trial_wall_seconds, spend_threshold_usd,
    admission_summary, trial_settings, paired
)
SELECT @owner_user_id, rp.id, @idempotency_key, @issue_iid, @issue_title, @issue_body,
       @issue_digest, @base_sha, @max_trials, @trial_wall_seconds, sqlc.narg(spend_threshold_usd),
       @admission_summary, sqlc.narg(trial_settings), @paired::boolean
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
DELETE FROM evals WHERE evals.id = $1 AND evals.owner_user_id = $2
  AND evals.status IN ('draft', 'completed', 'cancelled', 'failed')
  AND (NOT evals.paired OR NOT EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = evals.id AND t.status = 'running'));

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
-- For an operator_key candidate this statement checks only the definition and
-- the frozen revision: the caller must hold the definition FOR SHARE and must
-- have checked the custody identity, key generation and grant in this same
-- transaction (validateFrozenCredential).
-- For a paired eval the caller must have selected the round with
-- NextPendingEvalRound in the same transaction while holding the eval row FOR
-- UPDATE; the running-gate trigger's eval-row UPDATE serializes every writer
-- against that lock, so a same-ordinal running peer seen here was admitted
-- earlier in this transaction.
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
            AND NOT (e.paired AND prev.ordinal = t.ordinal AND prev.candidate_id <> t.candidate_id)
            AND (prev.status = 'running' OR (prev.run_id IS NOT NULL AND (
                prev.usage_finalized_at IS NULL OR EXISTS (
                    SELECT 1 FROM runs r WHERE r.id = prev.run_id
                      AND r.status NOT IN ('completed', 'failed', 'cancelled')
                )
            )))
      )
      -- Dispatch on the frozen mode with CASE, which evaluates only the selected branch, so the
      -- user_secrets lookup never runs for an operator_key candidate (an AND/OR may be reordered).
      AND (c.provider_id IS NULL OR CASE c.provider_key_mode
          WHEN 'user_key' THEN EXISTS (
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
          )
          WHEN 'operator_key' THEN EXISTS (
              SELECT 1
              FROM model_providers p
              JOIN model_provider_revisions r
                ON r.provider_id = p.id AND r.revision = c.provider_revision
              WHERE p.id = c.provider_id AND p.engine = c.harness AND p.retired_at IS NULL
                AND p.owner_user_id IS NULL AND p.credential_mode = 'operator_key'
          )
          ELSE false
      END)
    FOR UPDATE OF t
), new_run AS (
    INSERT INTO runs (
        user_id, repo_id, kind, issue_title, issue_description, report_only, auto_approve,
        wait_on_limit, harness, model, effort, budget_wall_seconds, budget_max_iterations, model_provider_id,
        model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev
    )
    SELECT owner_user_id, repo_id, 'eval_trial', issue_title, issue_body, true, true, true,
           harness, COALESCE(sqlc.narg(effective_model)::text,model), effort, trial_wall_seconds, sqlc.narg(budget_max_iterations)::int, provider_id, provider_revision,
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
UPDATE eval_trials t
SET wall_deadline_at = COALESCE(t.wall_deadline_at, r.claimed_at + make_interval(secs => e.trial_wall_seconds + x.total)),
    wall_extension_seconds = CASE WHEN t.wall_deadline_at IS NULL THEN x.total ELSE t.wall_extension_seconds END
FROM runs r, evals e,
     LATERAL (SELECT COALESCE(sum(w.seconds), 0)::int AS total FROM eval_wall_extensions w WHERE w.eval_id = e.id) x
WHERE t.run_id = r.id AND e.id = t.eval_id AND t.run_id = $1
  AND t.status = 'running' AND r.claimed_at IS NOT NULL
RETURNING t.wall_deadline_at;

-- name: NextPendingEvalTrial :one
-- Alternate candidates at each ordinal. Hold the parent lock before this read.
SELECT t.* FROM eval_trials t
JOIN eval_candidates c ON c.id = t.candidate_id AND c.eval_id = t.eval_id
WHERE t.eval_id = $1 AND t.status = 'not_started' AND t.failure_reason IS NULL AND t.run_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials prev WHERE prev.eval_id = t.eval_id
        AND (prev.status = 'running' OR (prev.run_id IS NOT NULL AND (
                prev.usage_finalized_at IS NULL OR EXISTS (
                    SELECT 1 FROM runs r WHERE r.id = prev.run_id
                      AND r.status NOT IN ('completed', 'failed', 'cancelled')
                )
            )))
  )
ORDER BY t.ordinal, c.label LIMIT 1;

-- name: NextPendingEvalRound :many
-- Paired admission: every pending trial at the lowest pending ordinal (one per candidate). Hold the parent lock before this read. Same strict gate as NextPendingEvalTrial, with no same-round exemption.
SELECT t.* FROM eval_trials t
JOIN eval_candidates c ON c.id = t.candidate_id AND c.eval_id = t.eval_id
WHERE t.eval_id = $1 AND t.status = 'not_started' AND t.failure_reason IS NULL AND t.run_id IS NULL
  AND t.ordinal = (
      SELECT min(p.ordinal) FROM eval_trials p
      WHERE p.eval_id = t.eval_id AND p.status = 'not_started' AND p.failure_reason IS NULL AND p.run_id IS NULL
  )
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials prev WHERE prev.eval_id = t.eval_id
        AND (prev.status = 'running' OR (prev.run_id IS NOT NULL AND (
                prev.usage_finalized_at IS NULL OR EXISTS (
                    SELECT 1 FROM runs r WHERE r.id = prev.run_id
                      AND r.status NOT IN ('completed', 'failed', 'cancelled')
                )
            )))
  )
ORDER BY c.label;

-- name: EvalSpendThresholdReached :one
SELECT (e.spend_threshold_usd IS NOT NULL AND
    COALESCE((SELECT sum(t.cost_usd) FROM eval_trials t
              WHERE t.eval_id = e.id AND t.usage_finalized_at IS NOT NULL), 0)
    + COALESCE((SELECT sum(g.cost_usd) FROM eval_gradings g
                WHERE g.eval_id = e.id AND g.finished_at IS NOT NULL), 0) >= e.spend_threshold_usd)::boolean
FROM evals e WHERE e.id = $1;

-- name: StopEvalAdmission :exec
-- Hold the parent lock. A claimed trial, if any, must settle in this transaction.
WITH stopped AS (
    UPDATE evals SET status = @status, failure_reason = sqlc.narg(eval_reason), finished_at = clock_timestamp()
    WHERE evals.id = @eval_id AND evals.status = 'running'
    RETURNING id, holdout_version
), revoked_holdouts AS (
    UPDATE eval_holdout_attempts a SET state = 'revoked'
    FROM stopped s
    WHERE a.eval_id = s.id AND s.holdout_version IS NOT NULL AND @status = 'failed'
      AND a.state IN ('pending', 'active')
), stopped_holdouts AS (
    INSERT INTO eval_trial_holdout_outcomes (eval_id, trial_id, attempt_id, verdict, reason, elapsed_ms)
    SELECT t.eval_id, t.id, a.id, 'ungradable', 'setup_failed', 0
    FROM eval_trials t JOIN stopped s ON s.id = t.eval_id
    LEFT JOIN LATERAL (
        SELECT id FROM eval_holdout_attempts
        WHERE eval_id = t.eval_id AND trial_id = t.id
        ORDER BY created_at DESC, id DESC
        LIMIT 1
    ) a ON true
    WHERE s.holdout_version IS NOT NULL AND @status = 'failed'
      AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
    ON CONFLICT (eval_id, trial_id) DO NOTHING
)
UPDATE eval_trials SET failure_reason = @trial_reason
WHERE eval_id IN (SELECT id FROM stopped) AND status = 'not_started' AND failure_reason IS NULL;

-- name: EstimateEvalCandidateCost :one
SELECT avg(sample.cost_usd)::numeric AS estimated_cost
FROM (
    SELECT u.cost_usd
    FROM runs r JOIN run_usage_totals u ON u.run_id = r.id
    WHERE r.user_id = @owner_user_id AND r.repo_id = @repo_id
      AND r.harness = @harness AND r.model IS NOT DISTINCT FROM sqlc.narg(model)::text
      AND r.model_provider_id IS NOT DISTINCT FROM sqlc.narg(provider_id)::uuid
      AND r.model_provider_revision IS NOT DISTINCT FROM sqlc.narg(provider_revision)::int
      AND (sqlc.narg(effort)::text IS NULL OR r.effort = sqlc.narg(effort)::text)
      AND r.kind IN ('issue', 'eval_trial') AND r.status = 'completed'
      AND r.finished_at >= now() - interval '30 days'
      AND u.cost_status = 'metered' AND u.cost_usd IS NOT NULL
    ORDER BY r.finished_at DESC, r.id DESC LIMIT 10
) sample;

-- name: GetEvalRepoSettings :one
SELECT r.repo_skills_enabled, r.repo_claudemd_enabled, r.repo_devbox_opt_in
FROM repos r JOIN forge_connections fc ON fc.id = r.connection_id
WHERE r.id = @repo_id AND fc.user_id = @owner_user_id;

-- name: GetEvalTrialSettingsForRun :one
SELECT e.max_trials, e.trial_wall_seconds, e.trial_settings, c.label
FROM evals e JOIN eval_trials t ON t.eval_id = e.id
JOIN eval_candidates c ON c.id = t.candidate_id AND c.eval_id = e.id
WHERE t.run_id = @run_id AND e.owner_user_id = @owner_user_id AND e.status = 'running';

-- name: ListEvalSkillAllocations :many
-- Bound the draft snapshot before transferring user-owned skill bodies to the API.
WITH chosen AS MATERIALIZED (
    SELECT at.name AS template_name, s.id AS skill_id, s.name AS skill_name, s.scope,
           octet_length(s.body) + octet_length(s.description) AS body_bytes
    FROM agent_skill_allocations a
    JOIN agent_templates at ON at.id = a.template_id
    JOIN skills s ON s.id = a.skill_id
    WHERE (a.user_id IS NULL AND s.scope IN ('builtin', 'global'))
       OR (a.user_id = @user_id AND (s.scope IN ('builtin', 'global') OR (s.scope = 'user' AND s.user_id = @user_id)))
    ORDER BY at.name, s.name, s.id
    LIMIT 257
), quota AS (
    SELECT (count(*) <= 256 AND COALESCE(sum(body_bytes), 0) <= 2097152)::boolean AS within_limit
    FROM chosen
)
SELECT chosen.template_name, chosen.skill_id, chosen.skill_name, chosen.scope,
       CASE WHEN quota.within_limit THEN s.description ELSE '' END::text AS description,
       CASE WHEN quota.within_limit THEN s.body ELSE '' END::text AS body,
       quota.within_limit
FROM chosen CROSS JOIN quota JOIN skills s ON s.id = chosen.skill_id
ORDER BY chosen.template_name, chosen.skill_name, chosen.skill_id;

-- name: GetEvalTemplateSnapshot :one
-- Apply the same allocation and shared-name precedence as ListClaimAgentTemplates.
-- Bound the serialized template payload before sending it to the API.
WITH chosen AS MATERIALIZED (
    SELECT t.id FROM agent_templates t
    LEFT JOIN agent_template_allocations uo ON uo.template_id=t.id AND uo.user_id=sqlc.arg(user_id)
    LEFT JOIN agent_template_allocations g ON g.template_id=t.id AND g.user_id IS NULL
    WHERE (t.scope IN ('builtin','global') OR (t.scope='user' AND t.user_id=sqlc.arg(user_id)))
      AND CASE WHEN uo.template_id IS NOT NULL THEN uo.enabled ELSE COALESCE(g.enabled,false) END
      AND NOT (t.scope='user' AND EXISTS (SELECT 1 FROM agent_templates s WHERE s.scope<>'user' AND s.name=t.name))
    ORDER BY t.name LIMIT 65
), templates AS MATERIALIZED (
    SELECT t.name, to_jsonb(t) || jsonb_build_object('tools', encode(convert_to(t.tools::text, 'UTF8'), 'base64')) AS payload
    FROM chosen c JOIN agent_templates t ON t.id=c.id
), quota AS (
    SELECT (count(*) <= 64 AND COALESCE(sum(octet_length(payload::text) + 2),0) <= 2097152)::boolean AS within_limit
    FROM templates
)
SELECT within_limit,
       (CASE WHEN within_limit THEN
           (SELECT COALESCE(jsonb_agg(payload ORDER BY name),'[]'::jsonb) FROM templates)
        ELSE '[]'::jsonb END)::jsonb AS payload
FROM quota;

-- name: ListEvalComparisonMetadata :many
-- Explicit IDs and discovery use different owner-scoped access paths. Hash
-- only the two candidate configurations and frozen reviewer settings per eval.
WITH parents AS NOT MATERIALIZED (
    SELECT id, repo_id, issue_iid, issue_digest, base_sha, created_at, status, trial_settings, grade_config
    FROM evals source_eval
    WHERE source_eval.owner_user_id = @owner_id AND source_eval.id = ANY(sqlc.narg(ids)::uuid[])
    UNION ALL
    SELECT id, repo_id, issue_iid, issue_digest, base_sha, created_at, status, trial_settings, grade_config
    FROM evals source_eval
    WHERE source_eval.owner_user_id = @owner_id AND sqlc.narg(fingerprint_filter)::text IS NOT NULL
    OFFSET 0
)
SELECT p.id, p.repo_id, p.issue_iid, p.issue_digest, p.base_sha, p.created_at, p.status,
       COALESCE(c.candidates, '[]'::jsonb)::jsonb AS candidates,
       COALESCE(identity.fingerprint, '')::text AS fingerprint,
       ((jsonb_typeof(p.grade_config -> 'cross_reviewer') = 'object') IS TRUE)::boolean AS cross_enabled,
       CASE
           WHEN c.candidate_count <> 2 THEN 'requires_two_candidates'
           WHEN c.valid_count <> 2 THEN 'frozen_candidate_unavailable'
           WHEN c.first_hash = c.last_hash THEN 'identical_candidates'
           WHEN grading.hash IS NULL THEN 'grading_unavailable'
           ELSE ''
       END::text AS exclusion
FROM parents p
CROSS JOIN LATERAL (
    SELECT count(*) AS candidate_count, count(v.hash) AS valid_count,
           min(v.hash COLLATE "C") AS first_hash, max(v.hash COLLATE "C") AS last_hash,
           jsonb_agg(jsonb_build_object('id', ec.id, 'label', ec.label, 'fingerprint', v.hash)) AS candidates
    FROM eval_candidates ec
    CROSS JOIN LATERAL (
        SELECT p.trial_settings -> 'candidates' -> ec.label AS cfg
    ) f
    CROSS JOIN LATERAL (
        SELECT CASE
            WHEN jsonb_typeof(f.cfg -> 'harness') = 'string'
             AND (f.cfg ->> 'harness') = ec.harness
             AND jsonb_typeof(f.cfg -> 'model') = 'string'
             AND (f.cfg ->> 'model') NOT IN ('', 'inherit')
             AND jsonb_typeof(f.cfg -> 'effort') IN ('string', 'null')
            THEN encode(sha256(convert_to(jsonb_build_array(
                f.cfg -> 'harness', ec.provider_id, ec.provider_revision,
                f.cfg -> 'model', f.cfg -> 'effort',
                CASE WHEN ec.provider_id IS NULL THEN ec.vendor_auth_mode END
            )::text, 'UTF8')), 'hex') END AS hash
    ) v
    WHERE ec.eval_id = p.id
) c
CROSS JOIN LATERAL (
    SELECT CASE
        WHEN jsonb_typeof(p.grade_config -> 'lead_reviewer') = 'object'
         AND jsonb_typeof(p.grade_config -> 'rubric_version') = 'number'
        THEN encode(sha256(convert_to(jsonb_build_array(
            p.grade_config -> 'lead_reviewer', p.grade_config -> 'lead_provider_revision', p.grade_config -> 'endpoint',
            p.grade_config -> 'cross_reviewer', p.grade_config -> 'cross_provider_revision', p.grade_config -> 'cross_endpoint',
            p.grade_config -> 'rubric_version'
        )::text, 'UTF8')), 'hex') END AS hash
) grading
CROSS JOIN LATERAL (
    SELECT CASE WHEN c.candidate_count = 2 AND c.valid_count = 2
                     AND c.first_hash <> c.last_hash AND grading.hash IS NOT NULL
        THEN encode(sha256(convert_to(jsonb_build_array(c.first_hash, c.last_hash, grading.hash)::text, 'UTF8')), 'hex')
        END AS fingerprint
) identity
WHERE sqlc.narg(fingerprint_filter)::text IS NULL OR identity.fingerprint = sqlc.narg(fingerprint_filter)::text
LIMIT 51;

-- name: ListEvalComparisonTrials :many
-- Extract only verdicts and the six numeric criteria. Retained patch_size is
-- sufficient for the report's denominator rule after artifact pruning.
SELECT t.eval_id, t.id, t.candidate_id, t.status, t.patch_size,
       t.failure_reason,
       t.active_ms, t.cost_status, t.cost_usd,
       COALESCE(l.result ->> 'verdict', '')::text AS lead_verdict,
       COALESCE(x.result ->> 'verdict', '')::text AS cross_verdict,
       jsonb_build_array(
           l.result #> '{criteria,solves_issue,score}',
           l.result #> '{criteria,acceptance_criteria,score}',
           l.result #> '{criteria,correctness,score}',
           l.result #> '{criteria,tests,score}',
           l.result #> '{criteria,scope_discipline,score}',
           l.result #> '{criteria,maintainability,score}'
       )::jsonb AS lead_scores
FROM eval_trials t
JOIN evals e ON e.id = t.eval_id
LEFT JOIN eval_gradings l ON l.eval_id = t.eval_id AND l.trial_id = t.id
    AND l.mode = 'single' AND l.reviewer = 'lead'
LEFT JOIN eval_gradings x ON x.eval_id = t.eval_id AND x.trial_id = t.id
    AND x.mode = 'single' AND x.reviewer = 'cross'
WHERE e.owner_user_id = @owner_id AND e.id = ANY(@ids::uuid[])
ORDER BY t.eval_id, t.id;

-- name: ReleaseUndeliveredEvalTrialClaim :execrows
-- Issue #4900: give an eval trial claim whose finish could not take the operator definition fence back to
-- the queue, so a reclaim at the next generation delivers it. The caller holds the worker, the eval locks
-- and the run row. status, status_since and updated_at move; worker_id and claim_generation are kept (the
-- reclaim takes the next generation; ClaimRun's affinity clause pins the queued run to that worker while it
-- is live, and another reclaim-capable worker takes it only once that worker's row is gone, it is stale and
-- not draining, or the affinity ceiling passes, subject to the Codex claim-provenance fence) and
-- claim_released_at, released_worker_* and hold_reason stay unset (the claim was never delivered, so
-- nothing is released or held). The claim's Codex capability is revoked and health returns to ok exactly as
-- RequeueClaimAssemblyExact does. Self-fenced to the exact never-started, unreleased, unstopped claim at the
-- caller's Codex claim epoch. An eval_trial never has a run_fresh_resumes row; the literal is the registry's
-- guard for a writer of these columns.
UPDATE runs SET status = 'queued', status_since = now(), updated_at = now(),
    health = 'ok', health_reason = NULL, health_since = NULL,
    codex_cap_hash = NULL, codex_claim_epoch = runs.codex_claim_epoch + 1
WHERE runs.id = @id AND runs.kind = 'eval_trial' AND runs.status = 'claimed'
  AND runs.claim_generation = @claim_generation AND runs.worker_id = @worker_id
  AND runs.first_started_at IS NULL AND runs.claim_released_at IS NULL AND runs.stop_kind IS NULL
  AND runs.codex_claim_epoch = @expected_epoch
  AND NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.run_id = runs.id AND frt.state IN ('pending', 'claimed'));
