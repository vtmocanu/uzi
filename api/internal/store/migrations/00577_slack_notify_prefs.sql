-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #4849 M1: per-owner Slack notification preferences by event class.
-- The migration number is a draft: it is renumbered above the live head at landing.
--
-- The two ALTERs come first and the CREATE last, so the lock order is the same on every path.
--
--   notifications.slack_suppressed_reason  set only when a durable Slack DM was settled without
--                                          posting because of the owner's preference (e.g.
--                                          'preference'); NULL on every row that was posted or
--                                          settled for any other reason.
--   slack_run_messages.park_suppressed_at  the park episode (the run's status_since) whose timed
--                                          limit_wait thread reply was suppressed by a Card-only
--                                          preference; written only together with limit_paused_at
--                                          and park_kind, so a later delivery of the same park
--                                          episode does not post that pause reply late.
ALTER TABLE notifications ADD COLUMN slack_suppressed_reason text;
ALTER TABLE slack_run_messages ADD COLUMN park_suppressed_at timestamptz;

-- No row = the defaults (every class pings), which is today's behaviour. decision, attention and
-- account have no column: they always post. The automation CHECK already admits 'digest_only' so
-- #4850 needs no constraint rewrite, but the API refuses it until #4850 ships.
CREATE TABLE slack_notify_prefs (
    user_id    uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    outcome    text NOT NULL DEFAULT 'ping'
        CONSTRAINT slack_notify_prefs_outcome_check CHECK (outcome IN ('ping', 'card_only')),
    progress   text NOT NULL DEFAULT 'ping'
        CONSTRAINT slack_notify_prefs_progress_check CHECK (progress IN ('ping', 'card_only')),
    health     text NOT NULL DEFAULT 'ping'
        CONSTRAINT slack_notify_prefs_health_check CHECK (health IN ('ping', 'card_only')),
    automation text NOT NULL DEFAULT 'ping'
        CONSTRAINT slack_notify_prefs_automation_check CHECK (automation IN ('ping', 'off', 'digest_only')),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS slack_notify_prefs;
ALTER TABLE slack_run_messages DROP COLUMN IF EXISTS park_suppressed_at;
ALTER TABLE notifications DROP COLUMN IF EXISTS slack_suppressed_reason;
