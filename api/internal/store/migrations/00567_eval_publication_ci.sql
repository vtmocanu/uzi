-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE eval_publications
    ADD COLUMN ci_deadline_at timestamptz,
    ADD COLUMN ci_next_poll_at timestamptz,
    ADD COLUMN ci_last_polled_at timestamptz,
    ADD COLUMN ci_poll_count integer NOT NULL DEFAULT 0,
    ADD COLUMN ci_base_drift boolean NOT NULL DEFAULT false;

CREATE INDEX eval_publications_ci_due_idx ON eval_publications (ci_next_poll_at, id)
    WHERE ci_next_poll_at IS NOT NULL AND stage = 'published';

ALTER TABLE eval_trial_checks
    ADD COLUMN observed_pr_id bigint,
    ADD COLUMN observed_source_repository_id bigint,
    ADD COLUMN observed_target_repository_id bigint,
    ADD COLUMN observed_source_ref text;

-- +goose Down
SET LOCAL lock_timeout = '5s';
ALTER TABLE eval_trial_checks
    DROP COLUMN observed_source_ref,
    DROP COLUMN observed_target_repository_id,
    DROP COLUMN observed_source_repository_id,
    DROP COLUMN observed_pr_id;
DROP INDEX eval_publications_ci_due_idx;
ALTER TABLE eval_publications
    DROP COLUMN ci_base_drift,
    DROP COLUMN ci_poll_count,
    DROP COLUMN ci_last_polled_at,
    DROP COLUMN ci_next_poll_at,
    DROP COLUMN ci_deadline_at;
