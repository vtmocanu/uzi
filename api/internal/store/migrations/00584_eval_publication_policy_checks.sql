-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE eval_publication_policies
    ADD COLUMN expected_checks jsonb NOT NULL DEFAULT '[]'::jsonb,
    ADD CONSTRAINT eval_publication_policy_expected_checks_bound
        CHECK (jsonb_typeof(expected_checks) = 'array' AND jsonb_array_length(expected_checks) <= 16);

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE eval_publication_policies DROP COLUMN expected_checks;
