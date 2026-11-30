-- name: SeedEvalPublicationChecks :exec
-- Called while recording the confirmed draft, under the publication lock.
INSERT INTO eval_trial_checks (publication_id, app_id, check_name, state)
SELECT DISTINCT p.id, c.app_id, c.name,
    CASE WHEN p.stage = 'published' AND p.published_base_sha IS NOT NULL AND NOT p.ci_base_drift
         THEN 'pending' ELSE 'no_evidence' END
FROM eval_publications p
JOIN eval_publication_settings s ON s.eval_id = p.eval_id AND s.eval_revision = p.eval_revision
CROSS JOIN LATERAL jsonb_to_recordset(s.expected_checks) AS c(app_id bigint, name text)
WHERE p.id = @publication_id AND c.app_id > 0 AND c.name <> ''
ON CONFLICT DO NOTHING;

-- name: ScheduleEvalPublicationCI :one
UPDATE eval_publications
SET ci_deadline_at = sqlc.arg(deadline_at)::timestamptz,
    ci_next_poll_at = CASE WHEN EXISTS (
        SELECT 1 FROM eval_trial_checks c WHERE c.publication_id = @id AND c.state = 'pending'
    ) THEN LEAST(clock_timestamp(), sqlc.arg(deadline_at)::timestamptz) END
WHERE id = @id
RETURNING *;

-- name: ListDueEvalPublicationCI :many
WITH due AS (
    SELECT p.id, p.ci_next_poll_at,
           COALESCE(p.ci_deadline_at, p.review_expires_at
               - make_interval(secs => p.review_lifetime_seconds)
               + sqlc.arg(evidence_window)::interval) AS deadline
    FROM eval_publications p
    WHERE p.stage = 'published'
      AND p.id <> ALL(COALESCE(sqlc.narg(excluded)::uuid[], '{}'::uuid[]))
      -- This is a scheduling hint. Each poll still takes the owner lock.
      AND (NOT sqlc.arg(skip_busy_owners)::boolean OR NOT EXISTS (
          SELECT 1 FROM pg_catalog.pg_locks l
          WHERE l.locktype = 'advisory' AND l.granted AND l.classid = 1970955638
            AND l.objsubid = 2 AND l.database = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database())
            AND l.objid::bigint = (hashtext(p.owner_user_id::text)::bigint & 4294967295)
      ))
      AND (
          p.ci_next_poll_at <= @due_at OR (
              p.ci_next_poll_at IS NULL AND p.ci_deadline_at IS NULL AND p.review_expires_at IS NOT NULL AND EXISTS (
                  SELECT 1 FROM eval_publication_settings s
                  WHERE s.eval_id = p.eval_id AND s.eval_revision = p.eval_revision
                    AND jsonb_array_length(s.expected_checks) > 0
              )
          )
      )
),
batch AS (
    SELECT due.id, due.deadline, due.ci_next_poll_at
    FROM due
    WHERE ((due.deadline <= @due_at) = sqlc.arg(expired_only)::boolean)
    ORDER BY due.deadline, due.ci_next_poll_at NULLS FIRST, due.id
    LIMIT sqlc.arg(batch_limit)::int
)
SELECT p.* FROM batch
JOIN eval_publications p ON p.id = batch.id
ORDER BY batch.deadline, batch.ci_next_poll_at NULLS FIRST, batch.id;

-- name: DeferEvalPublicationCI :exec
UPDATE eval_publications
SET ci_next_poll_at = sqlc.arg(deferred_until)::timestamptz
WHERE id = @id AND stage = 'published' AND generation = @generation
  AND ci_deadline_at IS NOT DISTINCT FROM sqlc.narg(prior_deadline)::timestamptz
  AND ci_next_poll_at IS NOT DISTINCT FROM sqlc.narg(prior_next_poll)::timestamptz
  AND ci_poll_count = @prior_poll_count;

-- name: ListEvalPublicationChecks :many
SELECT * FROM eval_trial_checks
WHERE publication_id = $1
ORDER BY app_id, check_name;

-- name: ListEvalTrialChecksForOwner :many
SELECT c.* FROM eval_trial_checks c
JOIN eval_publications p ON p.id = c.publication_id
WHERE p.eval_id = @eval_id AND p.owner_user_id = @owner_user_id
ORDER BY p.trial_id, c.app_id, c.check_name;

-- name: RecordEvalPublicationCIPoll :exec
UPDATE eval_publications
SET ci_last_polled_at = @polled_at,
    ci_next_poll_at = sqlc.narg(next_poll_at),
    ci_poll_count = ci_poll_count + 1,
    ci_base_drift = ci_base_drift OR sqlc.arg(base_drift)::boolean
WHERE id = @id;

-- name: RecordEvalTrialCheck :exec
UPDATE eval_trial_checks
SET state = @state,
    check_run_id = sqlc.narg(check_run_id),
    observed_at = @observed_at,
    observed_pr_id = sqlc.narg(observed_pr_id),
    observed_pr_number = sqlc.narg(observed_pr_number),
    observed_source_repository_id = sqlc.narg(observed_source_repository_id),
    observed_target_repository_id = sqlc.narg(observed_target_repository_id),
    observed_source_ref = sqlc.narg(observed_source_ref),
    observed_target_ref = sqlc.narg(observed_target_ref),
    observed_head_sha = sqlc.narg(observed_head_sha),
    observed_base_sha = sqlc.narg(observed_base_sha)
WHERE publication_id = @publication_id AND app_id = @app_id AND check_name = @check_name;

-- name: InvalidateEvalPublicationCI :one
UPDATE eval_publications
SET ci_base_drift = ci_base_drift OR sqlc.arg(base_drift)::boolean
    OR COALESCE(reason = 'publication_base_drift', false)
WHERE id = @id AND generation = @generation
RETURNING ci_base_drift;

-- name: SettleEvalPublicationChecks :exec
UPDATE eval_trial_checks
SET state = 'no_evidence', check_run_id = NULL
WHERE publication_id = @publication_id
  AND (state = 'pending' OR sqlc.arg(invalidate)::boolean);
