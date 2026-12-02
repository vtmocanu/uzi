-- Durable marker for the terminal fan-out of a server-side plan reject (#4868).
--
-- A server-side reject_plan commits the run to failed, then (after COMMIT) broadcasts,
-- notifies, enqueues a judge and settles the scope audit row. When the COMMIT reply was
-- lost the caller saw an error and the fan-out never ran. RejectRunServerSide now inserts
-- one row here in the same statement as the terminal write, so a replay can find every
-- committed reject whose fan-out did not complete. The row is deleted once the broadcast
-- was claimed and the judge decision is definitive.
--
-- Roll the app back before Down: Down refuses while any unreplayed marker remains.

-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE server_side_reject_fanouts (
    run_id uuid PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    broadcast_claimed_at timestamptz,
    attempts int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp() + interval '30 seconds'
);

CREATE INDEX server_side_reject_fanouts_due_idx
    ON server_side_reject_fanouts (next_attempt_at, created_at);

-- +goose Down
SET LOCAL lock_timeout = '5s';

LOCK TABLE server_side_reject_fanouts IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM server_side_reject_fanouts) THEN
        RAISE EXCEPTION 'refusing to roll back 00587: unreplayed server-side reject fan-outs remain';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE server_side_reject_fanouts;
