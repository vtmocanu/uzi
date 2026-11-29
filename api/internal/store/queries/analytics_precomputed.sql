-- name: GetAnalyticsPrecomputedDoc :one
-- One stored document by (section, variant_key): a single-statement read, so it sees one
-- complete published generation (issue #4771).
SELECT document, generated_at
FROM analytics_precomputed_docs
WHERE section = $1 AND variant_key = $2;

-- name: ListAnalyticsPrecomputedDocs :many
-- The whole active set of a section in ONE statement, so it is one complete generation.
SELECT variant_key, document, generated_at, invalidation
FROM analytics_precomputed_docs
WHERE section = $1
ORDER BY variant_key;

-- name: AnalyticsPrecomputeStatus :one
-- Present-key count and oldest generated_at among the requested keys of a section, plus the
-- section's own failure status (analytics_precomputed_section_state; no row means 0 and NULL),
-- in one statement. The state row gates it so a missing state row is still reported.
SELECT
    (SELECT count(*) FROM analytics_precomputed_docs d
      WHERE d.section = sqlc.arg('section')::text AND d.variant_key = ANY(sqlc.arg('keys')::text[]))::bigint AS present,
    (SELECT min(d.generated_at) FROM analytics_precomputed_docs d
      WHERE d.section = sqlc.arg('section')::text AND d.variant_key = ANY(sqlc.arg('keys')::text[]))::timestamptz AS oldest_generated_at,
    COALESCE((SELECT f.failure_count FROM analytics_precomputed_section_state f
      WHERE f.section = sqlc.arg('section')::text), 0)::int AS failure_count,
    (SELECT f.last_failure_at FROM analytics_precomputed_section_state f
      WHERE f.section = sqlc.arg('section')::text)::timestamptz AS last_failure_at
FROM analytics_precomputed_state s
WHERE s.id;

-- name: ReadAnalyticsPrecomputeCounter :one
SELECT invalidation FROM analytics_precomputed_state WHERE id;

-- name: GuardAnalyticsPrecomputePublish :execrows
-- The publish guard: succeeds only while no users or repos delete committed since the counter
-- was read. The UPDATE takes the state row lock a deleting commit also needs.
-- The legacy failure columns are Spend-only during a mixed-version roll.
UPDATE analytics_precomputed_state
SET publications = publications + 1,
    failure_count = CASE WHEN sqlc.arg('section')::text = 'spend' THEN 0 ELSE failure_count END,
    last_failure_at = CASE WHEN sqlc.arg('section')::text = 'spend' THEN NULL ELSE last_failure_at END
WHERE id AND invalidation = sqlc.arg('invalidation');

-- name: DeleteAnalyticsPrecomputedSection :exec
DELETE FROM analytics_precomputed_docs WHERE section = $1;

-- name: InsertAnalyticsPrecomputedDoc :exec
INSERT INTO analytics_precomputed_docs (section, variant_key, generated_at, invalidation, document)
VALUES ($1, $2, $3, $4, $5);

-- name: RecordAnalyticsPrecomputeFailure :execrows
-- Counts one failed build on the section's own row. The state row is only read (EXISTS), never
-- written, so a failure record does not conflict with a deleter's state row update. Zero rows
-- means the state row is missing.
INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at)
SELECT sqlc.arg('section')::text, 1, sqlc.arg('at')::timestamptz
WHERE EXISTS (SELECT 1 FROM analytics_precomputed_state WHERE id)
ON CONFLICT (section) DO UPDATE
SET failure_count = analytics_precomputed_section_state.failure_count + 1,
    last_failure_at = EXCLUDED.last_failure_at;

-- name: ResetAnalyticsPrecomputeSectionFailures :exec
DELETE FROM analytics_precomputed_section_state WHERE section = $1;
