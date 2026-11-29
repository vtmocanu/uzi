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
-- record touches only the section-failure row and only reads the state row, so it never waits on a
-- deleter's state row lock beyond a share lock check. The 00559 trigger never touches this table.
--
-- Failure records no longer write the state row, so a REPEATABLE READ or SERIALIZABLE users/repos
-- deleter can hit SQLSTATE 40001 at COMMIT when, after its snapshot, another transaction committed
-- on the state row: a publish, another users/repos delete or a TRUNCATE, or (only during a
-- mixed-version roll) an old replica's failure record. It fails closed; nothing is left behind.
--
-- MIXED-VERSION ROLL, Spend only. Old replicas never read or write this table and their publish
-- resets only the shared state-row columns, so a new replica's spend row can survive an old
-- replica's publish and make new replicas treat Spend as backed off. They may then serve the older
-- set longer (no delete) or leave Spend pending (503) after a user or repo delete. The eligibility
-- bound is at most the backoff, capped at 1 h from last_failure_at. Time to recover: until a later
-- pass builds and a NEW replica successfully publishes Spend, which is the only thing that clears
-- the row and may be after the last old replica is gone.
CREATE TABLE analytics_precomputed_section_state (
    section         text        PRIMARY KEY CHECK (section <> ''),
    failure_count   int         NOT NULL CHECK (failure_count > 0),
    last_failure_at timestamptz NOT NULL
);

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- Only after a code rollback: the previous code never reads this table.
DROP TABLE analytics_precomputed_section_state;
