-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE eval_publication_policies
    ADD COLUMN expected_checks jsonb NOT NULL DEFAULT '[]'::jsonb,
    ADD CONSTRAINT eval_publication_policy_expected_checks_bound
        CHECK (jsonb_typeof(expected_checks) = 'array' AND jsonb_array_length(expected_checks) <= 16);

-- +goose Down
SET LOCAL lock_timeout = '5s';

LOCK TABLE eval_publication_policies IN ACCESS EXCLUSIVE MODE;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_publication_policies WHERE expected_checks <> '[]'::jsonb) THEN
        RAISE EXCEPTION 'refusing to roll back 00584: eval publication policy expected checks remain';
    END IF;
END;
$$;
-- +goose StatementEnd

ALTER TABLE eval_publication_policies DROP COLUMN expected_checks;
