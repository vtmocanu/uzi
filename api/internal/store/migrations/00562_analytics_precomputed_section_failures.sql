-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Issue #4837: failure state per section for the stored analytics documents (00559).
-- Purely additive: one new table. Before this, the failure count lived on the single shared
-- analytics_precomputed_state row, so one section's failures backed off every section.
--
-- A section's row exists only while it has recorded failures (failure_count > 0). A publish
-- deletes its section's row in its own transaction, as the last statement before COMMIT.
--
-- LOCK ORDER. Publisher: state row (guarded UPDATE) -> docs rows -> section-failure row. A failure
-- record touches only the section-failure row and only reads the state row (no row lock), so it never
-- waits on a deleter. It may wait on a publisher's uncommitted delete of its own section row, and a
-- publisher's reset may wait for one in-flight failure-record statement on that row; neither can
-- deadlock, because the failure record takes no other lock. The 00559 trigger never touches this
-- table.
--
-- Since new replicas' failure records no longer write the state row, the remaining causes of SQLSTATE
-- 40001 for a REPEATABLE READ or SERIALIZABLE users/repos deleter at COMMIT are a publish, another
-- users/repos delete or a TRUNCATE, and (only during a mixed-version roll) an old replica's failure
-- record, each committed on the state row after the deleter's snapshot. It fails closed; nothing is
-- left behind. During a roll, old replicas back off only on the shared state-row failure_count, which
-- new replicas no longer increment, so old replicas do not back off on a new replica's failures:
-- extra build attempts during the roll, never wrong data.
--
-- MIXED-VERSION ROLL, Spend only. New replicas clear the old shared backoff columns only on a
-- Spend publish, since old replicas publish only Spend. Old replicas never read or write this
-- table and their publish resets only the shared state-row columns, so a new replica's spend row
-- can survive an old replica's publish. An old replica's successful Spend publish still restores a pending response or
-- replaces a stale document (serving reads the document, and the scheduler checks freshness before
-- any backoff). Clearing the leftover row needs a successful publish by a NEW replica, which may
-- come after the last old replica is gone. Until then the row only delays new replicas' own
-- rebuilds of Spend, by its backoff, capped at 1 h from last_failure_at.
CREATE TABLE analytics_precomputed_section_state (
    section         text        PRIMARY KEY CHECK (section <> ''),
    failure_count   int         NOT NULL CHECK (failure_count > 0),
    last_failure_at timestamptz NOT NULL
);

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- Only after a code rollback: the previous code never reads this table.
DROP TABLE analytics_precomputed_section_state;
