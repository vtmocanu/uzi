-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

-- Retain intent and its terminal revision even if the eval and attempt are deleted.
CREATE TABLE eval_holdout_provisions (
    attempt_id uuid PRIMARY KEY,
    namespace text NOT NULL,
    run_id uuid,
    worker_id uuid,
    image_digest text NOT NULL DEFAULT '',
    revision bigint NOT NULL DEFAULT 1 CHECK (revision > 0),
    secret_create text NOT NULL DEFAULT 'unissued'
        CHECK (secret_create IN ('unissued', 'outstanding', 'succeeded', 'never_committed')),
    secret_uid text NOT NULL DEFAULT '',
    pod_create text NOT NULL DEFAULT 'unissued'
        CHECK (pod_create IN ('unissued', 'outstanding', 'succeeded', 'never_committed')),
    pod_uid text NOT NULL DEFAULT '',
    node_name text NOT NULL DEFAULT '',
    bound boolean NOT NULL DEFAULT false,
    stopping boolean NOT NULL DEFAULT false,
    process_stopped boolean NOT NULL DEFAULT false,
    stopped boolean NOT NULL DEFAULT false,
    cleaned_at timestamptz,
    CHECK ((cleaned_at IS NOT NULL) = stopped),
    CHECK (NOT process_stopped OR (stopping AND pod_uid <> '')),
    CHECK ((secret_create = 'succeeded') = (secret_uid <> '')),
    CHECK ((pod_create = 'succeeded') = (pod_uid <> '')),
    CHECK (pod_create = 'unissued' OR secret_create = 'succeeded'),
    CHECK (node_name = '' OR pod_uid <> ''),
    CHECK (NOT bound OR node_name <> ''),
    CHECK (NOT stopped OR (stopping AND secret_create <> 'outstanding' AND pod_create <> 'outstanding')),
    CHECK ((namespace <> '' AND run_id IS NOT NULL AND worker_id IS NOT NULL
            AND image_digest ~ '^sha256:[0-9a-f]{64}$')
        OR (namespace = '' AND run_id IS NULL AND worker_id IS NULL AND image_digest = ''
            AND stopping AND secret_create = 'unissued' AND pod_create = 'unissued'))
);

CREATE INDEX eval_holdout_provisions_cleaned_idx ON eval_holdout_provisions (cleaned_at, attempt_id) WHERE stopped;
CREATE INDEX eval_holdout_attempts_expiry_idx ON eval_holdout_attempts (deadline_at, id) WHERE state IN ('pending','active');

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

LOCK TABLE eval_holdout_attempts, eval_holdout_provisions IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_holdout_provisions WHERE NOT stopped) THEN
        RAISE EXCEPTION 'cannot remove holdout provision state while teardown is pending';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP INDEX eval_holdout_attempts_expiry_idx;
DROP TABLE eval_holdout_provisions;
