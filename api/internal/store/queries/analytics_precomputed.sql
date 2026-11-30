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
-- section's own failure status and publish revision (analytics_precomputed_section_state; no row, or a
-- count-0 row, means failure 0 and NULL; no row means revision 0),
-- in one statement. The state row gates it so a missing state row is still reported.
SELECT
    (SELECT count(*) FROM analytics_precomputed_docs d
      WHERE d.section = sqlc.arg('section')::text AND d.variant_key = ANY(sqlc.arg('keys')::text[]))::bigint AS present,
    (SELECT min(d.generated_at) FROM analytics_precomputed_docs d
      WHERE d.section = sqlc.arg('section')::text AND d.variant_key = ANY(sqlc.arg('keys')::text[]))::timestamptz AS oldest_generated_at,
    COALESCE((SELECT f.failure_count FROM analytics_precomputed_section_state f
      WHERE f.section = sqlc.arg('section')::text), 0)::int AS failure_count,
    (SELECT f.last_failure_at FROM analytics_precomputed_section_state f
      WHERE f.section = sqlc.arg('section')::text)::timestamptz AS last_failure_at,
    COALESCE((SELECT f.publish_revision FROM analytics_precomputed_section_state f
      WHERE f.section = sqlc.arg('section')::text), 0)::bigint AS publish_revision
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

-- name: RecordAnalyticsPrecomputeFailure :one
-- Counts one failed build on the section's own row, fenced by the publish revision the attempt
-- read (issue #4865). The state row is only read (EXISTS), never written, so a failure record does
-- not conflict with a deleter's state row update. state_present = false means the state row is
-- missing. recorded reports whether a row was written.
--
-- expected_revision selects one of three arms:
--   NULL      unfenced upsert (callers that hold no lock and read no revision).
--   0         the row was absent (or at revision 0) when read: insert, or update only while the row
--             is still at revision 0.
--   nonzero   update-only, and only while the row's publish_revision still equals it. An absent row
--             is never inserted (absent means revision 0, which is not the expected one).
-- The arms are MUTUALLY EXCLUSIVE and that is load-bearing: both are data-modifying CTEs on the same
-- table, and if both acted on one row PostgreSQL would raise "ON CONFLICT DO UPDATE command cannot
-- affect row a second time".
--
-- The statement MUST run under READ COMMITTED: when it waits behind a concurrent publish's row lock,
-- READ COMMITTED re-checks the WHERE against the newest committed version and skips. Under REPEATABLE
-- READ the same race raises SQLSTATE 40001 instead. The Go wrapper pins READ COMMITTED.
-- recorded is EXISTS (... UNION ALL ...) so sqlc generates a plain bool.
WITH upd AS (
    UPDATE analytics_precomputed_section_state f
    SET failure_count = f.failure_count + 1, last_failure_at = sqlc.arg('at')::timestamptz
    WHERE f.section = sqlc.arg('section')::text
      AND sqlc.narg('expected_revision')::bigint <> 0
      AND f.publish_revision = sqlc.narg('expected_revision')::bigint
      AND EXISTS (SELECT 1 FROM analytics_precomputed_state WHERE id)
    RETURNING 1),
ins AS (
    INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at)
    SELECT sqlc.arg('section')::text, 1, sqlc.arg('at')::timestamptz
    WHERE EXISTS (SELECT 1 FROM analytics_precomputed_state WHERE id)
      AND (sqlc.narg('expected_revision')::bigint IS NULL OR sqlc.narg('expected_revision')::bigint = 0)
    ON CONFLICT (section) DO UPDATE
    SET failure_count = analytics_precomputed_section_state.failure_count + 1,
        last_failure_at = EXCLUDED.last_failure_at
    WHERE sqlc.narg('expected_revision')::bigint IS NULL
       OR analytics_precomputed_section_state.publish_revision = 0
    RETURNING 1)
SELECT EXISTS (SELECT 1 FROM analytics_precomputed_state WHERE id) AS state_present,
       EXISTS (SELECT 1 FROM upd UNION ALL SELECT 1 FROM ins) AS recorded;

-- name: AdvanceAnalyticsPrecomputeSectionRevision :exec
-- A publish's last statement: advances the section's publish revision and clears its failure state in
-- place (count 0, NULL), instead of deleting the row, so a stale failure write can be fenced.
INSERT INTO analytics_precomputed_section_state (section, failure_count, last_failure_at, publish_revision)
VALUES ($1, 0, NULL, 1)
ON CONFLICT (section) DO UPDATE
SET publish_revision = analytics_precomputed_section_state.publish_revision + 1,
    failure_count = 0, last_failure_at = NULL;
