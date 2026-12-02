-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #4850 M1: Slack quiet hours. The migration number is a draft: it is renumbered above the
-- live head at landing.
--
-- Lock order is the same on every path: the two ALTERs first (users, then slack_notify_prefs), the
-- CREATEs after.
--
--   users.slack_tz / slack_tz_fetched_at / slack_tz_for_id
--       the Slack-reported IANA zone of the linked member (users.info), the time of the last fetch
--       ATTEMPT (success or failure) and the resolved id that attempt was for. The zone is trusted
--       only while slack_tz_for_id = slack_resolved_id and the link is confirmed (the read query
--       applies that fence); the three resolved-id writers NULL all three columns in the same UPDATE.
--   slack_notify_prefs.quiet_start / quiet_end / decisions_respect_quiet
--       the owner's quiet window, wall-clock times in the owner's zone (both NULL = off), and the
--       opt-in that lets decisions wait too.
ALTER TABLE users
    ADD COLUMN slack_tz text,
    ADD COLUMN slack_tz_fetched_at timestamptz,
    ADD COLUMN slack_tz_for_id text;

ALTER TABLE slack_notify_prefs
    ADD COLUMN quiet_start time,
    ADD COLUMN quiet_end time,
    ADD COLUMN decisions_respect_quiet boolean NOT NULL DEFAULT false,
    ADD CONSTRAINT slack_notify_prefs_quiet_pair_check
        CHECK ((quiet_start IS NULL) = (quiet_end IS NULL)),
    ADD CONSTRAINT slack_notify_prefs_quiet_distinct_check
        CHECK (quiet_start IS NULL OR quiet_start <> quiet_end),
    ADD CONSTRAINT slack_notify_prefs_quiet_start_range_check
        CHECK (quiet_start IS NULL OR (quiet_start < time '24:00' AND EXTRACT(second FROM quiet_start) = 0)),
    ADD CONSTRAINT slack_notify_prefs_quiet_end_range_check
        CHECK (quiet_end IS NULL OR (quiet_end < time '24:00' AND EXTRACT(second FROM quiet_end) = 0));

-- One row per scheduled Slack message slot ("While you were away" summaries, M2 daily digests).
-- The (user, kind, slot) uniqueness is the at-most-once anchor: a slot is claimed by an INSERT or
-- by re-claiming a failed_definite row below its attempt cap, never twice.
--
--   state             claimed         the claim and the row ownership committed; no Slack call started
--                     sending         the message is about to be / was handed to Slack (commits first)
--                     posted          Slack accepted it
--                     failed_definite Slack definitely did not accept it (re-claimable below 3 attempts)
--                     ambiguous       outcome unknown (never retried: a duplicate is worse than a gap)
--                     skipped_empty   nothing was left to say after the re-check
--                     skipped_late    a digest whose due time was more than 3 h ago
--   attempts          counted on claim, 0..3 (a pace refusal gives its attempt back)
--   owner_instance    the API boot id that holds the claim; every finish is fenced on it
--   claimed_at        when the claim committed (the digest data cutoff)
--   send_started_at   when claimed became sending
--   listed_decisions  the decision rows the rendered message listed (written with sending)
--   overflow_reported the overflow count the rendered message carried (written with sending)
CREATE TABLE slack_scheduled_sends (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id           uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind              text NOT NULL
        CONSTRAINT slack_scheduled_sends_kind_check CHECK (kind IN ('digest', 'quiet_flush')),
    slot              text NOT NULL,
    state             text NOT NULL
        CONSTRAINT slack_scheduled_sends_state_check CHECK (state IN (
            'claimed', 'sending', 'posted', 'failed_definite', 'ambiguous', 'skipped_empty', 'skipped_late')),
    attempts          integer NOT NULL DEFAULT 1
        CONSTRAINT slack_scheduled_sends_attempts_check CHECK (attempts BETWEEN 0 AND 3),
    owner_instance    uuid NOT NULL,
    claimed_at        timestamptz NOT NULL DEFAULT now(),
    send_started_at   timestamptz,
    listed_decisions  uuid[] NOT NULL DEFAULT '{}',
    overflow_reported integer NOT NULL DEFAULT 0
        CONSTRAINT slack_scheduled_sends_overflow_reported_check CHECK (overflow_reported >= 0),
    sent_at           timestamptz,
    CONSTRAINT slack_scheduled_sends_slot_key UNIQUE (user_id, kind, slot)
);

-- Recovery looks only at in-flight claims; the partial index keeps that scan on the few live rows.
CREATE INDEX slack_scheduled_sends_inflight_idx
    ON slack_scheduled_sends ((COALESCE(send_started_at, claimed_at)))
    WHERE state IN ('claimed', 'sending');

-- What quiet hours (and, in M2, Digest only) held back, as references: a row names the thing to
-- say, never its payload.
--
--   class             decision | attention | outcome | progress | health | automation | overflow
--   item_key          the dedupe key built by the caller (gate:<run>:<rev>, question:<run>:<qid>,
--                     notif:<id>, progress:<run>, health:<run>:<flag>, terminal:<run>, ...); the
--                     overflow row of a route is overflow:<route>
--   route             quiet (a "While you were away" summary) | digest (M2)
--   window_end        quiet rows: the end of the quiet window the row was deferred in (slot source)
--   folded            overflow rows: how many rows were dropped to hold the per-user bound
--   decision_state    decision rows only: pending (not posted yet) | anchored (a live card carries
--                     it) | stale (the run moved on)
--   summarized_at     decision rows: listed by a posted or ambiguous summary
--   summary_claim_id  the send that owns the row (a row is owned by at most one send at a time;
--                     decision and overflow rows are never owned)
--   checked_at        selection rotation (oldest-checked first)
--   attempted_at      the last decision re-post attempt
--   attempts / first_failed_at / last_failed_at   real failed delivery attempts only
--   consumed_at / consumed_by   the row is spent (summarised, anchored, stale or skipped); the
--                     unique key frees up so the same key can be deferred again
CREATE TABLE slack_deferred_items (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id          uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    run_id           uuid REFERENCES runs(id) ON DELETE SET NULL,
    class            text NOT NULL
        CONSTRAINT slack_deferred_items_class_check CHECK (class IN (
            'decision', 'attention', 'outcome', 'progress', 'health', 'automation', 'overflow')),
    item_key         text NOT NULL
        CONSTRAINT slack_deferred_items_item_key_check CHECK (item_key <> ''),
    route            text NOT NULL
        CONSTRAINT slack_deferred_items_route_check CHECK (route IN ('quiet', 'digest')),
    kind             text NOT NULL DEFAULT '',
    window_end       timestamptz,
    folded           integer NOT NULL DEFAULT 0
        CONSTRAINT slack_deferred_items_folded_check CHECK (folded >= 0),
    decision_state   text
        CONSTRAINT slack_deferred_items_decision_state_check CHECK (decision_state IN ('pending', 'anchored', 'stale')),
    summarized_at    timestamptz,
    summary_claim_id uuid REFERENCES slack_scheduled_sends(id) ON DELETE SET NULL,
    checked_at       timestamptz,
    attempted_at     timestamptz,
    attempts         integer NOT NULL DEFAULT 0
        CONSTRAINT slack_deferred_items_attempts_check CHECK (attempts >= 0),
    first_failed_at  timestamptz,
    last_failed_at   timestamptz,
    created_at       timestamptz NOT NULL DEFAULT now(),
    consumed_at      timestamptz,
    consumed_by      uuid,
    CONSTRAINT slack_deferred_items_decision_state_class_check
        CHECK ((class = 'decision') = (decision_state IS NOT NULL)),
    CONSTRAINT slack_deferred_items_owned_class_check
        CHECK (class NOT IN ('decision', 'overflow') OR summary_claim_id IS NULL),
    -- The overflow key space is reserved: the overflow row of a route carries exactly
    -- overflow:<route>, and no other class may use any key starting overflow:, so a caller's key can
    -- never collide with the row the bound statements fold into (not for its own route's key, nor
    -- for the other route's, which a later statement could otherwise be asked to fold into).
    CONSTRAINT slack_deferred_items_overflow_key_check
        CHECK (CASE WHEN class = 'overflow' THEN item_key = 'overflow:' || route
                    ELSE NOT starts_with(item_key, 'overflow:') END)
);

-- One live (unconsumed) row per key: a repeated key is an upsert, a consumed key can be deferred again.
CREATE UNIQUE INDEX slack_deferred_items_live_key_idx
    ON slack_deferred_items (user_id, item_key)
    WHERE consumed_at IS NULL;

-- The per-owner reads: the bound, ownership and the flush candidate scan.
CREATE INDEX slack_deferred_items_user_route_idx
    ON slack_deferred_items (user_id, route, created_at)
    WHERE consumed_at IS NULL;

-- The decision retry pass's rotation (oldest-checked first).
CREATE INDEX slack_deferred_items_pending_decision_idx
    ON slack_deferred_items (checked_at NULLS FIRST, created_at)
    WHERE class = 'decision' AND consumed_at IS NULL;

-- Decisions a summary has not listed yet (flush candidates, catch-up, retention).
CREATE INDEX slack_deferred_items_unsummarized_decision_idx
    ON slack_deferred_items (user_id)
    WHERE class = 'decision' AND summarized_at IS NULL AND decision_state <> 'stale';

-- The rows one send owns (render, finish, recovery) and the FK's SET NULL lookup on a send delete.
CREATE INDEX slack_deferred_items_summary_claim_idx
    ON slack_deferred_items (summary_claim_id)
    WHERE summary_claim_id IS NOT NULL;

-- The FK's SET NULL lookup when a run is deleted.
CREATE INDEX slack_deferred_items_run_idx
    ON slack_deferred_items (run_id)
    WHERE run_id IS NOT NULL;

-- The consumed-row retention delete (oldest consumed first); the table drop removes it on Down.
CREATE INDEX slack_deferred_items_consumed_idx
    ON slack_deferred_items (consumed_at)
    WHERE consumed_at IS NOT NULL;

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TABLE IF EXISTS slack_deferred_items;
DROP TABLE IF EXISTS slack_scheduled_sends;
ALTER TABLE slack_notify_prefs
    DROP CONSTRAINT IF EXISTS slack_notify_prefs_quiet_end_range_check,
    DROP CONSTRAINT IF EXISTS slack_notify_prefs_quiet_start_range_check,
    DROP CONSTRAINT IF EXISTS slack_notify_prefs_quiet_distinct_check,
    DROP CONSTRAINT IF EXISTS slack_notify_prefs_quiet_pair_check,
    DROP COLUMN IF EXISTS decisions_respect_quiet,
    DROP COLUMN IF EXISTS quiet_end,
    DROP COLUMN IF EXISTS quiet_start;
ALTER TABLE users
    DROP COLUMN IF EXISTS slack_tz_for_id,
    DROP COLUMN IF EXISTS slack_tz_fetched_at,
    DROP COLUMN IF EXISTS slack_tz;
