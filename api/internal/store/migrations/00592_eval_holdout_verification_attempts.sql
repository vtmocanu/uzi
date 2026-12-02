-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

ALTER TABLE eval_holdouts
    ADD COLUMN verification_attempts integer NOT NULL DEFAULT 0
    CHECK (verification_attempts BETWEEN 0 AND 3);

-- Carry forward existing attempts, including revoked and expired attempts.
UPDATE eval_holdouts h
SET verification_attempts = history.used
FROM (
    SELECT eval_id, version, LEAST(count(*), 3)::integer AS used
    FROM eval_holdout_attempts
    GROUP BY eval_id, version
) history
WHERE h.eval_id = history.eval_id AND h.version = history.version;

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

LOCK TABLE eval_holdouts IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_holdouts WHERE verification_attempts > 0) THEN
        RAISE EXCEPTION 'cannot remove holdout verification budgets while used attempts remain recorded';
    END IF;
END;
$$;
-- +goose StatementEnd
ALTER TABLE eval_holdouts DROP COLUMN verification_attempts;
