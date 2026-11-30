-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Issue #4868: durable proof that a server-side plan reject committed and that its terminal
-- fan-out (scope settle, failed broadcast, notify, judge enqueue, checkpoint settle) is not yet
-- complete. RejectRunServerSide inserts the row in the same statement as the reject, so the
-- proof and the terminal write are one atomic commit; the fan-out then replays from the row
-- after a lost COMMIT reply or an API crash. The migration number is a draft: it is renumbered
-- above the live head at landing.
--
--   run_id        the rejected run; the row is removed with it.
--   created_at    when the reject committed (API clock).
--   leased_at     when a runner last leased the row; NULL = never leased. A lease is retried
--                 after an exponential backoff, so a crashed runner never wedges the row.
--   attempts      lease count; doubles as the ownership token fencing the runner's writes.
--   broadcast_at  when the one live failed broadcast was claimed (at most once, never retried).
--
-- A row means the effects are still owed; the runner deletes it once they all completed.
CREATE TABLE run_reject_fanouts (
    run_id       uuid PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    created_at   timestamptz NOT NULL,
    leased_at    timestamptz,
    attempts     integer NOT NULL DEFAULT 0,
    broadcast_at timestamptz
);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TABLE run_reject_fanouts;
