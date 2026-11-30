-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

INSERT INTO app_settings (key, value) VALUES ('eval_holdouts_enabled', 'false')
ON CONFLICT (key) DO NOTHING;

-- Generation rows are independent of allowlist membership and are retained
-- after re-enable or re-add. The empty key denotes instance-wide revocation.
CREATE TABLE eval_holdout_policy_generations (
    policy_key text PRIMARY KEY CHECK (policy_key = '' OR policy_key ~ '^sha256:[0-9a-f]{64}$'),
    generation bigint NOT NULL CHECK (generation > 0)
);

CREATE TABLE eval_holdout_images (
    digest text PRIMARY KEY CHECK (digest ~ '^sha256:[0-9a-f]{64}$'),
    added_by uuid REFERENCES users(id) ON DELETE SET NULL,
    added_at timestamptz NOT NULL DEFAULT now()
);

-- The latest version remains attached after its ciphertext is retired.
CREATE TABLE eval_holdouts (
    eval_id uuid NOT NULL REFERENCES evals(id) ON DELETE CASCADE,
    version integer NOT NULL CHECK (version > 0),
    bundle_digest text NOT NULL CHECK (bundle_digest ~ '^[0-9a-f]{64}$'),
    image_digest text NOT NULL CHECK (image_digest ~ '^sha256:[0-9a-f]{64}$'),
    base_sha text NOT NULL CHECK (base_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    ciphertext bytea,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (eval_id, version)
);
CREATE INDEX eval_holdouts_image_idx ON eval_holdouts (image_digest, eval_id, version);

-- Pending work has no worker authority. A controller must bind all custody
-- coordinates before a claim can access a bundle. Revoked attempts retain
-- their coordinates until teardown has been reconciled.
CREATE TABLE eval_holdout_attempts (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    eval_id uuid NOT NULL,
    version integer NOT NULL,
    run_id uuid UNIQUE,
    worker_id uuid,
    claim_generation bigint CHECK (claim_generation > 0),
    pod_uid text CHECK (pod_uid <> ''),
    state text NOT NULL CHECK (state IN ('pending', 'active', 'finished', 'revoked')),
    instance_generation bigint NOT NULL DEFAULT 0 CHECK (instance_generation >= 0),
    image_generation bigint NOT NULL DEFAULT 0 CHECK (image_generation >= 0),
    deadline_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    teardown_confirmed_at timestamptz,
    delete_requested boolean NOT NULL DEFAULT false,
    -- Keep scoped custody coordinates when the parent disappears through a cascade.
    CHECK (version > 0),
    CHECK (state <> 'active' OR
        (run_id IS NOT NULL AND worker_id IS NOT NULL AND claim_generation IS NOT NULL AND pod_uid IS NOT NULL))
);
CREATE UNIQUE INDEX eval_holdout_attempts_outstanding_idx ON eval_holdout_attempts (eval_id)
    WHERE state IN ('pending', 'active') OR (run_id IS NOT NULL AND teardown_confirmed_at IS NULL);
CREATE INDEX eval_holdout_attempts_version_idx ON eval_holdout_attempts (eval_id, version);

CREATE TABLE eval_holdout_results (
    attempt_id uuid PRIMARY KEY REFERENCES eval_holdout_attempts(id) ON DELETE CASCADE,
    verdict text NOT NULL CHECK (verdict IN ('red', 'green', 'pass', 'fail', 'ungradable')),
    reason text CHECK (reason IN (
        'base_setup_failed', 'overlay_conflict', 'dependency_unavailable', 'timeout', 'oom',
        'setup_failed', 'inconsistent_result'
    )),
    tree_sha text CHECK (tree_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    elapsed_ms integer NOT NULL CHECK (elapsed_ms >= 0),
    created_at timestamptz NOT NULL DEFAULT now()
);

-- M1 can attach and verify only; M2 replaces this fence with receipt admission.
-- Keep it at the DB boundary for older API processes during a rolling deploy.
-- +goose StatementBegin
CREATE FUNCTION fence_eval_holdout_confirmation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_holdouts WHERE eval_id = NEW.id) THEN
        RAISE EXCEPTION 'holdout admission unavailable';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER eval_holdout_confirmation_fence
    BEFORE UPDATE OF confirmed_at ON evals FOR EACH ROW
    WHEN (OLD.confirmed_at IS NULL AND NEW.confirmed_at IS NOT NULL)
    EXECUTE FUNCTION fence_eval_holdout_confirmation();

-- +goose StatementBegin
CREATE FUNCTION fence_eval_holdout_parent_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM eval_holdout_attempts
    WHERE eval_id = OLD.id AND (run_id IS NULL OR teardown_confirmed_at IS NOT NULL);
    UPDATE eval_holdout_attempts
    SET state = 'revoked', delete_requested = true
    WHERE eval_id = OLD.id;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER eval_holdout_parent_delete_fence
    BEFORE DELETE ON evals FOR EACH ROW
    EXECUTE FUNCTION fence_eval_holdout_parent_delete();

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';
LOCK TABLE evals, eval_holdouts, eval_holdout_attempts, eval_holdout_results, eval_holdout_images, eval_holdout_policy_generations IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_holdouts) OR EXISTS (SELECT 1 FROM eval_holdout_attempts) THEN
        RAISE EXCEPTION 'cannot remove holdout storage while attachments or attempts remain';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP TRIGGER eval_holdout_parent_delete_fence ON evals;
DROP FUNCTION fence_eval_holdout_parent_delete();
DROP TRIGGER eval_holdout_confirmation_fence ON evals;
DROP FUNCTION fence_eval_holdout_confirmation();
DROP TABLE eval_holdout_results;
DROP TABLE eval_holdout_attempts;
DROP TABLE eval_holdouts;
DROP TABLE eval_holdout_images;
DROP TABLE eval_holdout_policy_generations;
DELETE FROM app_settings WHERE key = 'eval_holdouts_enabled';
