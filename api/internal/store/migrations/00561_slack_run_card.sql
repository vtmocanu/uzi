-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #4845 M2: the live run card's render and delivery bookkeeping on the run's Slack anchor.
-- The migration number is a draft: it is renumbered above the live head at landing.
--
--   card_fingerprint         digest of the last rendered card content; NULL = never rendered.
--   card_seq                 last rendered run-message seq (no DB guard).
--   card_rendered_status     the composite `status|health` the card last showed.
--   card_checked_at          when the card was last compared against the run (render or no-op check).
--   card_final_at            when the card reached its final (terminal) form; NULL = still live.
--   delivery_invalidated_at  set when the owner's verified DM is no longer the anchor's, until the
--                            swap; every per-run write is fenced on it NULL until the anchor is
--                            swapped to a fresh root.
--   gate_close_pending       a gate-card close was decided but not yet delivered; cleared by the
--                            close itself or by a fresh gate anchor.
-- All additive and nullable (gate_close_pending defaults false), so older code keeps working.
ALTER TABLE slack_run_messages
    ADD COLUMN card_fingerprint        text,
    ADD COLUMN card_seq                bigint,
    ADD COLUMN card_rendered_status    text,
    ADD COLUMN card_checked_at         timestamptz,
    ADD COLUMN card_final_at           timestamptz,
    ADD COLUMN delivery_invalidated_at timestamptz,
    ADD COLUMN gate_close_pending      boolean NOT NULL DEFAULT false;

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE slack_run_messages
    DROP COLUMN IF EXISTS gate_close_pending,
    DROP COLUMN IF EXISTS delivery_invalidated_at,
    DROP COLUMN IF EXISTS card_final_at,
    DROP COLUMN IF EXISTS card_checked_at,
    DROP COLUMN IF EXISTS card_rendered_status,
    DROP COLUMN IF EXISTS card_seq,
    DROP COLUMN IF EXISTS card_fingerprint;
