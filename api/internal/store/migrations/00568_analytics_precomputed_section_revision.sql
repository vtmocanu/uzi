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
-- publish by a replica running this code (or a users/repos invalidation after it, which leaves the
-- section row alone) cannot be followed by a stale failure count. An older replica's publish does
-- not advance the revision correctly; see ACCEPTED ROLLOUT RISK below.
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
-- ACCEPTED ROLLOUT RISK. #4860 is in no release tag, so a fleet can roll to this change from either
-- kind of old replica, and neither advances publish_revision correctly:
--   (A) A released version (rc.31 or earlier) publishes only Spend and never reads or writes this
--       table. Its Spend publish does not advance publish_revision, so a new replica's attempt that
--       spans an old Spend publish still matches its fence and can write a stale Spend failure. Its
--       publish also never clears a new replica's Spend failure row; that needs a successful
--       publish by a new replica, which may come after the last old replica is gone.
--   (B) A build containing #4860 but not this change deletes the section row on every publish, for
--       all five sections. That can erase a nonzero revision, so a revision can be reset and
--       reused, and a new replica's attempt can match it and write a stale failure. Such a build
--       reads its backoff from this same row, so it backs off on that stale failure too.
-- In both cases the impact is the same as the bug being fixed: a stale row delays rebuilds of that
-- section (new replicas' own, and under (B) the old replicas' too), bounded by backoff (capped at
-- 1 hour from the last failure). The risk ends once every
-- old publisher has stopped and every attempt that spans the roll has finished. A Down followed by
-- a re-Up (rollback and re-roll) likewise resets surviving rows to revision 0, the same class.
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
