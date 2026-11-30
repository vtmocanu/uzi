-- name: GetEvalPublicationPolicy :one
-- Revision zero represents the default before a policy is configured.
SELECT COALESCE(p.revision, 0)::bigint AS revision,
       COALESCE(p.draft_pr_enabled, true)::boolean AS draft_pr_enabled,
       COALESCE(p.expected_checks, '[]'::jsonb)::jsonb AS expected_checks
FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
LEFT JOIN eval_publication_policies p ON p.repo_id = r.id AND p.owner_user_id = c.user_id
WHERE r.id = @repo_id AND c.user_id = @owner_user_id;

-- name: SetEvalPublicationPolicy :one
-- Compare and swap. A missing row accepts only expected revision zero.
INSERT INTO eval_publication_policies (owner_user_id, repo_id, revision, draft_pr_enabled, expected_checks)
SELECT c.user_id, r.id, sqlc.arg(expected_revision)::bigint + 1, @draft_pr_enabled,
       COALESCE(sqlc.narg(expected_checks)::jsonb, '[]'::jsonb)
FROM repos r JOIN forge_connections c ON c.id = r.connection_id
WHERE r.id = @repo_id AND c.user_id = @owner_user_id
  AND (sqlc.arg(expected_revision)::bigint = 0 OR EXISTS (
      SELECT 1 FROM eval_publication_policies p
      WHERE p.owner_user_id = c.user_id AND p.repo_id = r.id
        AND p.revision = sqlc.arg(expected_revision)::bigint
  ))
ON CONFLICT (owner_user_id, repo_id) DO UPDATE
SET revision = EXCLUDED.revision, draft_pr_enabled = EXCLUDED.draft_pr_enabled,
    expected_checks = COALESCE(sqlc.narg(expected_checks)::jsonb, eval_publication_policies.expected_checks)
WHERE eval_publication_policies.revision = sqlc.arg(expected_revision)::bigint
RETURNING *;

-- name: FreezeEvalPublicationSettings :one
-- Hold the parent eval lock. The caller resolves capability and mode before
-- calling this draft-only query and must recheck policy revision on confirmation.
INSERT INTO eval_publication_settings (
    eval_id, eval_revision, policy_revision, connection_id, forge_origin, forge_project_id,
    target_ref, expected_checks, repository_visibility
)
SELECT e.id, e.revision, COALESCE(p.revision, 0), c.id,
       canonical_forge_api_origin(c.forge_type, r.web_url), r.forge_project_id,
       @target_ref, @expected_checks, sqlc.narg(repository_visibility)
FROM evals e
JOIN repos r ON r.id = e.repo_id
JOIN forge_connections c ON c.id = r.connection_id AND c.user_id = e.owner_user_id
LEFT JOIN eval_publication_policies p ON p.repo_id = r.id AND p.owner_user_id = c.user_id
WHERE e.id = @eval_id AND e.owner_user_id = @owner_user_id AND e.revision = @eval_revision
  AND e.status = 'draft' AND e.confirmed_at IS NULL
  AND r.enabled AND c.forge_type = 'github' AND c.last_verified_at IS NOT NULL
  AND canonical_forge_api_origin(c.forge_type, r.web_url) IS NOT NULL
  AND COALESCE(p.revision, 0) = sqlc.arg(policy_revision)::bigint
ON CONFLICT (eval_id) DO UPDATE
SET eval_revision = EXCLUDED.eval_revision, policy_revision = EXCLUDED.policy_revision,
    connection_id = EXCLUDED.connection_id, forge_origin = EXCLUDED.forge_origin,
    forge_project_id = EXCLUDED.forge_project_id, target_ref = EXCLUDED.target_ref,
    expected_checks = EXCLUDED.expected_checks, repository_visibility = EXCLUDED.repository_visibility
WHERE eval_publication_settings.eval_revision < EXCLUDED.eval_revision
RETURNING *;

-- name: GetEvalPublicationSettings :one
SELECT s.* FROM eval_publication_settings s
JOIN evals e ON e.id = s.eval_id AND e.revision = s.eval_revision
WHERE e.id = @eval_id AND e.owner_user_id = @owner_user_id;

-- name: StampEvalTrialPublicationScan :execrows
-- Call only after a clean scan of the artifact with the supplied digest.
UPDATE eval_trials SET publication_scan_digest = artifact_digest, publication_scanned_at = now()
WHERE id = @trial_id AND artifact_digest = @artifact_digest AND status = 'completed'
  AND neutral_pack IS NOT NULL AND artifacts_purged_at IS NULL AND publication_scanned_at IS NULL;

-- name: ListReadyEvalPublicationTrials :many
-- Match the unfinished-trial predicate in evalsvc's finishEval. Grading has
-- its own lifecycle and does not gate publication after the trials settle.
SELECT t.*
FROM eval_trials t
JOIN evals e ON e.id = t.eval_id
JOIN eval_publication_settings s ON s.eval_id = e.id AND s.eval_revision = e.revision
WHERE e.id = @eval_id AND e.owner_user_id = @owner_user_id
  AND e.confirmed_at IS NOT NULL AND e.status NOT IN ('draft', 'cancelled') AND s.cancelled_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials other WHERE other.eval_id = e.id
        AND (other.status = 'running' OR (other.status = 'not_started' AND other.failure_reason IS NULL)
             OR (other.run_id IS NOT NULL AND other.usage_finalized_at IS NULL))
  )
  AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
  AND t.artifact_receipt_id IS NOT NULL AND t.artifacts_purged_at IS NULL
  AND t.patch IS NOT NULL AND octet_length(t.neutral_pack) > 0
  AND t.head_sha IS NOT NULL AND t.tree_sha IS NOT NULL AND t.base_sha = e.base_sha
  AND t.publication_scanned_at IS NOT NULL AND t.publication_scan_digest = t.artifact_digest
ORDER BY t.id;

-- name: HasUnscannedEvalPublicationTrials :one
-- Called for a settled batch. Report artifacts excluded only by the scan gate.
SELECT EXISTS (
    SELECT 1
    FROM eval_trials t JOIN evals e ON e.id = t.eval_id
    WHERE e.id = @eval_id
      AND t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
      AND t.artifact_receipt_id IS NOT NULL AND t.artifacts_purged_at IS NULL
      AND t.patch IS NOT NULL AND octet_length(t.neutral_pack) > 0
      AND t.head_sha IS NOT NULL AND t.tree_sha IS NOT NULL AND t.base_sha = e.base_sha
      AND (t.publication_scanned_at IS NULL OR (t.publication_scan_digest = t.artifact_digest) IS NOT TRUE)
)::boolean;

-- name: LockEvalPublicationRepository :exec
-- Call in its own statement in the READ COMMITTED reservation transaction,
-- after locking the eval. Capacity must be read from a subsequent snapshot.
-- Repo UUIDs differ across owners, so use canonical origin and forge project ID.
SELECT pg_advisory_xact_lock(1970955639, hashtext(s.forge_origin || '/' || s.forge_project_id::text))
FROM eval_publication_settings s
JOIN evals e ON e.id = s.eval_id AND e.revision = s.eval_revision
WHERE e.id = @eval_id AND e.owner_user_id = @owner_user_id AND e.confirmed_at IS NOT NULL;

-- name: CountOccupiedEvalPublicationSlots :one
SELECT count(*)
FROM eval_publications
WHERE forge_origin = sqlc.arg(forge_origin) AND forge_project_id = sqlc.arg(forge_project_id)
  AND slot IS NOT NULL;

-- name: ReserveEvalPublicationBatch :many
-- In the same READ COMMITTED transaction, use LockEvalForOwner before
-- acquiring LockEvalPublicationRepository. Supply one manifest entry per ready trial after
-- verifying its pack. The digest ties the parsed neutral SHA to the artifact
-- read by the caller. Empty results mean no intents were inserted.
WITH target AS (
    SELECT e.id AS eval_id, e.owner_user_id, e.repo_id, s.eval_revision, s.policy_revision,
           s.connection_id, s.forge_origin, s.forge_project_id, s.target_ref, s.review_lifetime_seconds,
           e.base_sha, s.repository_visibility
    FROM evals e
    JOIN eval_publication_settings s ON s.eval_id = e.id AND s.eval_revision = e.revision
    JOIN repos r ON r.id = e.repo_id AND r.connection_id = s.connection_id
    JOIN forge_connections c ON c.id = s.connection_id AND c.user_id = e.owner_user_id
    WHERE e.id = @eval_id AND e.owner_user_id = @owner_user_id
      AND e.confirmed_at IS NOT NULL AND e.status NOT IN ('draft', 'cancelled') AND s.cancelled_at IS NULL
      AND r.enabled AND c.forge_type = 'github' AND c.last_verified_at IS NOT NULL
      AND r.forge_project_id = s.forge_project_id
      AND canonical_forge_api_origin(c.forge_type, r.web_url) = s.forge_origin
      AND NOT EXISTS (SELECT 1 FROM eval_publications p WHERE p.eval_id = e.id)
      AND NOT EXISTS (
          SELECT 1 FROM eval_trials other WHERE other.eval_id = e.id
            AND (other.status = 'running' OR (other.status = 'not_started' AND other.failure_reason IS NULL)
                 OR (other.run_id IS NOT NULL AND other.usage_finalized_at IS NULL))
      )
    FOR UPDATE OF e
), eligible AS MATERIALIZED (
    SELECT t.id, t.artifact_receipt_id, t.artifact_digest, t.base_sha, t.head_sha, t.tree_sha
    FROM target JOIN eval_trials t ON t.eval_id = target.eval_id
    WHERE t.status = 'completed' AND t.usage_finalized_at IS NOT NULL
      AND t.artifact_receipt_id IS NOT NULL AND t.artifacts_purged_at IS NULL
      AND t.patch IS NOT NULL AND octet_length(t.neutral_pack) > 0
      AND t.head_sha IS NOT NULL AND t.tree_sha IS NOT NULL AND t.base_sha = target.base_sha
      AND t.publication_scanned_at IS NOT NULL AND t.publication_scan_digest = t.artifact_digest
    FOR UPDATE OF t
), input AS (
    SELECT (m.value ->> 'trial_id')::uuid AS trial_id,
           (m.value ->> 'artifact_digest')::text AS artifact_digest,
           (m.value ->> 'neutral_sha')::text AS neutral_sha
    FROM jsonb_array_elements(sqlc.arg(verified_artifacts)::jsonb) AS m
), matched AS (
    SELECT eligible.*, input.neutral_sha, row_number() OVER (ORDER BY eligible.id) AS position
    FROM eligible JOIN input ON input.trial_id = eligible.id AND input.artifact_digest = eligible.artifact_digest
), free AS (
    SELECT slots.slot, row_number() OVER (ORDER BY slots.slot) AS position
    FROM target CROSS JOIN generate_series(1, 6) AS slots(slot)
    WHERE NOT EXISTS (
        SELECT 1 FROM eval_publications p
        WHERE p.forge_origin = target.forge_origin AND p.forge_project_id = target.forge_project_id
          AND p.slot = slots.slot
    )
)
INSERT INTO eval_publications (
    eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
    forge_origin, forge_project_id, artifact_receipt_id, artifact_digest,
    base_sha, original_head_sha, tree_sha, neutral_sha, source_ref, target_ref, review_lifetime_seconds, slot, repository_visibility
)
SELECT target.eval_id, matched.id, target.owner_user_id, target.repo_id, target.connection_id,
       target.eval_revision, target.policy_revision, target.forge_origin, target.forge_project_id,
       matched.artifact_receipt_id, matched.artifact_digest, matched.base_sha, matched.head_sha, matched.tree_sha,
       matched.neutral_sha, 'refs/heads/uzi/eval/' || target.eval_id::text || '/' || replace(gen_random_uuid()::text, '-', ''),
       target.target_ref, target.review_lifetime_seconds, free.slot, target.repository_visibility
FROM target CROSS JOIN matched JOIN free USING (position)
WHERE (SELECT count(*) FROM eligible) <= (SELECT count(*) FROM free)
  AND (SELECT count(*) FROM eligible) = (SELECT count(*) FROM input)
  AND (SELECT count(*) FROM eligible) = (SELECT count(DISTINCT id) FROM matched)
RETURNING *;

-- name: ListEvalPublicationsForOwner :many
SELECT * FROM eval_publications WHERE eval_id = @eval_id AND owner_user_id = @owner_user_id ORDER BY id;

-- name: ListDueEvalPublications :many
SELECT * FROM eval_publications
WHERE stage NOT IN ('manual_cleanup', 'released') AND next_attempt_at <= @due_at
ORDER BY next_attempt_at, id
LIMIT sqlc.arg(batch_limit)::int;

-- name: GetEvalPublicationScope :one
SELECT r.connection_id, r.forge_project_id, r.path_with_namespace, r.default_branch, r.web_url,
       r.enabled, c.forge_type, c.base_url, (c.last_verified_at IS NOT NULL)::boolean AS verified,
       COALESCE(canonical_forge_api_origin(c.forge_type, r.web_url), '')::text AS forge_origin
FROM repos r JOIN forge_connections c ON c.id = r.connection_id
WHERE r.id = @repo_id AND c.user_id = @owner_user_id
FOR SHARE OF r, c;

-- name: RefreshEvalPublicationAdmission :one
UPDATE evals SET revision = revision + 1, admission_summary = @admission_summary
WHERE id = @id AND owner_user_id = @owner_user_id AND revision = @revision AND status = 'draft'
RETURNING *;

-- name: ClearDraftEvalPublicationSettings :exec
DELETE FROM eval_publication_settings s USING evals e
WHERE s.eval_id = e.id AND e.id = @eval_id AND e.owner_user_id = @owner_user_id AND e.status = 'draft';

-- name: RevokeEvalPublicationAuthority :exec
-- Hold the owner and eval locks. Retain the last operation stage for reconciliation.
WITH cancelled AS (
    UPDATE eval_publication_settings s SET cancelled_at = clock_timestamp()
    FROM evals e
    WHERE s.eval_id = e.id AND e.id = @eval_id AND e.owner_user_id = @owner_user_id
      AND s.cancelled_at IS NULL
)
UPDATE eval_publications p SET authority_revoked_at = clock_timestamp(),
    generation = generation + 1, next_attempt_at = clock_timestamp()
WHERE p.eval_id = @eval_id AND p.owner_user_id = @owner_user_id AND slot IS NOT NULL AND authority_revoked_at IS NULL;

-- name: ListDueEvalPublicationBatches :many
SELECT e.id, e.owner_user_id
FROM eval_publication_settings s
JOIN evals e ON e.id = s.eval_id AND e.revision = s.eval_revision
WHERE s.cancelled_at IS NULL AND s.reservation_retry_at <= clock_timestamp()
  AND e.confirmed_at IS NOT NULL AND e.status NOT IN ('draft', 'cancelled')
  AND NOT EXISTS (SELECT 1 FROM eval_publications p WHERE p.eval_id = e.id)
  AND NOT EXISTS (
      SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id
        AND (t.status = 'running' OR (t.status = 'not_started' AND t.failure_reason IS NULL)
             OR (t.run_id IS NOT NULL AND t.usage_finalized_at IS NULL))
  )
ORDER BY s.reservation_retry_at, e.id
LIMIT sqlc.arg(batch_limit)::int;

-- name: SetEvalPublicationReservationResult :exec
UPDATE eval_publication_settings
SET reservation_reason = @reason, reservation_retry_at = @retry_at
WHERE eval_id = @eval_id AND eval_revision = @eval_revision;

-- name: LockEvalPublicationIntent :one
SELECT * FROM eval_publications WHERE id = @id AND generation = @generation FOR UPDATE;

-- name: GetEvalPublicationTrial :one
SELECT * FROM eval_trials
WHERE id = @id AND eval_id = @eval_id AND status = 'completed' AND artifacts_purged_at IS NULL
FOR SHARE;

-- name: AdvanceEvalPublicationIntent :one
UPDATE eval_publications
SET stage = sqlc.arg(next_stage)::text,
    generation = generation + 1,
    slot = CASE WHEN sqlc.arg(next_stage)::text = 'released' THEN NULL ELSE slot END,
    next_attempt_at = @next_attempt_at,
    reason = CASE
        WHEN sqlc.arg(base_drift)::boolean AND stage = 'draft_pending' THEN 'publication_base_drift'
        WHEN reason = 'publication_base_drift' AND sqlc.narg(reason)::text IS NULL THEN reason
        ELSE sqlc.narg(reason)::text
    END,
    pr_id = COALESCE(sqlc.narg(pr_id), pr_id),
    pr_number = COALESCE(sqlc.narg(pr_number), pr_number),
    pr_node_id = COALESCE(sqlc.narg(pr_node_id), pr_node_id),
    pr_url = COALESCE(sqlc.narg(pr_url), pr_url),
    review_expires_at = COALESCE(review_expires_at, sqlc.narg(review_expires_at)),
    ci_next_poll_at = CASE WHEN sqlc.arg(next_stage)::text = 'published' THEN ci_next_poll_at END,
    ci_base_drift = ci_base_drift OR sqlc.arg(base_drift)::boolean OR COALESCE(reason = 'publication_base_drift', false),
    guarded_target_sha = COALESCE(guarded_target_sha, sqlc.narg(guarded_target_sha)),
    -- Only the original create acknowledgment can populate the baseline.
    published_base_sha = CASE
        WHEN stage = 'draft_pending' AND pr_id IS NULL THEN
            COALESCE(published_base_sha, sqlc.narg(published_base_sha))
        ELSE published_base_sha
    END,
    cleanup_verified = cleanup_verified OR sqlc.arg(cleanup_verified)::boolean
WHERE id = @id AND generation = @generation
RETURNING *;

-- name: GetEvalPublicationForOwner :one
SELECT * FROM eval_publications WHERE id = @id AND owner_user_id = @owner_user_id;

-- name: ListHeldEvalPublicationsForConnection :many
-- The owner fence serializes these reads with reservation and effect transitions.
SELECT p.id, p.source_ref, count(*) OVER () AS total_blocking_count
FROM eval_publications p
JOIN forge_connections c ON c.id = p.connection_id AND c.user_id = p.owner_user_id
WHERE p.owner_user_id = @owner_user_id AND p.connection_id = @connection_id
  AND p.slot IS NOT NULL AND p.stage <> 'reserved'
  AND NOT (p.stage = 'cleanup_pending' AND p.reason IS NOT DISTINCT FROM 'authority_revoked_before_ref'
           AND p.authority_revoked_at IS NOT NULL)
ORDER BY p.created_at, p.id
LIMIT 50;

-- name: ListHeldEvalPublicationsForRepo :many
SELECT p.id, p.source_ref
FROM eval_publications p
JOIN repos r ON r.id = p.repo_id
JOIN forge_connections c ON c.id = r.connection_id AND c.user_id = p.owner_user_id
WHERE p.owner_user_id = @owner_user_id AND p.repo_id = @repo_id
  AND p.slot IS NOT NULL AND p.stage <> 'reserved'
  AND NOT (p.stage = 'cleanup_pending' AND p.reason IS NOT DISTINCT FROM 'authority_revoked_before_ref'
           AND p.authority_revoked_at IS NOT NULL)
ORDER BY p.id;
