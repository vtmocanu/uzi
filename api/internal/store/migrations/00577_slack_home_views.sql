-- +goose Up

-- PRD #4848: the Slack App Home dashboard's revocation ledger. One row per (install, Slack user)
-- whose Home may currently show run data. The migration number is a draft: it is renumbered
-- above the live head at landing. New relations only, so nothing here locks an existing table.
--
-- The invariant the table carries: if Slack may display run data for a Slack user under an
-- install, the row for that pair has has_run_data = true. The row is therefore an
-- over-approximation of what Slack shows, never an under-approximation: it is written (and
-- committed) BEFORE a populated view is sent, and only a definite clear may lower it.
--
--   install_key        "<enterprise_id>|<team_id>|<app_id>" of the bot token the view was sent with.
--   user_id            the uzi user the Home was rendered for. No foreign key: a deleted user's row
--                      must survive so the Home it may still show is cleared.
--   link_generation    fn_slack_link_generation() of the link the Home was rendered under.
--   has_run_data       Slack may show run data for this pair.
--   pending_publish    the latest populated request's outcome is unknown (neither applied nor
--                      definitely rejected).
--   ambiguous_until    sticky hold for every earlier ambiguous request: the row stays populated
--                      until this passes, whatever later definite publishes happened.
--   publish_seq        bumped by every populated fence; settle and clear writes match on it.
--   published_at       the fence's database time (no default: the fence sets it).
--   latest_send_at     published_at plus the send window; no send of this seq starts later.
--   last_clear_at      database time read before the last acknowledged empty view was sent; NULL
--                      after every populated fence.
--   checked_at         when the recheck sweep last examined the row; NULL = never.
--   clear_attempts     failed empty-view attempts since the last populated fence or clear.
CREATE TABLE slack_home_views (
    install_key     text        NOT NULL,
    slack_user_id   text        NOT NULL,
    user_id         uuid        NOT NULL,
    link_generation text        NOT NULL,
    has_run_data    boolean     NOT NULL DEFAULT true,
    pending_publish boolean     NOT NULL DEFAULT true,
    ambiguous_until timestamptz,
    publish_seq     bigint      NOT NULL DEFAULT 1,
    published_at    timestamptz NOT NULL,
    latest_send_at  timestamptz NOT NULL,
    last_clear_at   timestamptz,
    checked_at      timestamptz,
    clear_attempts  integer     NOT NULL DEFAULT 0,
    PRIMARY KEY (install_key, slack_user_id)
);

-- The recheck sweep's work set (ClaimSlackHomeRecheck): only rows that may still show run data.
CREATE INDEX slack_home_views_recheck_idx ON slack_home_views (install_key, checked_at NULLS FIRST, slack_user_id)
    WHERE has_run_data;

-- An owner's populated Homes (ListSlackHomeViewsForOwner), for a link change by uzi user.
CREATE INDEX slack_home_views_owner_idx ON slack_home_views (install_key, user_id)
    WHERE has_run_data;

-- The identity of one confirmation of a Slack link: the resolved Slack id plus the confirmation
-- time in microseconds since the epoch. Exact and independent of the session TimeZone. It cannot
-- drift under a still-confirmed link, because ConfirmUserSlackLink sets slack_link_confirmed_at
-- only WHERE it IS NULL. NULL for an unconfirmed link, which no ledger fence accepts.
-- +goose StatementBegin
CREATE FUNCTION fn_slack_link_generation(resolved_id text, confirmed_at timestamptz) RETURNS text
    LANGUAGE sql STABLE AS $$
    SELECT resolved_id || '|' || (extract(epoch FROM confirmed_at) * 1000000)::bigint::text
$$;
-- +goose StatementEnd

-- +goose Down
-- Rolling back forgets which Homes may show run data. Precondition: the query
--   SELECT count(*) FROM slack_home_views WHERE has_run_data
-- must return 0 first. The publisher's recheck lowers a row only for a Home whose link ended or
-- changed; a Home whose link is still current legitimately shows its owner's runs, so its row stays
-- counted and the recheck leaves it alone. End those links first (a link that ends empties its
-- Home), or accept that those Homes keep their last view in Slack after the rollback: this ledger
-- was the only record of them and the older code never clears a Home. See "Rolling back uzi" in
-- docs/slack.md.
DROP FUNCTION IF EXISTS fn_slack_link_generation(text, timestamptz);
DROP INDEX IF EXISTS slack_home_views_owner_idx;
DROP INDEX IF EXISTS slack_home_views_recheck_idx;
DROP TABLE IF EXISTS slack_home_views;
