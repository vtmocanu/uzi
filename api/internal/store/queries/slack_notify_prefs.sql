-- name: GetSlackNotifyPrefs :one
-- The owner's saved Slack notification preferences (PRD #4849). No row (pgx.ErrNoRows) means the
-- defaults: every class pings.
SELECT * FROM slack_notify_prefs WHERE user_id = @user_id;

-- name: UpsertSlackNotifyPrefs :one
-- Create or partially update the owner's preferences (PRD #4849). A NULL class argument means
-- "leave that class as it is": on insert it takes the column default ('ping'), on conflict it
-- keeps the stored value. EXCLUDED is deliberately NOT used: it would carry the insert's
-- defaulted 'ping' and silently reset a class the caller omitted. The ::text casts make sqlc
-- type each narg as pgtype.Text rather than interface{}.
INSERT INTO slack_notify_prefs (user_id, outcome, progress, health, automation)
VALUES (
    @user_id,
    COALESCE(sqlc.narg('outcome')::text, 'ping'),
    COALESCE(sqlc.narg('progress')::text, 'ping'),
    COALESCE(sqlc.narg('health')::text, 'ping'),
    COALESCE(sqlc.narg('automation')::text, 'ping')
)
ON CONFLICT (user_id) DO UPDATE SET
    outcome    = COALESCE(sqlc.narg('outcome')::text, slack_notify_prefs.outcome),
    progress   = COALESCE(sqlc.narg('progress')::text, slack_notify_prefs.progress),
    health     = COALESCE(sqlc.narg('health')::text, slack_notify_prefs.health),
    automation = COALESCE(sqlc.narg('automation')::text, slack_notify_prefs.automation),
    updated_at = now()
RETURNING *;
