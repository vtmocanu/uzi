-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Issue #4952: the "Show run details" Slack preference. The migration number is a draft: it is
-- renumbered above the live head at landing.
--
--   slack_notify_prefs.show_run_details
--       the owner's opt-in to the detailed live run card; false (the default) keeps active live
--       cards compact. Terminal cards are unaffected.
ALTER TABLE slack_notify_prefs ADD COLUMN show_run_details boolean NOT NULL DEFAULT false;

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE slack_notify_prefs DROP COLUMN IF EXISTS show_run_details;
