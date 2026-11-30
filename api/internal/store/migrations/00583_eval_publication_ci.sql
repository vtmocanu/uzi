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

-- Freeze both tables in publication-first order before inspecting evidence.
LOCK TABLE eval_publications IN ACCESS EXCLUSIVE MODE;
LOCK TABLE eval_trial_checks IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM eval_trial_checks
        WHERE observed_pr_id IS NOT NULL
           OR observed_source_repository_id IS NOT NULL
           OR observed_target_repository_id IS NOT NULL
           OR observed_source_ref IS NOT NULL
    ) OR EXISTS (
        SELECT 1 FROM eval_publications WHERE ci_base_drift
    ) THEN
        RAISE EXCEPTION 'refusing to roll back 00583: eval publication CI evidence remains';
    END IF;
END;
$$;
-- +goose StatementEnd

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
