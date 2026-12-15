-- +goose Up

-- Adds the worker-reported fail_origin prompt_publication_unverified (issue #5157): an
-- issues-mode prompt run whose diff could not be computed, so the worker stopped before
-- push/MR and the proposal was not filed.
--
-- NOT VALID: every existing row already satisfies the widened list, so validating would only
-- scan the table under the lock. New and updated rows are still checked.
SET LOCAL lock_timeout = '5s';
ALTER TABLE runs DROP CONSTRAINT runs_fail_origin_check;
ALTER TABLE runs ADD CONSTRAINT runs_fail_origin_check
    CHECK (fail_origin IN (
        'provisioning_failed',
        'credential_unavailable',
        'guardrail_blocked',
        'rate_limited',
        'run_timeout',
        'worker_lost',
        'agent_failure',
        'plan_rejected',
        'auto_stopped',
        'workflow_scope_missing',
        'finalize_base_align_conflict',
        'push_secret_blocked',
        'forge_unreachable',
        'history_rewritten',
        'task_undispatched',
        'plan_missing',
        'gate_presentation_refused',
        'data_volume_full',
        'worker_residue_blocked',
        'skills_plugin_load_failed',
        'no_job_capable_worker',
        'ephemeral_worker_never_registered',
        'job_no_result',
        'provider_policy_refusal',
        'base_diverged',
        'prompt_publication_unverified'
    )) NOT VALID;

-- +goose Down

-- The Down is lossy: rows holding the removed origin are remapped to agent_failure. The table
-- lock is taken BEFORE the remap and held to commit, so no writer can store the removed origin
-- between the UPDATE and the constraint swap (which would fail the ADD CONSTRAINT or, with
-- NOT VALID, leave a row the old list forbids). lock_timeout bounds the wait for in-flight
-- writers: Down fails with 55P03 instead of queueing behind them.
SET LOCAL lock_timeout = '5s';
LOCK TABLE runs IN ACCESS EXCLUSIVE MODE;
UPDATE runs SET fail_origin = 'agent_failure' WHERE fail_origin = 'prompt_publication_unverified';
ALTER TABLE runs DROP CONSTRAINT runs_fail_origin_check;
ALTER TABLE runs ADD CONSTRAINT runs_fail_origin_check
    CHECK (fail_origin IN (
        'provisioning_failed',
        'credential_unavailable',
        'guardrail_blocked',
        'rate_limited',
        'run_timeout',
        'worker_lost',
        'agent_failure',
        'plan_rejected',
        'auto_stopped',
        'workflow_scope_missing',
        'finalize_base_align_conflict',
        'push_secret_blocked',
        'forge_unreachable',
        'history_rewritten',
        'task_undispatched',
        'plan_missing',
        'gate_presentation_refused',
        'data_volume_full',
        'worker_residue_blocked',
        'skills_plugin_load_failed',
        'no_job_capable_worker',
        'ephemeral_worker_never_registered',
        'job_no_result',
        'provider_policy_refusal',
        'base_diverged'
    )) NOT VALID;
