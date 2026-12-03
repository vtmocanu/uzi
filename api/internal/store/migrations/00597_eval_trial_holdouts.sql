-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

ALTER TABLE eval_holdout_attempts
    ADD COLUMN trial_id uuid,
    ADD COLUMN verification_ordinal integer CHECK (verification_ordinal BETWEEN 1 AND 3),
    ADD COLUMN artifact_receipt_id uuid,
    ADD COLUMN artifact_digest text CHECK (artifact_digest ~ '^[0-9a-f]{64}$'),
    ADD COLUMN tree_sha text CHECK (tree_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    ADD COLUMN patch_sha text CHECK (patch_sha ~ '^[0-9a-f]{64}$'),
    ADD COLUMN trial_launch_reserved_at timestamptz,
    ADD COLUMN artifact_released_at timestamptz,
    ADD COLUMN artifact_verified_at timestamptz,
    ADD COLUMN stage_verified_at timestamptz,
    ADD COLUMN local_image_id text CHECK (local_image_id ~ '^sha256:[0-9a-f]{64}$'),
    ADD CONSTRAINT eval_holdout_attempt_trial_coordinates CHECK (
        (trial_id IS NULL) = (artifact_receipt_id IS NULL)
        AND (trial_id IS NULL) = (artifact_digest IS NULL)
        AND (trial_id IS NULL) = (tree_sha IS NULL)
        AND (trial_id IS NULL) = (patch_sha IS NULL)
        AND (trial_id IS NULL OR verification_ordinal IS NULL)
        AND (trial_id IS NOT NULL OR (trial_launch_reserved_at IS NULL
            AND artifact_released_at IS NULL AND artifact_verified_at IS NULL AND stage_verified_at IS NULL AND local_image_id IS NULL))
    );

-- A single charged attempt proves its order. Historical retries used transaction
-- timestamps and cannot be ordered reliably after the fact.
UPDATE eval_holdout_attempts a SET verification_ordinal = 1
FROM eval_holdouts h
WHERE h.eval_id = a.eval_id AND h.version = a.version AND h.verification_attempts = 1
  AND (SELECT count(*) FROM eval_holdout_attempts x WHERE x.eval_id = a.eval_id AND x.version = a.version) = 1;

CREATE UNIQUE INDEX eval_holdout_verification_ordinal_idx ON eval_holdout_attempts (eval_id,version,verification_ordinal)
    WHERE verification_ordinal IS NOT NULL;

-- Attempt coordinates outlive the parent when controller cleanup is pending.
ALTER TABLE eval_holdout_provisions ADD COLUMN trial boolean NOT NULL DEFAULT false;

CREATE UNIQUE INDEX eval_holdout_attempt_trial_idx ON eval_holdout_attempts (eval_id, trial_id)
    WHERE trial_id IS NOT NULL;

-- Reference the standalone unique index directly. It remains available when
-- this migration rolls back and the preceding index migration is still applied.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index i
        WHERE i.indexrelid = to_regclass('eval_trials_eval_id_id_key')
          AND i.indrelid = 'eval_trials'::regclass
          AND i.indisvalid AND i.indisunique
    ) THEN
        RAISE EXCEPTION 'eval_trials_eval_id_id_key is missing, invalid or not unique; repair the concurrent parent index before retrying';
    END IF;
END;
$$;
-- +goose StatementEnd

CREATE TABLE eval_trial_holdout_outcomes (
    eval_id uuid NOT NULL,
    trial_id uuid NOT NULL,
    attempt_id uuid REFERENCES eval_holdout_attempts(id) ON DELETE SET NULL,
    verdict text NOT NULL CHECK (verdict IN ('pass', 'fail', 'ungradable')),
    reason text,
    elapsed_ms integer NOT NULL CHECK (elapsed_ms BETWEEN 0 AND 180000),
    CHECK (
        (verdict = 'pass' AND reason IS NULL)
        OR (verdict = 'fail' AND (reason IS NULL OR reason = 'compile_failed'))
        OR (verdict = 'ungradable' AND reason IS NOT NULL AND reason IN (
            'overlay_conflict', 'dependency_unavailable', 'timeout', 'oom', 'setup_failed',
            'inconsistent_result', 'artifact_unavailable', 'policy_revoked', 'spend_threshold', 'cancelled'
        ))
    ),
    PRIMARY KEY (eval_id, trial_id),
    FOREIGN KEY (eval_id, trial_id) REFERENCES eval_trials(eval_id, id) ON DELETE CASCADE
);

ALTER TABLE evals
    ADD COLUMN holdout_version integer CHECK (holdout_version > 0),
    ADD COLUMN holdout_verification_attempt_id uuid,
    ADD CONSTRAINT eval_holdout_admission_coordinates CHECK (
        (holdout_version IS NULL) = (holdout_verification_attempt_id IS NULL)
        AND (holdout_version IS NULL OR confirmed_at IS NOT NULL)
    );

CREATE VIEW eval_holdout_admission AS
SELECT h.eval_id, h.version, h.base_sha,
       (h.ciphertext IS NOT NULL AND octet_length(h.ciphertext) BETWEEN 1 AND 2097180) AS has_bundle,
       (i.digest IS NOT NULL) AS image_allowed,
       CASE WHEN a.state = 'finished' AND r.verdict = 'red'
                 AND a.instance_generation = COALESCE(instance_policy.generation, 0)
                 AND a.image_generation = COALESCE(image_policy.generation, 0)
            THEN a.id END AS verification_attempt_id
FROM eval_holdouts h
LEFT JOIN eval_holdout_images i ON i.digest = h.image_digest
LEFT JOIN eval_holdout_policy_generations instance_policy ON instance_policy.policy_key = ''
LEFT JOIN eval_holdout_policy_generations image_policy ON image_policy.policy_key = h.image_digest
LEFT JOIN LATERAL (
    SELECT id, state, instance_generation, image_generation
    FROM eval_holdout_attempts
    WHERE eval_id = h.eval_id AND version = h.version AND trial_id IS NULL
      AND verification_ordinal = h.verification_attempts
) a ON true
LEFT JOIN eval_holdout_results r ON r.attempt_id = a.id
WHERE h.version = (SELECT max(latest.version) FROM eval_holdouts latest WHERE latest.eval_id = h.eval_id);

-- Keep a DB fence for confirmation paths that do not supply a verified pin.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION fence_eval_holdout_confirmation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_holdouts WHERE eval_id = NEW.id) OR NEW.holdout_version IS NOT NULL THEN
        IF NOT EXISTS (
            SELECT 1 FROM eval_holdout_admission h
            WHERE h.eval_id = NEW.id AND h.version = NEW.holdout_version AND h.base_sha = NEW.base_sha
              AND h.has_bundle AND h.image_allowed AND h.verification_attempt_id = NEW.holdout_verification_attempt_id
              AND EXISTS (SELECT 1 FROM app_settings WHERE key = 'eval_holdouts_enabled' AND value = 'true')
              AND NOT EXISTS (SELECT 1 FROM eval_holdout_attempts WHERE eval_id = NEW.id AND delete_requested)
        ) THEN
            RAISE EXCEPTION 'holdout admission unavailable';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION fence_eval_holdout_completion() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM eval_trials t WHERE t.eval_id = NEW.id
        AND (t.status = 'running' OR (t.status = 'not_started' AND t.failure_reason IS NULL)
            OR (t.run_id IS NOT NULL AND t.usage_finalized_at IS NULL)
            OR (t.status = 'completed' AND NOT EXISTS (
                SELECT 1 FROM eval_trial_holdout_outcomes o WHERE o.eval_id = t.eval_id AND o.trial_id = t.id
            )))
    ) THEN
        RAISE EXCEPTION 'trial holdout settlement pending';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER eval_holdout_completion_fence BEFORE UPDATE OF status ON evals
    FOR EACH ROW WHEN (NEW.holdout_version IS NOT NULL AND NEW.status = 'completed' AND OLD.status <> 'completed')
    EXECUTE FUNCTION fence_eval_holdout_completion();

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

LOCK TABLE evals, eval_holdout_attempts, eval_holdout_provisions, eval_trial_holdout_outcomes IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM evals WHERE holdout_version IS NOT NULL)
        OR EXISTS (SELECT 1 FROM eval_holdout_attempts WHERE trial_id IS NOT NULL)
        OR EXISTS (SELECT 1 FROM eval_trial_holdout_outcomes)
        OR EXISTS (SELECT 1 FROM eval_holdout_provisions WHERE trial AND NOT stopped) THEN
        RAISE EXCEPTION 'cannot remove trial holdout storage while trial attempts or outcomes remain';
    END IF;
END;
$$;
-- +goose StatementEnd

-- Only acknowledged teardown records can be retired by the downgrade.
DELETE FROM eval_holdout_provisions WHERE trial AND stopped;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION fence_eval_holdout_confirmation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_holdouts WHERE eval_id = NEW.id) THEN
        RAISE EXCEPTION 'holdout admission unavailable';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER eval_holdout_completion_fence ON evals;
DROP FUNCTION fence_eval_holdout_completion();
DROP VIEW eval_holdout_admission;
ALTER TABLE evals
    DROP CONSTRAINT eval_holdout_admission_coordinates,
    DROP COLUMN holdout_verification_attempt_id,
    DROP COLUMN holdout_version;
DROP TABLE eval_trial_holdout_outcomes;
ALTER TABLE eval_holdout_provisions DROP COLUMN trial;
DROP INDEX eval_holdout_attempt_trial_idx;
DROP INDEX eval_holdout_verification_ordinal_idx;
ALTER TABLE eval_holdout_attempts
    DROP CONSTRAINT eval_holdout_attempt_trial_coordinates,
    DROP COLUMN local_image_id,
    DROP COLUMN stage_verified_at,
    DROP COLUMN artifact_verified_at,
    DROP COLUMN artifact_released_at,
    DROP COLUMN trial_launch_reserved_at,
    DROP COLUMN verification_ordinal,
    DROP COLUMN patch_sha,
    DROP COLUMN tree_sha,
    DROP COLUMN artifact_digest,
    DROP COLUMN artifact_receipt_id,
    DROP COLUMN trial_id;
