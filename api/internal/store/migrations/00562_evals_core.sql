-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Both checks widen the existing validated domain. New writes are checked
-- without rescanning runs under the exclusive DDL lock.
ALTER TABLE runs
    DROP CONSTRAINT runs_kind_check,
    DROP CONSTRAINT runs_kind_shape,
    ADD CONSTRAINT runs_kind_check CHECK (kind IN ('issue', 'ci_fix', 'chat', 'judge', 'self_improve', 'prompt', 'task', 'mr_rework', 'job', 'cross_check', 'eval_trial')) NOT VALID,
    ADD CONSTRAINT runs_kind_shape CHECK (
    (kind = 'issue'        AND repo_id IS NOT NULL AND issue_iid IS NOT NULL)
 OR (kind = 'ci_fix'       AND repo_id IS NOT NULL AND pipeline_id IS NOT NULL AND pipeline_ref IS NOT NULL)
 OR (kind = 'chat'         AND repo_id IS NULL AND issue_iid IS NULL AND branch IS NULL)
 OR (kind = 'judge'        AND repo_id IS NULL AND issue_iid IS NULL AND branch IS NULL AND target_run_id IS NOT NULL)
 OR (kind = 'self_improve' AND repo_id IS NOT NULL AND issue_iid IS NOT NULL)
 OR (kind = 'prompt'       AND repo_id IS NOT NULL AND issue_iid IS NULL)
 OR (kind = 'task'         AND repo_id IS NOT NULL AND issue_iid IS NULL AND branch IS NOT NULL)
 OR (kind = 'mr_rework'    AND repo_id IS NOT NULL AND pipeline_ref IS NOT NULL AND mr_iid IS NOT NULL AND target_run_id IS NOT NULL)
 OR (kind = 'job'          AND repo_id IS NULL AND issue_iid IS NULL AND branch IS NULL AND job_type IS NOT NULL)
 OR (kind = 'cross_check'  AND repo_id IS NOT NULL AND issue_iid IS NULL AND target_run_id IS NOT NULL AND job_type IS NULL
     AND harness IN ('claude', 'codex') AND report_only = true AND budget_wall_seconds IS NOT NULL)
 OR (kind = 'eval_trial' AND repo_id IS NOT NULL AND issue_iid IS NULL AND report_only = true)) NOT VALID;

CREATE TABLE evals (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    repo_id uuid NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 256),
    revision integer NOT NULL DEFAULT 1 CHECK (revision > 0),
    issue_iid bigint NOT NULL CHECK (issue_iid > 0),
    issue_title text NOT NULL,
    issue_body text NOT NULL CHECK (octet_length(issue_body) <= 262144),
    issue_digest text NOT NULL CHECK (issue_digest ~ '^[0-9a-f]{64}$'),
    base_sha text NOT NULL CHECK (base_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    status text NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'running', 'grading', 'completed', 'cancelled', 'failed')),
    max_trials integer NOT NULL CHECK (max_trials BETWEEN 1 AND 6),
    trial_settings jsonb,
    failure_reason text,
    trial_wall_seconds integer NOT NULL DEFAULT 7200 CHECK (trial_wall_seconds > 0),
    spend_threshold_usd numeric CHECK (spend_threshold_usd >= 0 AND spend_threshold_usd < 'Infinity'::numeric),
    publish_mode text NOT NULL DEFAULT 'local' CHECK (publish_mode = 'local'),
    admission_summary jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    confirmed_at timestamptz,
    finished_at timestamptz,
    UNIQUE (owner_user_id, idempotency_key),
    CONSTRAINT evals_trial_settings_version_check CHECK (
        (trial_settings IS NULL AND max_trials = 1) OR (
            trial_settings IS NOT NULL
            AND jsonb_typeof(trial_settings) = 'object'
            AND (trial_settings -> 'version') IS NOT DISTINCT FROM '1'::jsonb
        )
    ),
    CONSTRAINT evals_failure_reason_status_check CHECK (failure_reason IS NULL OR status = 'failed'),
    CHECK ((status IN ('completed', 'cancelled', 'failed')) = (finished_at IS NOT NULL))
);
CREATE INDEX evals_owner_created_idx ON evals (owner_user_id, created_at DESC, id DESC);
CREATE INDEX evals_repo_idx ON evals (repo_id);

CREATE TABLE eval_candidates (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    eval_id uuid NOT NULL REFERENCES evals(id) ON DELETE CASCADE,
    label text NOT NULL CHECK (label IN ('a', 'b')),
    harness text NOT NULL CHECK (harness IN ('claude', 'codex')),
    model text NOT NULL,
    effort text NOT NULL,
    trials integer NOT NULL CHECK (trials BETWEEN 1 AND 3),
    -- Keep the complete binding so rotation or revocation cannot silently
    -- replace it. These are historical identifiers, like runs.model_provider_id.
    provider_id uuid,
    provider_revision integer CHECK (provider_revision > 0),
    provider_key_mode text CHECK (provider_key_mode = 'user_key'),
    provider_key_secret_id uuid,
    -- A newly inserted user_secrets row starts at enablement revision zero.
    provider_key_rev bigint CHECK (provider_key_rev >= 0),
    CHECK ((provider_id IS NULL) = (provider_revision IS NULL)
       AND (provider_id IS NULL) = (provider_key_mode IS NULL)
       AND (provider_id IS NULL) = (provider_key_secret_id IS NULL)
       AND (provider_id IS NULL) = (provider_key_rev IS NULL)),
    -- Retain the alias identity when the secret is deleted.
    vendor_secret_id uuid,
    vendor_auth_mode text,
    vendor_enablement_rev bigint CHECK (vendor_enablement_rev >= 0),
    CHECK ((vendor_secret_id IS NULL) = (vendor_auth_mode IS NULL)
       AND (vendor_secret_id IS NULL) = (vendor_enablement_rev IS NULL)),
    CHECK (vendor_secret_id IS NULL OR (provider_id IS NULL AND (
        (harness = 'claude' AND vendor_auth_mode = 'oauth')
        OR (harness = 'codex' AND vendor_auth_mode IN ('api_key', 'subscription'))
    ))),
    UNIQUE (eval_id, label),
    UNIQUE (eval_id, id)
);

CREATE INDEX eval_candidates_provider_revision_idx
    ON eval_candidates (provider_id, provider_revision) WHERE provider_id IS NOT NULL;

CREATE TABLE eval_trials (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    eval_id uuid NOT NULL,
    candidate_id uuid NOT NULL,
    ordinal integer NOT NULL CHECK (ordinal BETWEEN 1 AND 3),
    run_id uuid UNIQUE REFERENCES runs(id) ON DELETE SET NULL,
    status text NOT NULL DEFAULT 'not_started' CHECK (status IN ('not_started', 'running', 'completed', 'failed', 'infra_failure', 'cancelled')),
    failure_reason text,
    base_sha text NOT NULL CHECK (base_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    wall_deadline_at timestamptz,
    finished_at timestamptz,
    artifact_receipt_id uuid UNIQUE,
    artifact_worker_id uuid,
    artifact_claim_generation bigint CHECK (artifact_claim_generation > 0),
    artifact_digest text CHECK (artifact_digest ~ '^[0-9a-f]{64}$'),
    head_sha text CHECK (head_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    tree_sha text CHECK (tree_sha ~ '^[0-9a-f]{40}([0-9a-f]{24})?$'),
    patch bytea CHECK (octet_length(patch) <= 2097152),
    patch_sha256 text CHECK (patch_sha256 ~ '^[0-9a-f]{64}$'),
    patch_size bigint CHECK (patch_size >= 0),
    neutral_pack bytea CHECK (octet_length(neutral_pack) <= 2097152),
    artifacts_purged_at timestamptz,
    queue_ms bigint CHECK (queue_ms >= 0),
    active_ms bigint CHECK (active_ms >= 0),
    elapsed_ms bigint CHECK (elapsed_ms >= 0),
    limit_wait_count integer CHECK (limit_wait_count >= 0),
    usage_finalized_at timestamptz,
    usage_snapshot jsonb,
    cost_usd numeric CHECK (cost_usd >= 0 AND cost_usd < 'Infinity'::numeric),
    cost_status text CHECK (cost_status IN ('metered', 'subscription', 'unreported')),
    FOREIGN KEY (eval_id, candidate_id) REFERENCES eval_candidates(eval_id, id) ON DELETE CASCADE,
    UNIQUE (candidate_id, ordinal),
    CHECK ((status IN ('completed', 'failed', 'infra_failure', 'cancelled')) = (finished_at IS NOT NULL)),
    CHECK ((artifact_receipt_id IS NULL) = (artifact_worker_id IS NULL)
       AND (artifact_receipt_id IS NULL) = (artifact_claim_generation IS NULL)
       AND (artifact_receipt_id IS NULL) = (artifact_digest IS NULL)
       AND (artifact_receipt_id IS NULL OR finished_at IS NOT NULL)),
    CHECK (patch IS NULL OR (patch_size IS NOT NULL AND patch_size = octet_length(patch) AND patch_sha256 IS NOT NULL)),
    CHECK (artifacts_purged_at IS NULL OR (patch IS NULL AND neutral_pack IS NULL)),
    CHECK ((usage_finalized_at IS NULL) = (usage_snapshot IS NULL)
       AND (usage_finalized_at IS NULL) = (cost_status IS NULL)
       AND (usage_finalized_at IS NULL OR finished_at IS NOT NULL)),
    CHECK ((cost_status IS NOT DISTINCT FROM 'metered') = (cost_usd IS NOT NULL))
);
CREATE INDEX eval_trials_eval_candidate_idx ON eval_trials (eval_id, candidate_id);
CREATE UNIQUE INDEX eval_trials_one_running_idx ON eval_trials (eval_id) WHERE status = 'running';

-- +goose StatementBegin
CREATE FUNCTION fn_eval_trial_immutable_deadline() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.wall_deadline_at IS NOT NULL AND NEW.wall_deadline_at IS DISTINCT FROM OLD.wall_deadline_at THEN
        RAISE EXCEPTION 'eval trial deadline is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER eval_trials_immutable_deadline
    BEFORE UPDATE OF wall_deadline_at ON eval_trials
    FOR EACH ROW EXECUTE FUNCTION fn_eval_trial_immutable_deadline();

-- +goose Down
SET LOCAL lock_timeout = '5s';

-- Block concurrent inserts before checking for data that cannot survive Down.
LOCK TABLE runs, evals, eval_candidates, eval_trials IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runs WHERE kind = 'eval_trial') THEN
        RAISE EXCEPTION 'refusing to roll back 00561: eval trial runs still exist';
    END IF;
    IF EXISTS (SELECT 1 FROM evals) THEN
        RAISE EXCEPTION 'refusing to roll back 00561: eval records still exist';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE eval_trials;
DROP FUNCTION fn_eval_trial_immutable_deadline();
DROP TABLE eval_candidates;
DROP TABLE evals;
ALTER TABLE runs
    DROP CONSTRAINT runs_kind_check,
    DROP CONSTRAINT runs_kind_shape,
    ADD CONSTRAINT runs_kind_check CHECK (kind IN ('issue', 'ci_fix', 'chat', 'judge', 'self_improve', 'prompt', 'task', 'mr_rework', 'job', 'cross_check')) NOT VALID,
    ADD CONSTRAINT runs_kind_shape CHECK (
    (kind = 'issue'        AND repo_id IS NOT NULL AND issue_iid IS NOT NULL)
 OR (kind = 'ci_fix'       AND repo_id IS NOT NULL AND pipeline_id IS NOT NULL AND pipeline_ref IS NOT NULL)
 OR (kind = 'chat'         AND repo_id IS NULL AND issue_iid IS NULL AND branch IS NULL)
 OR (kind = 'judge'        AND repo_id IS NULL AND issue_iid IS NULL AND branch IS NULL AND target_run_id IS NOT NULL)
 OR (kind = 'self_improve' AND repo_id IS NOT NULL AND issue_iid IS NOT NULL)
 OR (kind = 'prompt'       AND repo_id IS NOT NULL AND issue_iid IS NULL)
 OR (kind = 'task'         AND repo_id IS NOT NULL AND issue_iid IS NULL AND branch IS NOT NULL)
 OR (kind = 'mr_rework'    AND repo_id IS NOT NULL AND pipeline_ref IS NOT NULL AND mr_iid IS NOT NULL AND target_run_id IS NOT NULL)
 OR (kind = 'job'          AND repo_id IS NULL AND issue_iid IS NULL AND branch IS NULL AND job_type IS NOT NULL)
 OR (kind = 'cross_check'  AND repo_id IS NOT NULL AND issue_iid IS NULL AND target_run_id IS NOT NULL AND job_type IS NULL
     AND harness IN ('claude', 'codex') AND report_only = true AND budget_wall_seconds IS NOT NULL)) NOT VALID;
