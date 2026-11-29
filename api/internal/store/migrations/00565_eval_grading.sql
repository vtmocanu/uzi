-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

-- Take the shared history table before eval tables to match Down.
LOCK TABLE runs IN SHARE ROW EXCLUSIVE MODE;

ALTER TABLE evals ADD COLUMN grade_config jsonb
    CHECK (jsonb_typeof(grade_config) = 'object');

CREATE TABLE eval_gradings (
    eval_id uuid NOT NULL REFERENCES evals(id) ON DELETE CASCADE,
    trial_id uuid NOT NULL REFERENCES eval_trials(id) ON DELETE CASCADE,
    reviewer text NOT NULL CHECK (reviewer IN ('lead', 'cross')),
    run_id uuid UNIQUE REFERENCES runs(id) ON DELETE RESTRICT,
    deadline_at timestamptz,
    claiming_registration_nonce text,
    result jsonb CHECK (jsonb_typeof(result) = 'object'),
    finished_at timestamptz,
    cost_usd numeric CHECK (cost_usd >= 0),
    usage_snapshot jsonb NOT NULL DEFAULT '{"cost_status":"unreported"}',
    PRIMARY KEY (eval_id, trial_id, reviewer),
    CHECK ((result IS NULL) = (finished_at IS NULL)),
    CHECK ((run_id IS NULL) = (deadline_at IS NULL))
);

CREATE UNIQUE INDEX eval_gradings_one_active_idx ON eval_gradings(eval_id)
    WHERE run_id IS NOT NULL AND finished_at IS NULL;

ALTER TABLE runs
    DROP CONSTRAINT runs_kind_check,
    DROP CONSTRAINT runs_kind_shape,
    ADD CONSTRAINT runs_kind_check CHECK (kind IN ('issue', 'ci_fix', 'chat', 'judge', 'self_improve', 'prompt', 'task', 'mr_rework', 'job', 'cross_check', 'eval_trial', 'eval_grade')) NOT VALID,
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
 OR (kind = 'eval_trial' AND repo_id IS NOT NULL AND issue_iid IS NULL AND report_only = true)
 OR (kind = 'eval_grade' AND repo_id IS NOT NULL AND issue_iid IS NULL AND branch IS NULL
     AND harness IN ('claude', 'codex') AND report_only = true)) NOT VALID;

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

LOCK TABLE runs, evals, eval_gradings IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runs WHERE kind = 'eval_grade')
       OR EXISTS (SELECT 1 FROM evals WHERE grade_config IS NOT NULL) THEN
        RAISE EXCEPTION 'refusing to roll back 00565: grading configuration or run history remains';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP TABLE eval_gradings;
ALTER TABLE evals DROP COLUMN grade_config;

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
