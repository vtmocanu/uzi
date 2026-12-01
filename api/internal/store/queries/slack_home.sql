-- name: ResolveSlackHomeLink :one
-- The uzi user a Slack member id resolves to for the App Home, plus the link's generation
-- (fn_slack_link_generation). The predicate is GetConfirmedUserBySlackID's (confirmed link,
-- active user); the unique partial index on slack_resolved_id makes it at most one row. No row =
-- the Slack user has no usable link, so the Home shows the link prompt.
SELECT id AS user_id,
       fn_slack_link_generation(slack_resolved_id, slack_link_confirmed_at)::text AS link_generation
FROM users
WHERE slack_resolved_id = @slack_user_id::text
  AND slack_link_confirmed_at IS NOT NULL
  AND is_active = true;

-- name: UpsertSlackHomeViewPopulated :one
-- The Home publisher's fence: the final read of the link and the durable ledger write in ONE
-- autocommit statement, run immediately before a populated views.publish. A row comes back only
-- when the (user, Slack id, generation) triple is still the confirmed, active link at this
-- statement's snapshot; the send follows only after the row is returned, so a link that was
-- revoked and committed before the snapshot is never sent to. ErrNoRows therefore means the link
-- moved, or the row is held for another owner or generation.
--
-- The users read takes only an AccessShareLock: it never blocks, and is never blocked by, a
-- concurrent link write (a writer that has not committed is read at its pre-change tuple).
--
-- statement_timestamp() (not now()) stamps both fence times, so a caller that ever runs this inside
-- a longer transaction cannot backdate the send window. latest_send_at = published_at + the send
-- window, the latest moment a send of THIS seq may start; the caller anchors its own send deadline
-- on its monotonic clock before the statement. Neither fence time has a column default, so a first
-- publish gets the full window too.
--
-- On conflict the row is re-fenced for the same owner and generation, or taken over when it is
-- retired (has_run_data false), or taken over from another owner once a clear sent AFTER that
-- owner's send window was acknowledged (last_clear_at >= latest_send_at: no request of the old
-- seq can still start). Otherwise the WHERE refuses and no row is returned. A pending (unresolved)
-- earlier request is carried into ambiguous_until (its latest_send_at + 24 hours) so a later
-- definite publish cannot retire the row early; last_clear_at restarts at NULL so only a clear of
-- the current seq can satisfy the takeover test.
INSERT INTO slack_home_views (install_key, slack_user_id, user_id, link_generation, has_run_data,
    pending_publish, publish_seq, published_at, latest_send_at, clear_attempts)
SELECT @install_key::text, @slack_user_id::text, u.id, @link_generation::text, true, true, 1,
    statement_timestamp(), statement_timestamp() + make_interval(secs => @send_window_seconds::float8), 0
FROM users u
WHERE u.id = @user_id::uuid
  AND u.slack_resolved_id = @slack_user_id::text
  AND u.slack_link_confirmed_at IS NOT NULL
  AND u.is_active
  AND fn_slack_link_generation(u.slack_resolved_id, u.slack_link_confirmed_at) = @link_generation::text
ON CONFLICT (install_key, slack_user_id) DO UPDATE SET
    user_id = EXCLUDED.user_id,
    link_generation = EXCLUDED.link_generation,
    has_run_data = true,
    ambiguous_until = CASE WHEN slack_home_views.pending_publish
                      THEN GREATEST(COALESCE(slack_home_views.ambiguous_until, '-infinity'), slack_home_views.latest_send_at + interval '24 hours')
                      ELSE slack_home_views.ambiguous_until END,
    pending_publish = true,
    published_at = EXCLUDED.published_at,
    latest_send_at = EXCLUDED.latest_send_at,
    publish_seq = slack_home_views.publish_seq + 1,
    clear_attempts = 0,
    last_clear_at = NULL
WHERE NOT slack_home_views.has_run_data
   OR (slack_home_views.user_id = EXCLUDED.user_id AND slack_home_views.link_generation = EXCLUDED.link_generation)
   OR (slack_home_views.last_clear_at IS NOT NULL AND slack_home_views.last_clear_at >= slack_home_views.latest_send_at)
RETURNING publish_seq;

-- name: ResolveSlackHomePublish :execrows
-- Settle a populated request of the given seq whose outcome is now known and definite (Slack applied
-- it, rejected it on the hash check, or rate-limited it: not processed). Every other outcome stays
-- pending. Rows affected 0 = the seq moved on (a newer fence) or the row is gone; the caller
-- treats it as superseded. ambiguous_until is untouched: an earlier hold outlives a later settle.
UPDATE slack_home_views SET pending_publish = false
WHERE install_key = @install_key AND slack_user_id = @slack_user_id AND publish_seq = @publish_seq;

-- name: MarkSlackHomeViewCleared :one
-- Record that an empty view of the given seq was acknowledged by Slack. last_clear_at is the
-- database time the caller READ before it sent that view (@clear_read_at), so
-- last_clear_at >= latest_send_at proves the clear went out after the send window closed.
-- The row is retired (has_run_data false) only when no populated request can still land: the latest
-- one is settled or older than 24 hours, AND every earlier ambiguous hold has passed. Otherwise
-- it stays populated and the recheck clears it again. A stale seq (a newer fence) matches no row
-- (pgx.ErrNoRows): the clear does not apply to the newer view. The 24-hour bound is written
-- `- interval '24 hours'`: the unspaced `-'24h'` form does not parse.
UPDATE slack_home_views
SET last_clear_at = @clear_read_at,
    clear_attempts = 0,
    has_run_data = NOT ((NOT pending_publish OR latest_send_at < statement_timestamp() - interval '24 hours')
                        AND (ambiguous_until IS NULL OR ambiguous_until <= statement_timestamp()))
WHERE install_key = @install_key AND slack_user_id = @slack_user_id AND has_run_data AND publish_seq = @publish_seq
RETURNING has_run_data;

-- name: RecordSlackHomeClearFailed :exec
-- An empty view for the row failed or was not acknowledged: count the attempt. Populated rows
-- only; a retired row has nothing left to clear. There is no cap: one try per recheck pass.
UPDATE slack_home_views SET clear_attempts = clear_attempts + 1
WHERE install_key = @install_key AND slack_user_id = @slack_user_id AND has_run_data;

-- name: GetSlackHomeView :one
-- The ledger row of one (install, Slack id), plus two values measured on the database clock in
-- this same statement: read_at (the statement time, to hand back as MarkSlackHomeViewCleared's
-- @clear_read_at) and window_remaining (seconds until latest_send_at, 0 once it has passed; a
-- float8 so it decodes to a plain number, as an interval would decode with day rollover). No row
-- = this install has never published to that Slack user.
SELECT install_key, slack_user_id, user_id, link_generation, has_run_data, pending_publish,
       ambiguous_until, publish_seq, published_at, latest_send_at, last_clear_at, checked_at, clear_attempts,
       statement_timestamp()::timestamptz AS read_at,
       GREATEST(extract(epoch FROM latest_send_at - statement_timestamp()), 0)::float8 AS window_remaining
FROM slack_home_views
WHERE install_key = @install_key AND slack_user_id = @slack_user_id;

-- name: ListSlackHomeViewsForOwner :many
-- The Homes of one uzi user that may still show run data under one install, for a link change
-- by user (the owner index). LIMIT 50: a user has one live Slack link, so more than a handful is
-- history; a full page asks the caller for a sweep instead of looping.
SELECT * FROM slack_home_views
WHERE install_key = @install_key AND user_id = @user_id AND has_run_data
ORDER BY slack_user_id
LIMIT 50;

-- name: ClaimSlackHomeRecheck :many
-- One recheck pass's work set: up to @max_rows populated rows of one install, oldest checked_at
-- first (never-checked rows before any other), Slack id breaking ties. FOR UPDATE WITHOUT SKIP
-- LOCKED: a row another session holds is waited for, not skipped, so a pass never silently omits
-- a row from its batch. checked_at is advanced to this statement's time on every claimed row.
--
-- Each returned row carries the checked_at it had (prev_checked_at; NULL = never), claimed_at (the
-- advanced value, the database clock), the row's recorded (user, generation, seq), and mismatch:
-- true unless a users row exists that is that user, confirmed, active, linked to that Slack id,
-- at that generation. A deleted user is a mismatch. mismatch is only a hint taken at this
-- statement's snapshot; the clear path re-reads before it sends anything. It is computed for the
-- claimed rows only.
WITH claimed AS (
    SELECT s.slack_user_id, s.user_id, s.link_generation, s.publish_seq, s.checked_at AS prev_checked_at
    FROM slack_home_views s
    WHERE s.install_key = @install_key::text AND s.has_run_data
    ORDER BY s.checked_at NULLS FIRST, s.slack_user_id
    LIMIT @max_rows::int
    FOR UPDATE
), advanced AS (
    UPDATE slack_home_views v
    SET checked_at = statement_timestamp()
    FROM claimed c
    WHERE v.install_key = @install_key::text AND v.slack_user_id = c.slack_user_id
    RETURNING v.slack_user_id
)
SELECT c.slack_user_id, c.user_id, c.link_generation, c.publish_seq, c.prev_checked_at,
       statement_timestamp()::timestamptz AS claimed_at,
       (NOT EXISTS (
           SELECT 1 FROM users u
           WHERE u.id = c.user_id
             AND u.slack_resolved_id = c.slack_user_id
             AND u.slack_link_confirmed_at IS NOT NULL
             AND u.is_active
             AND fn_slack_link_generation(u.slack_resolved_id, u.slack_link_confirmed_at) = c.link_generation
       ))::boolean AS mismatch
FROM claimed c
JOIN advanced a ON a.slack_user_id = c.slack_user_id
ORDER BY c.prev_checked_at NULLS FIRST, c.slack_user_id;

-- name: GetRunOwnerForSlackHome :one
-- A run's owner and kind, for the Home publisher (PRD #4848): a notifier change mark is a run id,
-- and this read resolves it to the one Home to refresh. The caller then drops a run whose kind the
-- Runs page never lists (runkind.Listed), so a meta-run's change never repaints a Home. Not scoped
-- to an owner on purpose: the owner is the answer. No row (pgx.ErrNoRows) = the run no longer
-- exists, so the mark is stale and there is nothing to refresh.
SELECT id, user_id, kind
FROM runs
WHERE id = @id;

-- name: ListSlackHomeAnchors :many
-- The live DM anchors of the given runs, for the Home's thread links (PRD #4848, D8). The Home only
-- links into its OWN owner's threads, so the owner filter (runs.user_id) is the point of the query:
-- a run id that belongs to another user yields no anchor whatever the caller passes. An invalidated
-- anchor (delivery_invalidated_at set: the owner's verified DM is no longer the anchor's, until
-- SwapSlackRunAnchor installs a fresh root) is left out, and the Home falls back to the web link. A
-- run that was never notified has no slack_run_messages row and is simply absent. run_id is the
-- primary key, so each run appears at most once; ORDER BY run_id makes the order deterministic.
SELECT m.run_id, m.channel_id, m.root_ts
FROM slack_run_messages m
JOIN runs r ON r.id = m.run_id
WHERE r.user_id = @user_id
  AND m.run_id = ANY(@run_ids::uuid[])
  AND m.delivery_invalidated_at IS NULL
ORDER BY m.run_id;
