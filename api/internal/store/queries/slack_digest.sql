-- Slack daily digest reads (PRD #4850 M2): the scheduler's owner scan and the digest's data
-- sections. Reads only: the claim, ownership, finish and recovery statements are in slack_quiet.sql.

-- name: ListSlackDigestOwners :many
-- One keyset page of the DELIVERABLE owners (the GetSlackDeliveryForUser predicate: is_active,
-- slack_notify, a confirmed link and a resolved id) that have a digest time, ordered by user id,
-- for the digest scheduler's due test. The caller passes the last user id it saw as @after (the
-- zero uuid for the first page) and reads pages until one comes back short; the page size is the
-- only limit, and the due test runs in Go over every page, so no owner is dropped by a LIMIT that
-- came before it.
-- Per owner it returns what the due test needs without a second read: digest_at, digest_set_at, the
-- quiet window (the digest is not held by it, the caller decides), the fenced Slack zone (the
-- GetSlackNotifyContext CASE: the cached zone only while it was fetched for the current resolved id
-- AND the link is confirmed, else ''), the zone fetch bookkeeping, the latest RECORDED digest slot
-- (the maximum slot of any digest send row, whatever its state; '' = none), whether a digest
-- send is in flight (claimed or sending), and the owner's digest send rows whose slot is a UTC date
-- from three days before to one day after today's UTC date, as three parallel arrays ordered by slot:
-- slots (YYYY-MM-DD text), states and attempts.
SELECT
    p.user_id AS user_id,
    p.digest_at AS digest_at,
    p.digest_set_at AS digest_set_at,
    p.quiet_start AS quiet_start,
    p.quiet_end AS quiet_end,
    COALESCE(CASE WHEN u.slack_tz_for_id = u.slack_resolved_id AND u.slack_link_confirmed_at IS NOT NULL
                  THEN u.slack_tz END, '')::text AS fenced_tz,
    u.slack_tz_fetched_at AS slack_tz_fetched_at,
    u.slack_tz_for_id AS slack_tz_for_id,
    u.slack_resolved_id AS slack_resolved_id,
    u.slack_link_confirmed_at AS slack_link_confirmed_at,
    COALESCE((SELECT max(s.slot) FROM slack_scheduled_sends s
               WHERE s.user_id = p.user_id AND s.kind = 'digest'), '')::text AS latest_slot,
    (EXISTS (SELECT 1 FROM slack_scheduled_sends s
              WHERE s.user_id = p.user_id AND s.kind = 'digest' AND s.state IN ('claimed', 'sending')))::boolean AS inflight,
    COALESCE((SELECT array_agg(s.slot ORDER BY s.slot) FROM slack_scheduled_sends s
               WHERE s.user_id = p.user_id AND s.kind = 'digest'
                 AND s.slot BETWEEN to_char((now() AT TIME ZONE 'UTC')::date - 3, 'YYYY-MM-DD')
                                AND to_char((now() AT TIME ZONE 'UTC')::date + 1, 'YYYY-MM-DD')),
             '{}')::text[] AS slots,
    COALESCE((SELECT array_agg(s.state ORDER BY s.slot) FROM slack_scheduled_sends s
               WHERE s.user_id = p.user_id AND s.kind = 'digest'
                 AND s.slot BETWEEN to_char((now() AT TIME ZONE 'UTC')::date - 3, 'YYYY-MM-DD')
                                AND to_char((now() AT TIME ZONE 'UTC')::date + 1, 'YYYY-MM-DD')),
             '{}')::text[] AS states,
    COALESCE((SELECT array_agg(s.attempts ORDER BY s.slot) FROM slack_scheduled_sends s
               WHERE s.user_id = p.user_id AND s.kind = 'digest'
                 AND s.slot BETWEEN to_char((now() AT TIME ZONE 'UTC')::date - 3, 'YYYY-MM-DD')
                                AND to_char((now() AT TIME ZONE 'UTC')::date + 1, 'YYYY-MM-DD')),
             '{}')::int[] AS attempts
FROM slack_notify_prefs p
JOIN users u ON u.id = p.user_id AND u.id > @after::uuid
            AND u.is_active = true AND u.slack_notify = true
            AND u.slack_link_confirmed_at IS NOT NULL AND u.slack_resolved_id IS NOT NULL
WHERE p.digest_at IS NOT NULL AND p.user_id > @after::uuid
ORDER BY p.user_id
LIMIT @page::int;

-- name: GetSlackDigestCutoff :one
-- The data cutoff of the next digest: claimed_at of the owner's latest POSTED digest. The Scheduled
-- section's fires start exactly here (no lag). Only the Finished-runs window is lagged: its previous
-- window ended digestWindowLag before this claimed_at, so the caller subtracts the same lag to start
-- the next runs window there. No row (pgx.ErrNoRows) = no digest was ever posted (the caller falls
-- back to 24 hours).
SELECT s.claimed_at
FROM slack_scheduled_sends s
WHERE s.user_id = @user_id::uuid AND s.kind = 'digest' AND s.state = 'posted'
ORDER BY s.claimed_at DESC, s.id DESC
LIMIT 1;

-- name: ListSlackDigestFinishedRuns :many
-- The "Finished since the last digest" rows: the owner's terminal runs whose end time falls in
-- (@after, @upto], newest first, at most 11 (the section shows 10 and "N more"). The end time is
-- COALESCE(finished_at, status_since), the expression runs_user_terminal_end_idx is built on, and a
-- terminal run with a NULL finished_at is excluded. The kind filter is ListRunsForUser's (the
-- Runs page's), so a chat, judge, cross-check or eval run never reaches the digest. Reads display
-- fields only: no plan, description, log or prompt text beyond the run's own title.
SELECT r.id, r.kind, r.status, r.issue_title, r.issue_iid, r.mr_web_url,
       rp.path_with_namespace AS repo_path,
       COALESCE(r.finished_at, r.status_since)::timestamptz AS ended_at
FROM runs r
LEFT JOIN repos rp ON rp.id = r.repo_id
WHERE r.user_id = @user_id::uuid
  AND r.status IN ('completed', 'failed', 'cancelled')
  AND r.finished_at IS NOT NULL
  AND r.kind NOT IN ('chat', 'judge', 'cross_check', 'eval_trial', 'eval_grade', 'eval_holdout')
  AND COALESCE(r.finished_at, r.status_since) > @after::timestamptz
  AND COALESCE(r.finished_at, r.status_since) <= @upto::timestamptz
ORDER BY COALESCE(r.finished_at, r.status_since) DESC, r.id DESC
LIMIT 11;

-- name: CountSlackDigestFinishedRuns :one
-- How many runs ListSlackDigestFinishedRuns' window holds, capped at 1000 (the "N more" figure; a
-- count of exactly 1000 means "1000 or more"). Same predicate.
SELECT count(*)::int AS n FROM (
    SELECT 1
    FROM runs r
    WHERE r.user_id = @user_id::uuid
      AND r.status IN ('completed', 'failed', 'cancelled')
      AND r.finished_at IS NOT NULL
      AND r.kind NOT IN ('chat', 'judge', 'cross_check', 'eval_trial', 'eval_grade', 'eval_holdout')
      AND COALESCE(r.finished_at, r.status_since) > @after::timestamptz
      AND COALESCE(r.finished_at, r.status_since) <= @upto::timestamptz
    LIMIT 1000
) capped;

-- name: ListSlackDigestScheduleFires :many
-- The "Scheduled" section's fires: the owner's ENABLED schedules whose persisted last fire happened
-- in (@after, @upto], oldest fire first. last_fire is read, never last_fired_at, so a fire that was
-- HELD (last_fire written, last_fired_at unchanged, apitypes.LastFire) is included. Returns the
-- schedule's id, catalog slug, target, issue number, repo path and the last_fire document; never
-- the prompt, guidance or labels of the schedule.
SELECT rs.id, rs.catalog_slug, rs.target, rs.issue_iid,
       rp.path_with_namespace AS repo_path, rs.last_fire
FROM run_schedules rs
JOIN repos rp ON rp.id = rs.repo_id
WHERE rs.user_id = @user_id::uuid
  AND rs.enabled
  AND (rs.last_fire ->> 'fired_at')::timestamptz > @after::timestamptz
  AND (rs.last_fire ->> 'fired_at')::timestamptz <= @upto::timestamptz
ORDER BY (rs.last_fire ->> 'fired_at')::timestamptz, rs.id;
