-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

ALTER TABLE eval_holdout_attempts
    ADD COLUMN join_token_hash bytea CHECK (octet_length(join_token_hash) = 32),
    ADD COLUMN prepared_image_digest text CHECK (prepared_image_digest ~ '^sha256:[0-9a-f]{64}$'),
    ADD COLUMN profile_verified_at timestamptz,
    ADD COLUMN bundle_released_at timestamptz,
    ADD COLUMN launch_reserved_at timestamptz,
    ADD CONSTRAINT eval_holdout_attempts_profile_pair_check CHECK (
        (prepared_image_digest IS NULL) = (profile_verified_at IS NULL)
    ),
    ADD CONSTRAINT eval_holdout_attempts_release_check CHECK (
        bundle_released_at IS NULL OR claim_generation IS NOT NULL
    ),
    ADD CONSTRAINT eval_holdout_attempts_launch_check CHECK (
        launch_reserved_at IS NULL OR
        (bundle_released_at IS NOT NULL AND launch_reserved_at >= bundle_released_at)
    );

CREATE UNIQUE INDEX eval_holdout_attempts_join_token_hash_idx
    ON eval_holdout_attempts (join_token_hash) WHERE join_token_hash IS NOT NULL;

CREATE INDEX eval_holdout_attempts_controller_work_idx ON eval_holdout_attempts (id)
    WHERE teardown_confirmed_at IS NULL AND (run_id IS NOT NULL OR state='pending');

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

LOCK TABLE eval_holdout_attempts IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM eval_holdout_attempts
        WHERE teardown_confirmed_at IS NULL
          AND (join_token_hash IS NOT NULL OR profile_verified_at IS NOT NULL
               OR bundle_released_at IS NOT NULL OR launch_reserved_at IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'cannot remove holdout custody while teardown is pending';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP INDEX eval_holdout_attempts_controller_work_idx;
DROP INDEX eval_holdout_attempts_join_token_hash_idx;
ALTER TABLE eval_holdout_attempts
    DROP CONSTRAINT eval_holdout_attempts_launch_check,
    DROP CONSTRAINT eval_holdout_attempts_release_check,
    DROP CONSTRAINT eval_holdout_attempts_profile_pair_check,
    DROP COLUMN launch_reserved_at,
    DROP COLUMN bundle_released_at,
    DROP COLUMN profile_verified_at,
    DROP COLUMN prepared_image_digest,
    DROP COLUMN join_token_hash;
