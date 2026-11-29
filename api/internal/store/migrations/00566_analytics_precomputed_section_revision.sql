-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Issue #4865: a durable publish revision on each section's row, so a failure write can be fenced
-- against a publish that committed after the failing attempt read its status.
--
-- This supersedes the 00565 sentence "A section's row exists only while it has recorded failures".
-- A publish now upserts its section's row instead of deleting it: publish_revision is advanced by
-- one and failure_count returns to 0 with last_failure_at NULL. A count-0 row therefore means "no
-- recorded failures", exactly like a missing row; the status read reports 0 and NULL for both.
-- publish_revision reads 0 when the row is absent. A failure write names the revision its attempt
-- read, and the single statement writes only while the row's current revision still equals it, so a
-- publish (or a users/repos invalidation after it, which leaves the section row alone) cannot be
-- followed by a stale failure count.
--
-- Schema: add publish_revision (bigint NOT NULL DEFAULT 0, a constant default, so no table rewrite;
-- existing rows read revision 0 and keep failure_count and last_failure_at), relax the CHECK to
-- failure_count >= 0, and let last_failure_at be NULL. Down deletes the count-0 rows (they did not
-- exist before), restores the CHECK and NOT NULL, and drops the column.
--
-- LOCK ORDER is unchanged: publisher state row (guarded UPDATE), then docs rows, then the section
-- row, which is now always taken (upsert) rather than only when a failure row existed. A failure
-- write still only reads the state row and takes no other lock. The Down takes ACCESS EXCLUSIVE on
-- the section table first, so a new-code publish cannot commit a count-0 row between its DELETE and
-- the CHECK re-validation.
--
-- ACCEPTED ROLLOUT RISK. The previous release (#4860) deletes the section row on every publish, for
-- all five sections. During a mixed-version roll, an old replica's publish can erase a nonzero
-- revision. The next new publish then restarts at 1, so a revision number can be reset and reused.
-- While that lasts, a new replica's attempt can match a reset or reused revision and write a stale
-- failure. The impact is the same as the bug being fixed, bounded by backoff. It ends once every old
-- publisher has stopped and every attempt that spans the roll has finished. A Down followed by a
-- re-Up (rollback and re-roll) likewise resets surviving rows to revision 0, the same accepted class.
ALTER TABLE analytics_precomputed_section_state
    ADD COLUMN publish_revision bigint NOT NULL DEFAULT 0,
    DROP CONSTRAINT analytics_precomputed_section_state_failure_count_check,
    ADD CONSTRAINT analytics_precomputed_section_state_failure_count_check CHECK (failure_count >= 0),
    ALTER COLUMN last_failure_at DROP NOT NULL;

-- +goose Down
SET LOCAL lock_timeout = '5s';
LOCK TABLE analytics_precomputed_section_state IN ACCESS EXCLUSIVE MODE;
DELETE FROM analytics_precomputed_section_state WHERE failure_count = 0;
ALTER TABLE analytics_precomputed_section_state
    DROP CONSTRAINT analytics_precomputed_section_state_failure_count_check,
    ADD CONSTRAINT analytics_precomputed_section_state_failure_count_check CHECK (failure_count > 0),
    ALTER COLUMN last_failure_at SET NOT NULL,
    DROP COLUMN publish_revision;
