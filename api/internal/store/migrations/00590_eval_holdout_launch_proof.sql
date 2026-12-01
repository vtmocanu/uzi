-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

ALTER TABLE eval_holdout_attempts
    ADD COLUMN bundle_validated_at timestamptz,
    ADD CONSTRAINT eval_holdout_attempts_validated_bundle_check CHECK (
        bundle_validated_at IS NULL OR
        (bundle_released_at IS NOT NULL AND bundle_validated_at >= bundle_released_at)
    );

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

LOCK TABLE eval_holdout_attempts IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_holdout_attempts WHERE bundle_validated_at IS NOT NULL) THEN
        RAISE EXCEPTION 'cannot remove holdout validation proof while custody remains';
    END IF;
END;
$$;
-- +goose StatementEnd
ALTER TABLE eval_holdout_attempts
    DROP CONSTRAINT eval_holdout_attempts_validated_bundle_check,
    DROP COLUMN bundle_validated_at;
