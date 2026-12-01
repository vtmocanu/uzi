-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE TABLE eval_publication_policies (
    owner_user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    repo_id uuid NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    revision bigint NOT NULL CHECK (revision > 0),
    draft_pr_enabled boolean NOT NULL,
    PRIMARY KEY (owner_user_id, repo_id)
);
CREATE INDEX eval_publication_policies_repo_idx ON eval_publication_policies (repo_id);

-- An absent snapshot is local mode. Keep the existing evals.publish_mode
-- contract for local callers and persist draft consent against the eval revision.
CREATE TABLE eval_publication_settings (
    eval_id uuid PRIMARY KEY REFERENCES evals(id) ON DELETE CASCADE,
    eval_revision integer NOT NULL CHECK (eval_revision > 0),
    policy_revision bigint NOT NULL CHECK (policy_revision >= 0),
    connection_id uuid NOT NULL,
    forge_origin text NOT NULL CHECK (canonical_forge_origin(forge_origin) IS NOT DISTINCT FROM forge_origin),
    forge_project_id bigint NOT NULL CHECK (forge_project_id > 0),
    target_ref text NOT NULL CHECK (target_ref LIKE 'refs/heads/_%'),
    repository_visibility text CHECK (repository_visibility IN ('public', 'private', 'internal')),
    cancelled_at timestamptz,
    expected_checks jsonb NOT NULL DEFAULT '[]' CHECK (
        CASE WHEN jsonb_typeof(expected_checks) = 'array' THEN jsonb_array_length(expected_checks) <= 16 ELSE false END
    ),
    review_lifetime_seconds integer NOT NULL DEFAULT 604800 CHECK (review_lifetime_seconds = 604800)
);

ALTER TABLE eval_trials
    ADD COLUMN publication_scan_digest text,
    ADD COLUMN publication_scanned_at timestamptz,
    ADD CONSTRAINT eval_trials_publication_scan_check CHECK (
        (publication_scan_digest IS NULL AND publication_scanned_at IS NULL)
        OR (publication_scan_digest IS NOT NULL AND publication_scanned_at IS NOT NULL
            AND publication_scan_digest IS NOT DISTINCT FROM artifact_digest)
    ) NOT VALID;

-- Historical identifiers deliberately have no FK to evals, trials, users,
-- connections or repos. Deletion revokes authority without forgetting custody.
CREATE TABLE eval_publications (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    eval_id uuid NOT NULL,
    trial_id uuid NOT NULL UNIQUE,
    owner_user_id uuid NOT NULL,
    repo_id uuid NOT NULL,
    connection_id uuid NOT NULL,
    eval_revision integer NOT NULL CHECK (eval_revision > 0),
    policy_revision bigint NOT NULL CHECK (policy_revision >= 0),
    forge_origin text NOT NULL CHECK (canonical_forge_origin(forge_origin) IS NOT DISTINCT FROM forge_origin),
    forge_project_id bigint NOT NULL CHECK (forge_project_id > 0),
    artifact_receipt_id uuid NOT NULL,
    artifact_digest text NOT NULL CHECK (artifact_digest ~ '^[0-9a-f]{64}$'),
    base_sha text NOT NULL CHECK (base_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    original_head_sha text NOT NULL CHECK (original_head_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    tree_sha text NOT NULL CHECK (tree_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    neutral_sha text NOT NULL CHECK (neutral_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    source_ref text NOT NULL CHECK (
        source_ref ~ ('^refs/heads/uzi/eval/' || eval_id::text || '/[0-9a-f]{32}$')
    ),
    target_ref text NOT NULL CHECK (target_ref LIKE 'refs/heads/_%'),
    review_lifetime_seconds integer NOT NULL CHECK (review_lifetime_seconds = 604800),
    slot integer CHECK (slot BETWEEN 1 AND 6),
    generation bigint NOT NULL DEFAULT 1 CHECK (generation > 0),
    stage text NOT NULL DEFAULT 'reserved' CHECK (stage IN (
        'reserved', 'ref_pending', 'ref_created', 'draft_pending', 'published',
        'cleanup_pending', 'manual_cleanup', 'released'
    )),
    authority_revoked_at timestamptz,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    created_at timestamptz NOT NULL DEFAULT now(),
    review_expires_at timestamptz,
    pr_number bigint CHECK (pr_number > 0),
    pr_url text,
    guarded_target_sha text CHECK (guarded_target_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    published_base_sha text CHECK (published_base_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    reason text,
    UNIQUE (forge_origin, forge_project_id, source_ref),
    CHECK ((slot IS NULL) = (stage = 'released'))
);

CREATE INDEX eval_publications_eval_idx ON eval_publications (eval_id, id);
CREATE UNIQUE INDEX eval_publications_slot_idx
    ON eval_publications (forge_origin, forge_project_id, slot) WHERE slot IS NOT NULL;
CREATE INDEX eval_publications_due_idx ON eval_publications (next_attempt_at, id)
    WHERE stage NOT IN ('manual_cleanup', 'released');

-- M2 evidence is scoped to a specific publication and expected check identity.
CREATE TABLE eval_trial_checks (
    publication_id uuid NOT NULL REFERENCES eval_publications(id) ON DELETE CASCADE,
    app_id bigint NOT NULL CHECK (app_id > 0),
    check_name text NOT NULL CHECK (check_name <> ''),
    state text NOT NULL CHECK (state IN ('pending', 'passed', 'failed', 'no_evidence')),
    check_run_id bigint CHECK (check_run_id > 0),
    observed_pr_number bigint CHECK (observed_pr_number > 0),
    observed_head_sha text CHECK (observed_head_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    observed_base_sha text CHECK (observed_base_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    observed_target_ref text,
    observed_at timestamptz,
    PRIMARY KEY (publication_id, app_id, check_name)
);

-- +goose StatementBegin
CREATE FUNCTION fn_eval_publication_frozen_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF ROW(NEW.id, NEW.eval_id, NEW.trial_id, NEW.owner_user_id, NEW.repo_id, NEW.connection_id,
           NEW.eval_revision, NEW.policy_revision, NEW.forge_origin, NEW.forge_project_id,
           NEW.artifact_receipt_id, NEW.artifact_digest, NEW.base_sha, NEW.original_head_sha,
           NEW.tree_sha, NEW.neutral_sha, NEW.source_ref, NEW.target_ref, NEW.review_lifetime_seconds)
        IS DISTINCT FROM
       ROW(OLD.id, OLD.eval_id, OLD.trial_id, OLD.owner_user_id, OLD.repo_id, OLD.connection_id,
           OLD.eval_revision, OLD.policy_revision, OLD.forge_origin, OLD.forge_project_id,
           OLD.artifact_receipt_id, OLD.artifact_digest, OLD.base_sha, OLD.original_head_sha,
           OLD.tree_sha, OLD.neutral_sha, OLD.source_ref, OLD.target_ref, OLD.review_lifetime_seconds)
    THEN
        RAISE EXCEPTION 'eval publication identity is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER eval_publications_frozen_identity
    BEFORE UPDATE ON eval_publications
    FOR EACH ROW EXECUTE FUNCTION fn_eval_publication_frozen_identity();

-- +goose StatementBegin
CREATE FUNCTION fn_revoke_deleted_eval_publications() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE eval_publications
    SET authority_revoked_at = clock_timestamp(),
        generation = generation + 1,
        stage = CASE WHEN stage IN ('ref_pending', 'draft_pending', 'manual_cleanup') THEN stage ELSE 'cleanup_pending' END,
        next_attempt_at = clock_timestamp()
    WHERE eval_id = OLD.id AND slot IS NOT NULL AND authority_revoked_at IS NULL;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER evals_revoke_publications
    BEFORE DELETE ON evals
    FOR EACH ROW EXECUTE FUNCTION fn_revoke_deleted_eval_publications();

-- +goose Down
SET LOCAL lock_timeout = '5s';
LOCK TABLE eval_publications IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_publications WHERE slot IS NOT NULL) THEN
        RAISE EXCEPTION 'refusing to roll back 00581: eval publication custody remains';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP TRIGGER evals_revoke_publications ON evals;
DROP FUNCTION fn_revoke_deleted_eval_publications();
DROP TABLE eval_trial_checks;
DROP TABLE eval_publications;
DROP FUNCTION fn_eval_publication_frozen_identity();
ALTER TABLE eval_trials
    DROP CONSTRAINT eval_trials_publication_scan_check,
    DROP COLUMN publication_scanned_at,
    DROP COLUMN publication_scan_digest;
DROP TABLE eval_publication_settings;
DROP TABLE eval_publication_policies;
