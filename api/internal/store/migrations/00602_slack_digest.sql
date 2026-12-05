-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #4850 M2: the Slack daily digest and Digest only. The migration number is a draft: it is
-- renumbered above the live head at landing.
--
-- Rollback: rolling back to the previous binary requires running this migration's Down first (or,
-- at the least, UPDATE slack_notify_prefs SET automation = 'ping' WHERE automation = 'digest_only').
-- The older upsert proposes digest_at NULL, and the digest_only CHECK below refuses every save for
-- an owner whose automation is still digest_only. The Down also deletes every digest-route row
-- still waiting (those notices are already marked handled, so nothing older resends them): drain
-- the digest queue first, as docs/slack.md "Rolling back uzi" describes.
--
-- Lock order is the same on every path: slack_notify_prefs first, then slack_scheduled_sends.
--
--   slack_notify_prefs.digest_at
--       the owner's daily digest time, a wall-clock time in the owner's zone (NULL = no digest).
--   slack_notify_prefs.digest_set_at
--       when digest_at last CHANGED to a value (NULL while the digest is off); the scheduler
--       reads it to tell a digest the owner just enabled or moved from an established one.
--   slack_scheduled_sends.overflow_item_id
--       the id of the overflow counter row the rendered message read. The finish and the recovery
--       subtract the reported count from that exact row only, so a counter that was deleted and
--       replaced while the send was in flight is never decremented by an earlier report. NULL on a
--       claim written before this column existed (recovery resolves those by the live key).
--       No foreign key: the counter may be deleted, and the column is metadata-only.
ALTER TABLE slack_notify_prefs
    ADD COLUMN digest_at time,
    ADD COLUMN digest_set_at timestamptz;

ALTER TABLE slack_scheduled_sends
    ADD COLUMN overflow_item_id uuid;

-- The M1 API refused Digest only, but the #4849 CHECK admits it, so a hand-written row can carry
-- it. A row without a digest time would violate the pairing CHECK added below.
UPDATE slack_notify_prefs SET automation = 'ping' WHERE automation = 'digest_only';

ALTER TABLE slack_notify_prefs
    ADD CONSTRAINT slack_notify_prefs_digest_at_range_check
        CHECK (digest_at IS NULL OR (digest_at < time '24:00' AND EXTRACT(second FROM digest_at) = 0)),
    -- The pairing rule: Digest only requires a digest time (the handler maps a violation to a 400).
    ADD CONSTRAINT slack_notify_prefs_digest_only_check
        CHECK (automation <> 'digest_only' OR digest_at IS NOT NULL);

-- The scheduler's owner scan reads only owners with a digest.
CREATE INDEX slack_notify_prefs_digest_idx
    ON slack_notify_prefs (user_id)
    WHERE digest_at IS NOT NULL;

-- +goose Down
SET LOCAL lock_timeout = '5s';
UPDATE slack_notify_prefs SET automation = 'ping' WHERE automation = 'digest_only';
-- Rows held for a digest that can no longer be sent (the in-app notifications remain).
DELETE FROM slack_deferred_items WHERE route = 'digest' AND consumed_at IS NULL;
DROP INDEX IF EXISTS slack_notify_prefs_digest_idx;
ALTER TABLE slack_notify_prefs
    DROP CONSTRAINT IF EXISTS slack_notify_prefs_digest_only_check,
    DROP CONSTRAINT IF EXISTS slack_notify_prefs_digest_at_range_check,
    DROP COLUMN IF EXISTS digest_set_at,
    DROP COLUMN IF EXISTS digest_at;
ALTER TABLE slack_scheduled_sends
    DROP COLUMN IF EXISTS overflow_item_id;
