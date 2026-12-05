-- name: GetSlackNotifyPrefs :one
-- The owner's saved Slack notification preferences (PRD #4849). No row (pgx.ErrNoRows) means the
-- defaults: every class pings.
SELECT * FROM slack_notify_prefs WHERE user_id = @user_id;

-- name: UpsertSlackNotifyPrefs :one
-- Create or partially update the owner's preferences (PRD #4849, #4850). A NULL class argument
-- means "leave that class as it is"; quiet hours use an explicit @set_quiet flag because NULL is
-- also a value there (both times NULL = quiet hours off): @set_quiet false keeps the stored pair,
-- true writes @quiet_start/@quiet_end (NULL clears). The daily digest time works the same way:
-- @set_digest false keeps digest_at, true writes @digest_at (NULL turns the digest off).
-- digest_set_at records when the digest time last CHANGED: it is set to now() when a non-NULL
-- @digest_at is written over a DIFFERENT stored value (or none), cleared when the digest is turned
-- off, and left alone when the same value is written again or @set_digest is false. A NULL
-- @decisions_respect_quiet keeps it, and so does a NULL @show_run_details (issue #4952).
--
-- The proposed INSERT row is MERGED from a snapshot of the stored row (the LEFT JOIN), not built
-- from the arguments alone. Postgres validates CHECK constraints on the proposed row before it
-- arbitrates a conflict, so a proposal built from the arguments alone can be refused by a CHECK
-- that spans two columns even though the merged final row satisfies it (the digest_only CHECK:
-- naming only automation = digest_only beside a stored digest time, or only clearing digest_at
-- beside a stored digest_only that the same call moves to ping). The ON CONFLICT arm applies
-- the same merges against the LOCKED row, so a concurrent writer's change is never lost to the
-- snapshot; the final row's CHECKs still apply (a race that would produce an invalid pair is a
-- 23514 the handler maps to a 409). EXCLUDED is deliberately NOT used on the conflict arm: it
-- would carry the proposal's merged snapshot, not the locked row.
-- The ::text casts make sqlc type each narg as pgtype.Text rather than interface{}.
INSERT INTO slack_notify_prefs (user_id, outcome, progress, health, automation,
                                quiet_start, quiet_end, decisions_respect_quiet, digest_at, digest_set_at,
                                show_run_details)
SELECT @user_id::uuid,
       COALESCE(sqlc.narg('outcome')::text, p.outcome, 'ping'),
       COALESCE(sqlc.narg('progress')::text, p.progress, 'ping'),
       COALESCE(sqlc.narg('health')::text, p.health, 'ping'),
       COALESCE(sqlc.narg('automation')::text, p.automation, 'ping'),
       CASE WHEN @set_quiet::boolean THEN sqlc.narg('quiet_start')::time ELSE p.quiet_start END,
       CASE WHEN @set_quiet::boolean THEN sqlc.narg('quiet_end')::time ELSE p.quiet_end END,
       COALESCE(sqlc.narg('decisions_respect_quiet')::boolean, p.decisions_respect_quiet, false),
       CASE WHEN @set_digest::boolean THEN sqlc.narg('digest_at')::time ELSE p.digest_at END,
       CASE WHEN NOT @set_digest::boolean THEN p.digest_set_at
            WHEN sqlc.narg('digest_at')::time IS NULL THEN NULL
            WHEN sqlc.narg('digest_at')::time IS DISTINCT FROM p.digest_at THEN now()
            ELSE p.digest_set_at END,
       COALESCE(sqlc.narg('show_run_details')::boolean, p.show_run_details, false)
FROM (SELECT 1) one
LEFT JOIN slack_notify_prefs p ON p.user_id = @user_id::uuid
ON CONFLICT (user_id) DO UPDATE SET
    outcome    = COALESCE(sqlc.narg('outcome')::text, slack_notify_prefs.outcome),
    progress   = COALESCE(sqlc.narg('progress')::text, slack_notify_prefs.progress),
    health     = COALESCE(sqlc.narg('health')::text, slack_notify_prefs.health),
    automation = COALESCE(sqlc.narg('automation')::text, slack_notify_prefs.automation),
    quiet_start = CASE WHEN @set_quiet::boolean THEN sqlc.narg('quiet_start')::time ELSE slack_notify_prefs.quiet_start END,
    quiet_end   = CASE WHEN @set_quiet::boolean THEN sqlc.narg('quiet_end')::time ELSE slack_notify_prefs.quiet_end END,
    decisions_respect_quiet = COALESCE(sqlc.narg('decisions_respect_quiet')::boolean, slack_notify_prefs.decisions_respect_quiet),
    digest_at = CASE WHEN @set_digest::boolean THEN sqlc.narg('digest_at')::time ELSE slack_notify_prefs.digest_at END,
    digest_set_at = CASE WHEN NOT @set_digest::boolean THEN slack_notify_prefs.digest_set_at
                         WHEN sqlc.narg('digest_at')::time IS NULL THEN NULL
                         WHEN sqlc.narg('digest_at')::time IS DISTINCT FROM slack_notify_prefs.digest_at THEN now()
                         ELSE slack_notify_prefs.digest_set_at END,
    show_run_details = COALESCE(sqlc.narg('show_run_details')::boolean, slack_notify_prefs.show_run_details),
    updated_at = now()
RETURNING *;

-- name: GetSlackShowRunDetails :one
-- The live card writer's own read of the owner's Show run details preference (issue #4952). No row
-- (pgx.ErrNoRows) means the default: compact.
SELECT show_run_details FROM slack_notify_prefs WHERE user_id = @user_id;
