-- Slack quiet hours (PRD #4850 M1): the owner's time zone, the deferred-item store, the scheduled
-- send claims and their recovery. The notifier drains events in ONE goroutine of the singleton API,
-- so statements that move several rows at once are single data-modifying CTEs (the codebase has
-- no transaction seam in slacksvc/notifysvc).
--
-- Contracts shared by several statements below:
--
--   deliverable owner   the GetSlackDeliveryForUser predicate: is_active, slack_notify, a confirmed
--                       link and a resolved id.
--   decision keys       gate:<run id>:<gate revision> and question:<run id>:<question id>. The
--                       caller builds them; the statements that must compare a key with the run's
--                       or the anchor's state BUILD the same string from that state (never parse
--                       it), so a key and its state can never disagree about what they name.
--   route of a send    a quiet_flush send owns route 'quiet' rows, a digest send route 'digest' rows.
--   overflow rows       overflow:<route>, class 'overflow', never owned by a send: they carry the
--                       count of rows dropped to hold the 200-row bound in `folded`.
--   counted rows        a user's unconsumed rows whose class is neither 'decision' nor 'overflow'.

-- name: GetSlackNotifyContext :one
-- Everything the notifier reads once per drained event: the owner's preferences (the defaults when
-- no row exists: every class pings, no quiet hours, no digest, compact live cards), the fenced Slack time
-- zone and the tz fetch bookkeeping. digest_at / digest_set_at are the daily digest time and when it last
-- changed (NULL when there is no digest). fenced_tz is the cached zone ONLY while it was fetched for the current resolved id
-- AND the link is confirmed, else '' (the caller then falls back to UTC). No row (pgx.ErrNoRows)
-- = no such user.
SELECT
    COALESCE(p.outcome, 'ping')::text AS outcome,
    COALESCE(p.progress, 'ping')::text AS progress,
    COALESCE(p.health, 'ping')::text AS health,
    COALESCE(p.automation, 'ping')::text AS automation,
    p.quiet_start AS quiet_start,
    p.quiet_end AS quiet_end,
    COALESCE(p.decisions_respect_quiet, false)::boolean AS decisions_respect_quiet,
    p.digest_at AS digest_at,
    p.digest_set_at AS digest_set_at,
    COALESCE(CASE WHEN u.slack_tz_for_id = u.slack_resolved_id AND u.slack_link_confirmed_at IS NOT NULL
                  THEN u.slack_tz END, '')::text AS fenced_tz,
    u.slack_tz_fetched_at AS slack_tz_fetched_at,
    u.slack_tz_for_id AS slack_tz_for_id,
    u.slack_resolved_id AS slack_resolved_id,
    u.slack_link_confirmed_at AS slack_link_confirmed_at,
    COALESCE(p.show_run_details, false)::boolean AS show_run_details
FROM users u
LEFT JOIN slack_notify_prefs p ON p.user_id = u.id
WHERE u.id = @user_id::uuid;

-- name: SetUserSlackTZ :execrows
-- Store a Slack answer for the user's zone: the zone as Slack reported it (possibly empty or not a
-- valid IANA name; the reader falls back to UTC), the attempt time and the id it was for.
-- FENCED on the user id, the resolved id the caller read BEFORE the Slack call AND the link
-- confirmation generation (slack_link_confirmed_at, reset by every confirmation): a relink, or an
-- unlink and re-confirm of the same id, during the fetch writes nothing. Returns the rows written
-- (0 = fenced out).
UPDATE users
SET slack_tz = sqlc.narg('slack_tz')::text,
    slack_tz_fetched_at = now(),
    slack_tz_for_id = @for_id::text
WHERE id = @id::uuid
  AND slack_resolved_id = @for_id::text
  AND slack_link_confirmed_at = @confirmed_at::timestamptz;

-- name: RecordSlackTZAttempt :one
-- The failure path of the zone fetch (transport error, 5xx): stamps only the attempt time and the
-- id it was for, so the next fetch waits a day, and keeps the previous zone while it was fetched
-- for the same id (a zone fetched for another id is dropped). Same fence as SetUserSlackTZ; a fence
-- miss returns no row. Returns the stamp it wrote, so a caller can recognise that exact attempt.
UPDATE users
SET slack_tz = CASE WHEN slack_tz_for_id IS NOT DISTINCT FROM @for_id::text THEN slack_tz END,
    slack_tz_fetched_at = now(),
    slack_tz_for_id = @for_id::text
WHERE id = @id::uuid
  AND slack_resolved_id = @for_id::text
  AND slack_link_confirmed_at = @confirmed_at::timestamptz
RETURNING slack_tz_fetched_at;

-- name: DeferSlackItem :one
-- Defer one item into the owner's quiet-hours summary AND hold the per-user bound, in ONE
-- statement. (1) Upsert the row: a repeated key refreshes created_at, window_end and kind and
-- releases any send's ownership and moves the row to the latest route (latest wins; a crashed owner
-- is released; a notice deferred to quiet hours and again to the digest ends on the digest). A
-- repeat that CHANGES the route also clears the failure stamps (attempts = 0, first_failed_at and
-- last_failed_at NULL): the refreshed notice starts a new age on its new route, and a delivery
-- failure stamped on the old route (DeleteExpiredSlackDeferredItems expires on first_failed_at for
-- every route) must not age it out before its next digest. A same-route repeat keeps its stamps
-- (M1: the first-failure age of a quiet row still counts). A repeated DECISION (or
-- overflow) key writes nothing and returns no row (pgx.ErrNoRows = already deferred: hold). The
-- conflict target is the live-key partial unique index. (2) When a COUNTED row was INSERTED (a new
-- key whose class is neither decision nor overflow; a refreshed key or a decision or overflow row
-- changes no count), delete this user's oldest UNOWNED counted rows so the counted rows (owned and
-- unowned, both routes) stay at most 200 including the new one: keep the newest 199 - owned of the
-- others. Rows a send owns are
-- never deleted, so a deferral during a send can leave the excess until the next deferral or
-- RepairSlackDeferredBound. The new row is not in this statement's snapshot, so it cannot be a
-- victim; the DELETE repeats user, unowned and unconsumed so a row that moved is never removed.
-- Decision and overflow rows are never counted or evicted. (3) The deleted rows are added, per
-- route, to the never-owned overflow:<route> row. Returns the row's id and whether it was inserted.
-- DIGEST route: a digest row older than 7 days is past its retention, so a victim that old is
-- evicted but NOT counted, and a digest counter's created_at is the age of the OLDEST notice it
-- counts (a counter at folded = 0 takes the new fold's age; an insert uses the oldest counted
-- victim). A digest counter whose oldest counted notice is 7 or more days old takes no further
-- folds (its conflict arm writes nothing; ListSlackOwnedItems stops rendering it and the gated sweep
-- deletes it, after which the next fold inserts a new counter, a new id). Quiet counters keep their
-- created_at. The 7-day literal is the same one the claim, the render and the sweep use.
-- The statement assumes the caller issues deferrals for one owner one at a time (the notifier drain
-- is a single goroutine); two overlapping deferrals could each leave an extra row until the next
-- deferral or RepairSlackDeferredBound.
WITH up AS (
    INSERT INTO slack_deferred_items AS d (user_id, run_id, class, item_key, route, kind, window_end, decision_state)
    VALUES (
        @user_id::uuid, sqlc.narg('run_id')::uuid, @class::text, @item_key::text, @route::text, @kind::text,
        sqlc.narg('window_end')::timestamptz,
        CASE WHEN @class::text = 'decision' THEN 'pending' END
    )
    ON CONFLICT (user_id, item_key) WHERE consumed_at IS NULL DO UPDATE
        SET created_at = now(), window_end = EXCLUDED.window_end, kind = EXCLUDED.kind,
            route = EXCLUDED.route, summary_claim_id = NULL,
            attempts = CASE WHEN d.route IS DISTINCT FROM EXCLUDED.route THEN 0 ELSE d.attempts END,
            first_failed_at = CASE WHEN d.route IS DISTINCT FROM EXCLUDED.route THEN NULL ELSE d.first_failed_at END,
            last_failed_at = CASE WHEN d.route IS DISTINCT FROM EXCLUDED.route THEN NULL ELSE d.last_failed_at END
        WHERE d.class NOT IN ('decision', 'overflow')
    RETURNING d.id, (d.xmax = 0) AS inserted
), owned AS (
    SELECT count(*)::int AS n FROM slack_deferred_items o
    WHERE o.user_id = @user_id::uuid AND o.consumed_at IS NULL AND o.summary_claim_id IS NOT NULL
      AND o.class NOT IN ('decision', 'overflow')
), del AS (
    DELETE FROM slack_deferred_items x
    WHERE x.user_id = @user_id::uuid AND x.summary_claim_id IS NULL AND x.consumed_at IS NULL
      AND x.class NOT IN ('decision', 'overflow')
      AND @class::text NOT IN ('decision', 'overflow')
      AND EXISTS (SELECT 1 FROM up WHERE up.inserted)
      AND x.id IN (
          SELECT y.id FROM slack_deferred_items y
          WHERE y.user_id = @user_id::uuid AND y.summary_claim_id IS NULL AND y.consumed_at IS NULL
            AND y.class NOT IN ('decision', 'overflow')
          ORDER BY y.created_at DESC, y.id DESC
          OFFSET GREATEST(199 - (SELECT owned.n FROM owned), 0)
      )
    RETURNING x.id, x.route, x.created_at
), folded AS (
    SELECT del.route,
           (count(*) FILTER (WHERE NOT (del.route = 'digest' AND del.created_at < now() - interval '7 days')))::int AS n,
           min(del.created_at) FILTER (WHERE NOT (del.route = 'digest' AND del.created_at < now() - interval '7 days')) AS oldest
    FROM del GROUP BY del.route
), ovf AS (
    INSERT INTO slack_deferred_items AS o (user_id, class, item_key, route, kind, folded, created_at)
    SELECT @user_id::uuid, 'overflow', 'overflow:' || f.route, f.route, 'overflow', f.n,
           CASE WHEN f.route = 'digest' THEN f.oldest ELSE now() END
    FROM folded f
    WHERE f.n > 0
    ON CONFLICT (user_id, item_key) WHERE consumed_at IS NULL DO UPDATE SET
        folded = o.folded + EXCLUDED.folded,
        created_at = CASE WHEN o.route = 'digest'
                          THEN (CASE WHEN o.folded = 0 THEN EXCLUDED.created_at
                                     ELSE LEAST(o.created_at, EXCLUDED.created_at) END)
                          ELSE o.created_at END
    WHERE NOT (o.route = 'digest' AND o.folded > 0 AND o.created_at < now() - interval '7 days')
    RETURNING o.id
)
SELECT up.id, up.inserted FROM up;

-- name: DeferSlackNotificationDurable :many
-- DeferSlackItem for a DURABLE notification: the same statement first settles the notification
-- row first-writer-wins (slack_delivered_at = now(), slack_suppressed_reason = @reason, e.g.
-- 'preference_quiet'), and that settle gates the insert: the row is inserted when the settle
-- matched OR the notifications row does not exist. The row can be gone because the redeliverer
-- prunes the user's rows BEFORE it publishes a notification's last attempt; the DM is then
-- neither posted nor settled by anyone, so it is deferred (nothing is left to settle). A missing
-- row can equally be a notification that was already delivered and then pruned while a stale
-- queued event for it was still waiting in the drain: that already-posted DM can then be listed
-- once in a summary (accepted: the same at-least-once as outside a window, where such a stale
-- event would post it again). A prune concurrent with this statement can still make the
-- existence check see the row while the settle finds it gone, which holds (a lost line, never a
-- duplicate). Zero rows =
-- nothing inserted: the row exists and was already settled (posted, suppressed or deferred by
-- someone else; its stored reason is untouched), is another owner's, or a repeated decision or
-- overflow key wrote nothing. The existence check is on the id alone, so a row that exists but
-- was settled by someone else, or is another owner's, still holds. The deferred row's kind and
-- run id come from the arguments, never from the notifications row. Conflict arm (latest route
-- wins, failure stamps cleared on a route change), bound and overflow: exactly as DeferSlackItem.
WITH settled AS (
    UPDATE notifications n
    SET slack_delivered_at = now(), slack_suppressed_reason = @reason::text
    WHERE n.id = @notification_id::uuid AND n.user_id = @user_id::uuid AND n.slack_delivered_at IS NULL
    RETURNING n.id
), up AS (
    INSERT INTO slack_deferred_items AS d (user_id, run_id, class, item_key, route, kind, window_end)
    SELECT @user_id::uuid, sqlc.narg('run_id')::uuid, @class::text, @item_key::text, @route::text, @kind::text,
           sqlc.narg('window_end')::timestamptz
    FROM (SELECT 1) one
    WHERE EXISTS (SELECT 1 FROM settled)
       OR NOT EXISTS (SELECT 1 FROM notifications n0 WHERE n0.id = @notification_id::uuid)
    ON CONFLICT (user_id, item_key) WHERE consumed_at IS NULL DO UPDATE
        SET created_at = now(), window_end = EXCLUDED.window_end, kind = EXCLUDED.kind,
            route = EXCLUDED.route, summary_claim_id = NULL,
            attempts = CASE WHEN d.route IS DISTINCT FROM EXCLUDED.route THEN 0 ELSE d.attempts END,
            first_failed_at = CASE WHEN d.route IS DISTINCT FROM EXCLUDED.route THEN NULL ELSE d.first_failed_at END,
            last_failed_at = CASE WHEN d.route IS DISTINCT FROM EXCLUDED.route THEN NULL ELSE d.last_failed_at END
        WHERE d.class NOT IN ('decision', 'overflow')
    RETURNING d.id, (d.xmax = 0) AS inserted
), owned AS (
    SELECT count(*)::int AS n FROM slack_deferred_items o
    WHERE o.user_id = @user_id::uuid AND o.consumed_at IS NULL AND o.summary_claim_id IS NOT NULL
      AND o.class NOT IN ('decision', 'overflow')
), del AS (
    DELETE FROM slack_deferred_items x
    WHERE x.user_id = @user_id::uuid AND x.summary_claim_id IS NULL AND x.consumed_at IS NULL
      AND x.class NOT IN ('decision', 'overflow')
      AND @class::text NOT IN ('decision', 'overflow')
      AND EXISTS (SELECT 1 FROM up WHERE up.inserted)
      AND x.id IN (
          SELECT y.id FROM slack_deferred_items y
          WHERE y.user_id = @user_id::uuid AND y.summary_claim_id IS NULL AND y.consumed_at IS NULL
            AND y.class NOT IN ('decision', 'overflow')
          ORDER BY y.created_at DESC, y.id DESC
          OFFSET GREATEST(199 - (SELECT owned.n FROM owned), 0)
      )
    RETURNING x.id, x.route, x.created_at
), folded AS (
    SELECT del.route,
           (count(*) FILTER (WHERE NOT (del.route = 'digest' AND del.created_at < now() - interval '7 days')))::int AS n,
           min(del.created_at) FILTER (WHERE NOT (del.route = 'digest' AND del.created_at < now() - interval '7 days')) AS oldest
    FROM del GROUP BY del.route
), ovf AS (
    INSERT INTO slack_deferred_items AS o (user_id, class, item_key, route, kind, folded, created_at)
    SELECT @user_id::uuid, 'overflow', 'overflow:' || f.route, f.route, 'overflow', f.n,
           CASE WHEN f.route = 'digest' THEN f.oldest ELSE now() END
    FROM folded f
    WHERE f.n > 0
    ON CONFLICT (user_id, item_key) WHERE consumed_at IS NULL DO UPDATE SET
        folded = o.folded + EXCLUDED.folded,
        created_at = CASE WHEN o.route = 'digest'
                          THEN (CASE WHEN o.folded = 0 THEN EXCLUDED.created_at
                                     ELSE LEAST(o.created_at, EXCLUDED.created_at) END)
                          ELSE o.created_at END
    WHERE NOT (o.route = 'digest' AND o.folded > 0 AND o.created_at < now() - interval '7 days')
    RETURNING o.id
)
SELECT up.id, up.inserted FROM up;

-- name: RepairSlackDeferredBound :one
-- Restore the 200-row bound for one user after rows were inserted without folding (an interrupted
-- or overlapping deferral, or rows a send owned at the time): delete the user's oldest UNOWNED
-- counted rows beyond 200 - owned and add them, per route, to the never-owned overflow:<route>
-- row, with DeferSlackItem's digest-age rules (a digest victim older than 7 days is evicted but not
-- counted). Owned rows are never deleted. Returns how many rows were folded (deleted).
WITH owned AS (
    SELECT count(*)::int AS n FROM slack_deferred_items o
    WHERE o.user_id = @user_id::uuid AND o.consumed_at IS NULL AND o.summary_claim_id IS NOT NULL
      AND o.class NOT IN ('decision', 'overflow')
), del AS (
    DELETE FROM slack_deferred_items x
    WHERE x.user_id = @user_id::uuid AND x.summary_claim_id IS NULL AND x.consumed_at IS NULL
      AND x.class NOT IN ('decision', 'overflow')
      AND x.id IN (
          SELECT y.id FROM slack_deferred_items y
          WHERE y.user_id = @user_id::uuid AND y.summary_claim_id IS NULL AND y.consumed_at IS NULL
            AND y.class NOT IN ('decision', 'overflow')
          ORDER BY y.created_at DESC, y.id DESC
          OFFSET GREATEST(200 - (SELECT owned.n FROM owned), 0)
      )
    RETURNING x.id, x.route, x.created_at
), folded AS (
    SELECT del.route,
           (count(*) FILTER (WHERE NOT (del.route = 'digest' AND del.created_at < now() - interval '7 days')))::int AS n,
           min(del.created_at) FILTER (WHERE NOT (del.route = 'digest' AND del.created_at < now() - interval '7 days')) AS oldest
    FROM del GROUP BY del.route
), ovf AS (
    INSERT INTO slack_deferred_items AS o (user_id, class, item_key, route, kind, folded, created_at)
    SELECT @user_id::uuid, 'overflow', 'overflow:' || f.route, f.route, 'overflow', f.n,
           CASE WHEN f.route = 'digest' THEN f.oldest ELSE now() END
    FROM folded f
    WHERE f.n > 0
    ON CONFLICT (user_id, item_key) WHERE consumed_at IS NULL DO UPDATE SET
        folded = o.folded + EXCLUDED.folded,
        created_at = CASE WHEN o.route = 'digest'
                          THEN (CASE WHEN o.folded = 0 THEN EXCLUDED.created_at
                                     ELSE LEAST(o.created_at, EXCLUDED.created_at) END)
                          ELSE o.created_at END
    WHERE NOT (o.route = 'digest' AND o.folded > 0 AND o.created_at < now() - interval '7 days')
    RETURNING o.id
)
SELECT (SELECT count(*) FROM del)::int AS folded;

-- name: ListSlackUsersOverDeferredBound :many
-- Owners whose counted unconsumed rows exceed the 200-row bound: the hourly repair's work list.
SELECT d.user_id
FROM slack_deferred_items d
WHERE d.consumed_at IS NULL AND d.class NOT IN ('decision', 'overflow')
GROUP BY d.user_id
HAVING count(*) > 200
ORDER BY d.user_id
LIMIT @lim::int;

-- name: GetSlackDeferredItemByKey :one
-- The newest row of one (user, key): the live (unconsumed) row when there is one, else the most
-- recently created consumed row (an anchored or stale decision, a summarized item). No row
-- (pgx.ErrNoRows) = the key was never deferred or its rows were deleted.
SELECT * FROM slack_deferred_items
WHERE user_id = @user_id::uuid AND item_key = @item_key::text
ORDER BY (consumed_at IS NULL) DESC, created_at DESC, id DESC
LIMIT 1;

-- name: MarkSlackDecisionAnchored :execrows
-- A deferred decision's card is posted and ANCHORED: pending -> anchored, consumed (the key frees up
-- for a later re-deferral after a relink). Refused unless a LIVE anchor in the same statement shows
-- the key: the run's anchor is not invalidated (delivery_invalidated_at IS NULL) and carries the
-- gate (gate_ts with this gate_revision) or the question (question_id with a question_ts). The run,
-- revision and question come from the arguments, and the key must be the one they name
-- (gate:<run>:<revision> or question:<run>:<question id>). The two arms are exclusive: pass the
-- gate revision for a gate key or the question id for a question key, never both (both anchor
-- nothing). Returns the rows changed (0 = refused or not pending).
UPDATE slack_deferred_items d
SET decision_state = 'anchored', consumed_at = now()
WHERE d.user_id = @user_id::uuid
  AND d.item_key = @item_key::text
  AND d.run_id = @run_id::uuid
  AND d.class = 'decision' AND d.decision_state = 'pending' AND d.consumed_at IS NULL
  AND d.item_key = CASE
        WHEN sqlc.narg('gate_revision')::bigint IS NOT NULL
            THEN 'gate:' || d.run_id::text || ':' || sqlc.narg('gate_revision')::bigint
        ELSE 'question:' || d.run_id::text || ':' || sqlc.narg('question_id')::text END
  AND EXISTS (
        SELECT 1 FROM slack_run_messages m
        WHERE m.run_id = d.run_id AND m.delivery_invalidated_at IS NULL
          AND ((sqlc.narg('gate_revision')::bigint IS NOT NULL AND sqlc.narg('question_id')::text IS NULL
                AND m.gate_ts IS NOT NULL AND m.gate_ts <> ''
                AND m.gate_revision = sqlc.narg('gate_revision')::bigint)
            OR (sqlc.narg('question_id')::text IS NOT NULL AND sqlc.narg('gate_revision')::bigint IS NULL
                AND m.question_ts IS NOT NULL AND m.question_ts <> ''
                AND m.question_id = sqlc.narg('question_id')::text)));

-- name: MarkSlackDecisionStale :execrows
-- Retire one decision row by id: nothing is left to say about it. A pending row becomes stale and
-- is consumed (its key frees up); an anchored row whose run moved on gets summarized_at (a card
-- existed, nothing is left to summarize) and keeps its state. An already stale row, or any
-- other class, is left alone. Returns the rows changed.
UPDATE slack_deferred_items d
SET decision_state = CASE WHEN d.decision_state = 'pending' THEN 'stale' ELSE d.decision_state END,
    consumed_at = COALESCE(d.consumed_at, now()),
    summarized_at = COALESCE(d.summarized_at, CASE WHEN d.decision_state = 'anchored' THEN now() END)
WHERE d.id = @id::uuid AND d.user_id = @user_id::uuid
  AND d.class = 'decision' AND d.decision_state IN ('pending', 'anchored');

-- name: MarkStaleSlackDecisions :one
-- The hourly decision sweep over every owner. Pending rows whose LIVE anchor shows the key become
-- anchored and consumed (this rediscovers a crash between the anchor write and the mark); pending
-- rows that are not on a live anchor and whose run no longer awaits that gate revision or question
-- (or whose run is gone) become stale and consumed; anchored rows with summarized_at NULL whose run
-- no longer awaits the key get summarized_at (nothing is left to summarize). A pending row is swept
-- whether or not a summary already listed it (summarized_at set, "waiting, posting failed"): the
-- summary leaves it pending until a card is posted or the run moves on. The three sets are
-- disjoint. Returns how many rows each step changed.
WITH base AS (
    SELECT d.id, d.decision_state,
           EXISTS (
               SELECT 1 FROM slack_run_messages m
               WHERE m.run_id = d.run_id AND m.delivery_invalidated_at IS NULL
                 AND ((m.gate_ts IS NOT NULL AND m.gate_ts <> '' AND m.gate_revision IS NOT NULL
                       AND d.item_key = 'gate:' || d.run_id::text || ':' || m.gate_revision::text)
                   OR (m.question_ts IS NOT NULL AND m.question_ts <> '' AND m.question_id IS NOT NULL
                       AND d.item_key = 'question:' || d.run_id::text || ':' || m.question_id))
           ) AS shown,
           EXISTS (
               SELECT 1 FROM runs r
               WHERE r.id = d.run_id
                 AND ((r.status = 'awaiting_approval'
                       AND d.item_key = 'gate:' || d.run_id::text || ':' || r.gate_revision::text)
                   OR (r.status = 'awaiting_input' AND r.open_question_id IS NOT NULL
                       AND d.item_key = 'question:' || d.run_id::text || ':' || r.open_question_id))
           ) AS awaiting
    FROM slack_deferred_items d
    WHERE d.class = 'decision'
      AND ((d.decision_state = 'pending' AND d.consumed_at IS NULL)
           OR (d.decision_state = 'anchored' AND d.summarized_at IS NULL))
), anc AS (
    UPDATE slack_deferred_items d SET decision_state = 'anchored', consumed_at = now()
    FROM base b
    WHERE d.id = b.id AND b.decision_state = 'pending' AND d.consumed_at IS NULL AND b.shown
    RETURNING d.id
), stl AS (
    UPDATE slack_deferred_items d SET decision_state = 'stale', consumed_at = now()
    FROM base b
    WHERE d.id = b.id AND b.decision_state = 'pending' AND d.consumed_at IS NULL AND NOT b.shown AND NOT b.awaiting
    RETURNING d.id
), summ AS (
    UPDATE slack_deferred_items d SET summarized_at = now()
    FROM base b
    WHERE d.id = b.id AND b.decision_state = 'anchored' AND d.summarized_at IS NULL AND NOT b.awaiting
    RETURNING d.id
)
SELECT (SELECT count(*) FROM anc)::int AS anchored,
       (SELECT count(*) FROM stl)::int AS stale,
       (SELECT count(*) FROM summ)::int AS summarized;

-- name: ClaimPendingSlackDecisions :many
-- The decision retry pass's selection: up to @lim pending quiet decisions of DELIVERABLE owners that
-- are past their failure backoff (never failed, or last_failed_at older than least(2^(attempts-1),
-- 15) minutes), oldest-checked first (checked_at NULLS FIRST, then created_at), skipping rows
-- another statement holds. Stamps ONLY checked_at as it selects (rotation: a row not posted this
-- pass sorts last next pass); attempts and the failure times move only through
-- RecordSlackDeferredFailure after a real failed post. The selection is MATERIALIZED so its LIMIT and
-- row locks are evaluated exactly once (the ClaimSlackCardSweep pattern).
-- flush_slot_end is the owner's quiet flush slot when a flush is due and claimable now, else NULL:
-- the retry pass yields a decision only to a flush that will attempt it. cand, slot and flush_slot
-- mirror ClaimSlackFlushCandidates' cand, per, eligible and claimable (candidate rules, slot
-- rounding, claimability); keep them in step.
WITH picked AS MATERIALIZED (
    SELECT d.id, d.user_id
    FROM slack_deferred_items d
    JOIN users u ON u.id = d.user_id
                AND u.is_active = true AND u.slack_notify = true
                AND u.slack_link_confirmed_at IS NOT NULL AND u.slack_resolved_id IS NOT NULL
    WHERE d.class = 'decision' AND d.decision_state = 'pending' AND d.consumed_at IS NULL
      AND (d.last_failed_at IS NULL
           OR d.last_failed_at < now() - make_interval(mins => LEAST(1 << LEAST(GREATEST(d.attempts - 1, 0), 4), 15)))
    ORDER BY d.checked_at NULLS FIRST, d.created_at, d.id
    LIMIT @lim::int
    FOR UPDATE OF d SKIP LOCKED
), cand AS (
    SELECT d.user_id, COALESCE(d.window_end, d.created_at) AS wend
    FROM slack_deferred_items d
    WHERE d.user_id IN (SELECT pk.user_id FROM picked pk)
      AND d.route = 'quiet' AND d.consumed_at IS NULL AND d.summary_claim_id IS NULL
      AND d.class NOT IN ('decision', 'overflow')
    UNION ALL
    SELECT d.user_id, COALESCE(d.window_end, d.created_at)
    FROM slack_deferred_items d
    WHERE d.user_id IN (SELECT pk.user_id FROM picked pk)
      AND d.class = 'decision' AND d.route = 'quiet'
      AND d.summarized_at IS NULL AND d.decision_state <> 'stale'
      AND (d.decision_state = 'pending'
           OR EXISTS (
               SELECT 1 FROM runs r
               WHERE r.id = d.run_id
                 AND ((r.status = 'awaiting_approval'
                       AND d.item_key = 'gate:' || d.run_id::text || ':' || r.gate_revision::text)
                   OR (r.status = 'awaiting_input' AND r.open_question_id IS NOT NULL
                       AND d.item_key = 'question:' || d.run_id::text || ':' || r.open_question_id))))
), slot AS (
    SELECT c.user_id,
           date_trunc('second', max(c.wend) + interval '0.999999 seconds')::timestamptz AS slot_end
    FROM cand c
    GROUP BY c.user_id
    HAVING max(c.wend) <= now()
), flush_slot AS (
    SELECT sl.user_id, sl.slot_end
    FROM slot sl
    WHERE NOT EXISTS (
        SELECT 1 FROM slack_scheduled_sends s
        WHERE s.user_id = sl.user_id AND s.kind = 'quiet_flush'
          AND s.slot = to_char(sl.slot_end AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
          AND NOT (s.state = 'failed_definite' AND s.attempts < 3))
)
UPDATE slack_deferred_items d
SET checked_at = now()
FROM picked p
LEFT JOIN flush_slot fs ON fs.user_id = p.user_id
WHERE d.id = p.id
RETURNING d.id, d.user_id, d.run_id, d.item_key, d.kind, d.window_end, d.created_at,
          d.attempts, d.attempted_at, d.first_failed_at, d.last_failed_at,
          fs.slot_end AS flush_slot_end;

-- name: RecordSlackDeferredFailure :execrows
-- A REAL failed delivery attempt for these rows (a post failed, or the DM could not be opened):
-- attempts + 1, last_failed_at = now() and first_failed_at kept or set. Never called for a
-- selection that made no post. Only unconsumed rows move. Returns the rows changed.
UPDATE slack_deferred_items
SET attempts = attempts + 1,
    last_failed_at = now(),
    first_failed_at = COALESCE(first_failed_at, now())
WHERE id = ANY (@ids::uuid[]) AND consumed_at IS NULL;

-- name: SetSlackDecisionAttempted :one
-- Stamp a pending decision's re-post attempt (attempted_at = now()) and return the value it
-- replaced, so a refused attempt (the pacer made no request) can restore it. No row = the row is
-- not a pending decision of this user any more or, for a @retry attempt, it is inside its failure
-- backoff again (a failure recorded since the retry pass selected it; same cutoff as
-- ClaimPendingSlackDecisions). A flush attempt (@retry false) keeps its per-slot attempt.
WITH prev AS (
    SELECT d.id, d.attempted_at FROM slack_deferred_items d
    WHERE d.id = @id::uuid AND d.user_id = @user_id::uuid
      AND d.class = 'decision' AND d.decision_state = 'pending' AND d.consumed_at IS NULL
      AND (NOT @retry::boolean OR d.last_failed_at IS NULL
           OR d.last_failed_at < now() - make_interval(mins => LEAST(1 << LEAST(GREATEST(d.attempts - 1, 0), 4), 15)))
    FOR UPDATE OF d
)
UPDATE slack_deferred_items d
SET attempted_at = now()
FROM prev
WHERE d.id = prev.id
RETURNING prev.attempted_at AS previous_attempted_at, d.attempted_at AS attempted_at;

-- name: RestoreSlackDecisionAttempted :execrows
-- Undo SetSlackDecisionAttempted for a refused re-post: put @previous back (NULL = never
-- attempted), but only while attempted_at still holds the @stamped value this attempt wrote.
UPDATE slack_deferred_items
SET attempted_at = sqlc.narg('previous')::timestamptz
WHERE id = @id::uuid AND user_id = @user_id::uuid
  AND class = 'decision' AND attempted_at = @stamped::timestamptz;

-- name: ClaimSlackFlushCandidates :many
-- The quiet-hours flush selection: up to @lim DELIVERABLE owners with something to summarize, each
-- with its slot. Candidates are (a) unconsumed, unowned, non-decision route 'quiet' rows (overflow
-- rows alone are not a reason to flush), or (b) quiet decision rows that are pending, or anchored
-- with summarized_at NULL while the run still awaits that gate revision or question (a resolved
-- decision never re-triggers a flush). The slot is the LATEST window_end over those rows (a NULL
-- window_end reads as created_at), as fixed UTC RFC3339 text (slot) and as the timestamptz
-- (slot_end, rounded UP to a whole second so every row of the slot compares <= it). An owner is
-- returned only when its latest window end is over (latest <= now(); slot_end can be up to a second
-- ahead of now() when the window end has a fraction) and the slot is claimable: no send exists for
-- (user, quiet_flush, slot), or it is failed_definite below 3 attempts. A final slot is never
-- reclaimed and an in-flight one is skipped until it settles. The clock alone never changes the
-- derived slot: summary rows still outstanding after a final slot wait until the candidate set
-- changes (a later deferral can make a new slot; the newest candidate expiring or resolving can
-- derive a different one). Whether the owner is inside a
-- NEWER window is the caller's check (it needs the owner's zone). Stamps checked_at on every
-- candidate row of the returned owners, through a MATERIALIZED id-ordered FOR UPDATE SKIP LOCKED
-- selection so the stamp skips rows another statement holds rather than waiting on them: a row
-- another statement holds keeps its old rotation stamp. Owners come out oldest-checked first, then oldest
-- slot.
WITH cand AS MATERIALIZED (
    SELECT d.id, d.user_id, COALESCE(d.window_end, d.created_at) AS wend, d.checked_at
    FROM slack_deferred_items d
    WHERE d.route = 'quiet' AND d.consumed_at IS NULL AND d.summary_claim_id IS NULL
      AND d.class NOT IN ('decision', 'overflow')
    UNION ALL
    SELECT d.id, d.user_id, COALESCE(d.window_end, d.created_at), d.checked_at
    FROM slack_deferred_items d
    WHERE d.class = 'decision' AND d.route = 'quiet'
      AND d.summarized_at IS NULL AND d.decision_state <> 'stale'
      AND (d.decision_state = 'pending'
           OR EXISTS (
               SELECT 1 FROM runs r
               WHERE r.id = d.run_id
                 AND ((r.status = 'awaiting_approval'
                       AND d.item_key = 'gate:' || d.run_id::text || ':' || r.gate_revision::text)
                   OR (r.status = 'awaiting_input' AND r.open_question_id IS NOT NULL
                       AND d.item_key = 'question:' || d.run_id::text || ':' || r.open_question_id))))
), per AS (
    SELECT c.user_id,
           max(c.wend) AS latest,
           date_trunc('second', max(c.wend) + interval '0.999999 seconds')::timestamptz AS slot_end,
           min(COALESCE(c.checked_at, '-infinity'::timestamptz)) AS last_checked
    FROM cand c
    JOIN users u ON u.id = c.user_id
                AND u.is_active = true AND u.slack_notify = true
                AND u.slack_link_confirmed_at IS NOT NULL AND u.slack_resolved_id IS NOT NULL
    GROUP BY c.user_id
), eligible AS (
    SELECT p.user_id, p.slot_end, p.last_checked,
           to_char(p.slot_end AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') AS slot
    FROM per p
    WHERE p.latest <= now()
), claimable AS (
    SELECT e.user_id, e.slot_end, e.last_checked, e.slot
    FROM eligible e
    WHERE NOT EXISTS (
        SELECT 1 FROM slack_scheduled_sends s
        WHERE s.user_id = e.user_id AND s.kind = 'quiet_flush' AND s.slot = e.slot
          AND NOT (s.state = 'failed_definite' AND s.attempts < 3))
), picked AS (
    SELECT cl.user_id, cl.slot_end, cl.slot FROM claimable cl
    ORDER BY cl.last_checked, cl.slot_end, cl.user_id
    LIMIT @lim::int
), victims AS MATERIALIZED (
    SELECT d.id FROM slack_deferred_items d
    WHERE d.id IN (SELECT c.id FROM cand c JOIN picked p ON p.user_id = c.user_id)
    ORDER BY d.id
    FOR UPDATE OF d SKIP LOCKED
), stamped AS (
    -- Matching the locked ids through ONE array keeps the stamp on the primary-key index (a join
    -- against the CTE lets the planner scan the whole table); the SKIP LOCKED selection above
    -- still decides which rows are stamped.
    UPDATE slack_deferred_items d SET checked_at = now()
    WHERE d.id = ANY ((SELECT array_agg(v.id) FROM victims v)::uuid[])
    RETURNING d.id
)
SELECT p.user_id, p.slot, p.slot_end FROM picked p ORDER BY p.slot_end, p.user_id;

-- name: ClaimAndOwnSlackSend :one
-- Claim one scheduled send slot and take ownership of its rows, in ONE statement. The claim is an
-- INSERT (attempt 1) or, on a (user, kind, slot) conflict, a re-claim of a failed_definite row below
-- 3 attempts (attempts + 1, new owner, claimed_at = now()); any other existing state does not
-- conflict-update, so no row comes back (pgx.ErrNoRows = not eligible: the statement owns nothing).
-- Ownership: the claim stamps summary_claim_id on this user's unconsumed, unowned, non-decision,
-- non-overflow rows of the kind's route (digest -> 'digest', else 'quiet', as the finishes derive it)
-- whose window_end is NULL or <= @slot_end (a digest claim also skips rows created 7 or more days
-- before the claim: claim time is the retention boundary, a row the claim owns is never expired
-- afterwards), taking each row with a plain
-- FOR UPDATE (never SKIP LOCKED: a claim must not leave an eligible row behind). Returns the claim
-- id, its attempt number, claimed_at and the owned row ids (an empty array when nothing was owned).
-- The ownership UPDATE joins the claim through FROM c, so with no claim row it touches nothing.
-- Never rewrite it as SET summary_claim_id = (SELECT id FROM c): that scalar is NULL without a
-- claim and the UPDATE would still run.
WITH c AS (
    INSERT INTO slack_scheduled_sends AS s (user_id, kind, slot, state, attempts, owner_instance)
    VALUES (@user_id::uuid, @kind::text, @slot::text, 'claimed', 1, @boot::uuid)
    ON CONFLICT (user_id, kind, slot) DO UPDATE SET
        state = 'claimed',
        attempts = s.attempts + 1,
        owner_instance = EXCLUDED.owner_instance,
        claimed_at = now(),
        send_started_at = NULL,
        listed_decisions = '{}',
        overflow_reported = 0,
        overflow_item_id = NULL
    WHERE s.state = 'failed_definite' AND s.attempts < 3
    RETURNING s.id, s.attempts, s.claimed_at
), o AS (
    UPDATE slack_deferred_items d SET summary_claim_id = c.id
    FROM c
    WHERE d.id IN (
        SELECT x.id FROM slack_deferred_items x
        WHERE x.user_id = @user_id::uuid AND x.route = CASE @kind::text WHEN 'digest' THEN 'digest' ELSE 'quiet' END
          AND x.consumed_at IS NULL AND x.summary_claim_id IS NULL
          AND x.class NOT IN ('decision', 'overflow')
          AND (x.window_end IS NULL OR x.window_end <= @slot_end::timestamptz)
          AND (@kind::text <> 'digest' OR x.created_at >= now() - interval '7 days')
        ORDER BY x.created_at
        FOR UPDATE
    )
    RETURNING d.id
)
SELECT c.id AS claim_id, c.attempts, c.claimed_at,
       COALESCE((SELECT array_agg(o.id) FROM o), '{}')::uuid[] AS owned_ids
FROM c;

-- name: ListSlackOwnedItems :many
-- What a claimed send renders: the rows the claim owns (unconsumed, in creation order) followed by
-- the owner's unconsumed overflow row(s) of the claim's route that count a positive number of
-- dropped rows (folded is the count). The overflow row is read, never owned: the caller reports
-- the count it saw AND the row's id through MarkSlackSendStarted, and only that much is subtracted
-- from that exact row at the finish. A digest counter whose oldest counted notice is 7 or more days
-- old is not rendered (the gated sweep deletes it).
SELECT o.id, o.run_id, o.class, o.item_key, o.route, o.kind, o.window_end, o.folded, o.created_at
FROM (
    SELECT d.id, d.run_id, d.class, d.item_key, d.route, d.kind, d.window_end, d.folded, d.created_at
    FROM slack_deferred_items d
    WHERE d.summary_claim_id = @claim_id::uuid AND d.consumed_at IS NULL
    UNION ALL
    SELECT v.id, v.run_id, v.class, v.item_key, v.route, v.kind, v.window_end, v.folded, v.created_at
    FROM slack_scheduled_sends s
    JOIN slack_deferred_items v ON v.user_id = s.user_id AND v.class = 'overflow'
                               AND v.consumed_at IS NULL AND v.folded > 0
                               AND v.route = CASE s.kind WHEN 'digest' THEN 'digest' ELSE 'quiet' END
                               AND NOT (v.route = 'digest' AND v.created_at < now() - interval '7 days')
    WHERE s.id = @claim_id::uuid
) o
ORDER BY (o.class = 'overflow'), o.created_at, o.id;

-- name: ListSlackSummaryDecisions :many
-- The decision rows a quiet summary lists for one owner: route 'quiet' decisions that are pending,
-- or anchored with summarized_at NULL, deferred in a window that ended at or before @slot_end (a
-- NULL window_end counts). The caller revalidates each by the run's current state.
SELECT d.*
FROM slack_deferred_items d
WHERE d.user_id = @user_id::uuid AND d.class = 'decision' AND d.route = 'quiet'
  AND ((d.decision_state = 'pending' AND d.consumed_at IS NULL)
       OR (d.decision_state = 'anchored' AND d.summarized_at IS NULL))
  AND (d.window_end IS NULL OR d.window_end <= @slot_end::timestamptz)
ORDER BY d.created_at, d.id;

-- name: GetSlackScheduledSend :one
-- One claim row by its (user, kind, slot) identity. No row (pgx.ErrNoRows) = the slot was never
-- claimed.
SELECT * FROM slack_scheduled_sends
WHERE user_id = @user_id::uuid AND kind = @kind::text AND slot = @slot::text;

-- name: GetSlackSummaryNotificationTitle :one
-- The stored Slack render title of one of the owner's notifications, for the line a summary
-- prints for a deferred notification: empty when the notification carries no stored render (only
-- durable kinds do). Reads the title ALONE, never the payload or the render body. Owner-scoped:
-- another user's id reads as no row. No row (pgx.ErrNoRows) = the notification was pruned.
SELECT COALESCE(n.slack_render ->> 'title', '')::text AS title
FROM notifications n
WHERE n.id = @id::uuid AND n.user_id = @user_id::uuid;

-- name: MarkSlackSendStarted :execrows
-- claimed -> sending, committed BEFORE the Slack call, fenced on this boot id; records what the
-- rendered message carries (the decision rows it lists, the overflow count and the id of the
-- overflow row that count was read from; NULL id only with a zero count). Returns the rows
-- changed: 0 = the claim moved (recovery resolved it, another owner holds it): the caller aborts
-- With @fence_digest (the digest path only; a quiet summary passes false), the transition is also
-- fenced on the owner's digest settings the caller last read: digest_at, digest_set_at and the
-- fenced Slack zone (the GetSlackNotifyContext CASE) must still equal @fence_digest_at,
-- @fence_digest_set_at and @fence_tz. The settings and user rows are locked FOR SHARE (settings
-- first, the documented lock order), so a save cannot commit between the check and the write. A
-- mismatch changes nothing; the caller then releases the claim unsent.
-- without posting.
WITH pf AS (
    SELECT p.user_id
    FROM slack_scheduled_sends fs
    JOIN slack_notify_prefs p ON p.user_id = fs.user_id
    JOIN users u ON u.id = fs.user_id
    WHERE fs.id = @id::uuid AND @fence_digest::boolean
      AND p.digest_at IS NOT DISTINCT FROM sqlc.narg('fence_digest_at')::time
      AND p.digest_set_at IS NOT DISTINCT FROM sqlc.narg('fence_digest_set_at')::timestamptz
      AND COALESCE(CASE WHEN u.slack_tz_for_id = u.slack_resolved_id AND u.slack_link_confirmed_at IS NOT NULL
                        THEN u.slack_tz END, '') = @fence_tz::text
    FOR SHARE OF p, u
)
UPDATE slack_scheduled_sends
SET state = 'sending', send_started_at = now(),
    listed_decisions = COALESCE(@listed_decisions::uuid[], '{}'::uuid[]), overflow_reported = @overflow_reported::int,
    overflow_item_id = sqlc.narg('overflow_item_id')::uuid
WHERE id = @id::uuid AND state = 'claimed' AND owner_instance = @boot::uuid
  AND (NOT @fence_digest::boolean OR EXISTS (SELECT 1 FROM pf));

-- name: FinishSlackSendSkipped :one
-- claimed -> skipped_empty or skipped_late (@state), fenced on the claim id, boot id and the
-- claimed state. The owned rows are consumed (consumed_at, consumed_by) when @release is false and
-- released (summary_claim_id NULL, no failure stamped) when it is true: a late digest releases its
-- rows so the next digest can carry them. Returns fenced (0 or 1), consumed and released counts.
-- With @fence_digest (the digest path only; a quiet summary passes false), the transition is also
-- fenced on the owner's digest settings the caller last read: digest_at, digest_set_at and the
-- fenced Slack zone (the GetSlackNotifyContext CASE) must still equal @fence_digest_at,
-- @fence_digest_set_at and @fence_tz. The settings and user rows are locked FOR SHARE (settings
-- first, the documented lock order), so a save cannot commit between the check and the write. A
-- mismatch changes nothing; the caller then releases the claim unsent.
WITH pf AS (
    SELECT p.user_id
    FROM slack_scheduled_sends fs
    JOIN slack_notify_prefs p ON p.user_id = fs.user_id
    JOIN users u ON u.id = fs.user_id
    WHERE fs.id = @id::uuid AND @fence_digest::boolean
      AND p.digest_at IS NOT DISTINCT FROM sqlc.narg('fence_digest_at')::time
      AND p.digest_set_at IS NOT DISTINCT FROM sqlc.narg('fence_digest_set_at')::timestamptz
      AND COALESCE(CASE WHEN u.slack_tz_for_id = u.slack_resolved_id AND u.slack_link_confirmed_at IS NOT NULL
                        THEN u.slack_tz END, '') = @fence_tz::text
    FOR SHARE OF p, u
), f AS (
    UPDATE slack_scheduled_sends s SET state = @state::text
    WHERE s.id = @id::uuid AND s.owner_instance = @boot::uuid AND s.state = 'claimed'
      AND @state::text IN ('skipped_empty', 'skipped_late')
      AND (NOT @fence_digest::boolean OR EXISTS (SELECT 1 FROM pf))
    RETURNING s.id
), con AS (
    UPDATE slack_deferred_items d SET consumed_at = now(), consumed_by = f.id
    FROM f
    WHERE d.summary_claim_id = f.id AND d.consumed_at IS NULL AND NOT @release::boolean
    RETURNING d.id
), rel AS (
    UPDATE slack_deferred_items d SET summary_claim_id = NULL
    FROM f
    WHERE d.summary_claim_id = f.id AND d.consumed_at IS NULL AND @release::boolean
    RETURNING d.id
)
SELECT (SELECT count(*) FROM f)::int AS fenced,
       (SELECT count(*) FROM con)::int AS consumed,
       (SELECT count(*) FROM rel)::int AS released;

-- name: FinishSlackSendFailedBeforeCall :one
-- claimed -> failed_definite for any error before the Slack call (no call can have started):
-- releases the owned rows unchanged (no failure stamped), fenced on the claim id, boot id and the
-- claimed state. Returns fenced (0 or 1) and released counts.
WITH f AS (
    UPDATE slack_scheduled_sends s SET state = 'failed_definite'
    WHERE s.id = @id::uuid AND s.owner_instance = @boot::uuid AND s.state = 'claimed'
    RETURNING s.id
), rel AS (
    UPDATE slack_deferred_items d SET summary_claim_id = NULL
    FROM f
    WHERE d.summary_claim_id = f.id AND d.consumed_at IS NULL
    RETURNING d.id
)
SELECT (SELECT count(*) FROM f)::int AS fenced, (SELECT count(*) FROM rel)::int AS released;

-- name: FinishSlackSendPosted :one
-- sending -> posted (sent_at = now()), fenced on the claim id, boot id and the sending state. In the
-- same statement: the owned rows are consumed (consumed_by = the claim), the decision rows the
-- message listed (listed_decisions) get summarized_at, and the reported overflow count is
-- subtracted (floor 0) from the overflow row the message READ (overflow_item_id), and only while
-- that row is still the owner's unconsumed overflow row of the claim's route: a counter deleted and
-- replaced while the send was in flight is never decremented by the earlier report. Returns
-- fenced (0 or 1), consumed and summarized counts.
WITH f AS (
    UPDATE slack_scheduled_sends s SET state = 'posted', sent_at = now()
    WHERE s.id = @id::uuid AND s.owner_instance = @boot::uuid AND s.state = 'sending'
    RETURNING s.id, s.user_id, s.kind, s.listed_decisions, s.overflow_reported, s.overflow_item_id
), con AS (
    UPDATE slack_deferred_items d SET consumed_at = now(), consumed_by = f.id
    FROM f
    WHERE d.summary_claim_id = f.id AND d.consumed_at IS NULL
    RETURNING d.id
), summ AS (
    UPDATE slack_deferred_items d SET summarized_at = now()
    FROM f
    WHERE d.user_id = f.user_id AND d.class = 'decision' AND d.id = ANY (f.listed_decisions)
      AND d.summarized_at IS NULL
    RETURNING d.id
), ov AS (
    UPDATE slack_deferred_items d SET folded = GREATEST(d.folded - f.overflow_reported, 0)
    FROM f
    WHERE d.id = f.overflow_item_id AND d.user_id = f.user_id AND d.class = 'overflow' AND d.consumed_at IS NULL
      AND d.route = CASE f.kind WHEN 'digest' THEN 'digest' ELSE 'quiet' END AND f.overflow_reported > 0
    RETURNING d.id
)
SELECT (SELECT count(*) FROM f)::int AS fenced,
       (SELECT count(*) FROM con)::int AS consumed,
       (SELECT count(*) FROM summ)::int AS summarized;

-- name: FinishSlackSendAmbiguous :one
-- sending -> ambiguous (the outcome is unknown and is never retried): the same row effects as
-- FinishSlackSendPosted (consume the owned rows, summarize the listed decisions, subtract the
-- reported overflow count from the row it read, same validating predicate) without sent_at, because a lost summary is recoverable and a duplicate
-- is not. Fenced on the claim id, boot id and the sending state. Returns fenced, consumed and
-- summarized counts.
WITH f AS (
    UPDATE slack_scheduled_sends s SET state = 'ambiguous'
    WHERE s.id = @id::uuid AND s.owner_instance = @boot::uuid AND s.state = 'sending'
    RETURNING s.id, s.user_id, s.kind, s.listed_decisions, s.overflow_reported, s.overflow_item_id
), con AS (
    UPDATE slack_deferred_items d SET consumed_at = now(), consumed_by = f.id
    FROM f
    WHERE d.summary_claim_id = f.id AND d.consumed_at IS NULL
    RETURNING d.id
), summ AS (
    UPDATE slack_deferred_items d SET summarized_at = now()
    FROM f
    WHERE d.user_id = f.user_id AND d.class = 'decision' AND d.id = ANY (f.listed_decisions)
      AND d.summarized_at IS NULL
    RETURNING d.id
), ov AS (
    UPDATE slack_deferred_items d SET folded = GREATEST(d.folded - f.overflow_reported, 0)
    FROM f
    WHERE d.id = f.overflow_item_id AND d.user_id = f.user_id AND d.class = 'overflow' AND d.consumed_at IS NULL
      AND d.route = CASE f.kind WHEN 'digest' THEN 'digest' ELSE 'quiet' END AND f.overflow_reported > 0
    RETURNING d.id
)
SELECT (SELECT count(*) FROM f)::int AS fenced,
       (SELECT count(*) FROM con)::int AS consumed,
       (SELECT count(*) FROM summ)::int AS summarized;

-- name: FinishSlackSendFailedDefinite :one
-- sending -> failed_definite (Slack definitely did not accept the message): releases the owned
-- rows and stamps the failure on them (attempts + 1, last_failed_at, first_failed_at kept or
-- set); the overflow row is untouched. Fenced on the claim id, boot id and the sending state.
-- Returns fenced (0 or 1) and released counts.
WITH f AS (
    UPDATE slack_scheduled_sends s SET state = 'failed_definite'
    WHERE s.id = @id::uuid AND s.owner_instance = @boot::uuid AND s.state = 'sending'
    RETURNING s.id
), rel AS (
    UPDATE slack_deferred_items d
    SET summary_claim_id = NULL, attempts = d.attempts + 1, last_failed_at = now(),
        first_failed_at = COALESCE(d.first_failed_at, now())
    FROM f
    WHERE d.summary_claim_id = f.id AND d.consumed_at IS NULL
    RETURNING d.id
)
SELECT (SELECT count(*) FROM f)::int AS fenced, (SELECT count(*) FROM rel)::int AS released;

-- name: ReleaseSlackSendUnsent :one
-- claimed|sending -> failed_definite for a send that made no Slack request: the in-poster pacer
-- REFUSED it (sending), or a quiet window opened while it waited for the channel (still claimed).
-- The attempt is given back (attempts - 1, floor 0) and the owned rows are released with no failure
-- stamped, so neither burns an attempt. Fenced on the claim id, boot id and those two states.
-- Returns fenced (0 or 1) and released counts.
WITH f AS (
    UPDATE slack_scheduled_sends s SET state = 'failed_definite', attempts = GREATEST(s.attempts - 1, 0)
    WHERE s.id = @id::uuid AND s.owner_instance = @boot::uuid AND s.state IN ('claimed', 'sending')
    RETURNING s.id
), rel AS (
    UPDATE slack_deferred_items d SET summary_claim_id = NULL
    FROM f
    WHERE d.summary_claim_id = f.id AND d.consumed_at IS NULL
    RETURNING d.id
)
SELECT (SELECT count(*) FROM f)::int AS fenced, (SELECT count(*) FROM rel)::int AS released;

-- name: RecoverSlackSends :one
-- Resolve in-flight claims that no live sender holds, on the DATABASE clock: claims of another boot
-- id (a previous API process), or of this boot whose COALESCE(send_started_at, claimed_at) is older
-- than @stale_secs. A claimed row becomes failed_definite (no call can have started) and its rows are
-- released; a sending row becomes ambiguous (a call may have been made) with the posted/ambiguous
-- row effects: the owned rows are consumed, the listed decisions get summarized_at, and the
-- reported overflow count is subtracted (floor 0) from the overflow row the send read
-- (overflow_item_id; a claim written before that column existed, which has none, targets the
-- owner's current unconsumed overflow row of the send's route), summed per target row when several
-- sends are recovered together (the GROUP BY is required: an UPDATE ... FROM applies only one of
-- two source rows for the same target), and only while that row is still the owner's unconsumed
-- overflow row of the send's route. Returns how many claims moved to each state and how many rows
-- were released and consumed.
WITH stale AS MATERIALIZED (
    SELECT s.id, s.state, s.user_id, s.kind, s.listed_decisions, s.overflow_reported, s.overflow_item_id
    FROM slack_scheduled_sends s
    WHERE s.state IN ('claimed', 'sending')
      AND (s.owner_instance IS DISTINCT FROM @boot::uuid
           OR COALESCE(s.send_started_at, s.claimed_at) < now() - make_interval(secs => @stale_secs::int4))
    FOR UPDATE OF s
), cl AS (
    UPDATE slack_scheduled_sends s SET state = 'failed_definite'
    FROM stale st
    WHERE s.id = st.id AND st.state = 'claimed'
    RETURNING s.id
), am AS (
    UPDATE slack_scheduled_sends s SET state = 'ambiguous'
    FROM stale st
    WHERE s.id = st.id AND st.state = 'sending'
    RETURNING s.id
), rel AS (
    UPDATE slack_deferred_items d SET summary_claim_id = NULL
    FROM cl
    WHERE d.summary_claim_id = cl.id AND d.consumed_at IS NULL
    RETURNING d.id
), con AS (
    UPDATE slack_deferred_items d SET consumed_at = now(), consumed_by = am.id
    FROM am
    WHERE d.summary_claim_id = am.id AND d.consumed_at IS NULL
    RETURNING d.id
), summ AS (
    UPDATE slack_deferred_items d SET summarized_at = now()
    FROM stale st JOIN am ON am.id = st.id
    WHERE d.user_id = st.user_id AND d.class = 'decision' AND d.id = ANY (st.listed_decisions)
      AND d.summarized_at IS NULL
    RETURNING d.id
), tgt AS (
    SELECT COALESCE(st.overflow_item_id, cur.id) AS target_id, st.user_id,
           CASE st.kind WHEN 'digest' THEN 'digest' ELSE 'quiet' END AS route, st.overflow_reported
    FROM stale st JOIN am ON am.id = st.id
    LEFT JOIN slack_deferred_items cur ON st.overflow_item_id IS NULL AND cur.user_id = st.user_id
                                      AND cur.consumed_at IS NULL
                                      AND cur.item_key = 'overflow:' || CASE st.kind WHEN 'digest' THEN 'digest' ELSE 'quiet' END
    WHERE st.overflow_reported > 0
), ov AS (
    UPDATE slack_deferred_items d SET folded = GREATEST(d.folded - sub.n, 0)
    FROM (
        SELECT t.target_id, t.user_id, t.route, sum(t.overflow_reported)::int AS n
        FROM tgt t WHERE t.target_id IS NOT NULL
        GROUP BY t.target_id, t.user_id, t.route
    ) sub
    WHERE d.id = sub.target_id AND d.user_id = sub.user_id AND d.class = 'overflow'
      AND d.route = sub.route AND d.consumed_at IS NULL
    RETURNING d.id
)
SELECT (SELECT count(*) FROM cl)::int AS failed_definite,
       (SELECT count(*) FROM am)::int AS ambiguous,
       (SELECT count(*) FROM rel)::int AS released,
       (SELECT count(*) FROM con)::int AS consumed;

-- name: DeleteConsumedSlackDeferredItems :execrows
-- Retention, part one: delete up to @lim rows consumed more than 7 days ago, EXCEPT anchored
-- decision rows with summarized_at NULL of deliverable owners (a summary may still list them). The
-- victims are selected FOR UPDATE SKIP LOCKED. Returns the rows deleted; the caller repeats while
-- it fills the limit. The victim list is a MATERIALIZED CTE so the LIMIT and the row locks are
-- evaluated exactly once, however the planner joins it.
WITH v AS MATERIALIZED (
    SELECT x.id FROM slack_deferred_items x
    JOIN users u ON u.id = x.user_id
    WHERE x.consumed_at IS NOT NULL AND x.consumed_at < now() - interval '7 days'
      AND NOT (x.class = 'decision' AND x.decision_state = 'anchored' AND x.summarized_at IS NULL
               AND u.is_active = true AND u.slack_notify = true
               AND u.slack_link_confirmed_at IS NOT NULL AND u.slack_resolved_id IS NOT NULL)
    ORDER BY x.consumed_at
    LIMIT @lim::int
    FOR UPDATE OF x SKIP LOCKED
)
DELETE FROM slack_deferred_items d
USING v
WHERE d.id = v.id;

-- name: DeleteExpiredSlackDeferredItems :execrows
-- Retention, part two: delete up to @lim UNCONSUMED, UNOWNED, non-decision rows that expired: older
-- than 7 days for an owner who is currently undeliverable, or whose first_failed_at is more than 7
-- days old. A row a send owns (summary_claim_id set) and every decision row are never deleted
-- here: a pending decision is deleted only after it is consumed. Two more arms (PRD #4850 M2): an
-- unowned, unconsumed DIGEST notice created 7 or more days ago is deleted whatever the owner's
-- state (digest retention; the in-app notification remains), and, only with @include_overflow, so is
-- a digest overflow counter whose oldest counted notice is that old. Overflow rows (every route) are
-- candidates ONLY when @include_overflow is true: the caller passes true only after a recovery pass
-- has succeeded in this process, because deleting a counter while a legacy claim (no
-- overflow_item_id) is unrecovered would let that claim's recovery subtract from a replacement. The
-- overflow filter sits inside the victim selection, so counters never use up the LIMIT when it is
-- false. The victims are selected FOR UPDATE
-- SKIP LOCKED (a MATERIALIZED CTE, so the LIMIT and the locks are evaluated once). Returns the rows
-- deleted.
WITH v AS MATERIALIZED (
    SELECT x.id FROM slack_deferred_items x
    JOIN users u ON u.id = x.user_id
    WHERE x.consumed_at IS NULL AND x.summary_claim_id IS NULL AND x.class <> 'decision'
      AND (@include_overflow::boolean OR x.class <> 'overflow')
      AND ((x.created_at < now() - interval '7 days'
            AND NOT (u.is_active = true AND u.slack_notify = true
                     AND u.slack_link_confirmed_at IS NOT NULL AND u.slack_resolved_id IS NOT NULL))
           OR x.first_failed_at < now() - interval '7 days'
           OR (x.route = 'digest' AND x.created_at < now() - interval '7 days'))
    ORDER BY x.created_at
    LIMIT @lim::int
    FOR UPDATE OF x SKIP LOCKED
)
DELETE FROM slack_deferred_items d
USING v
WHERE d.id = v.id AND d.consumed_at IS NULL AND d.summary_claim_id IS NULL;
