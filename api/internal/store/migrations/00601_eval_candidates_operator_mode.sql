-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

-- Issue #4900: an eval's Claude candidate may freeze an organization-funded (operator_key) binding, as
-- runs may since 00579. Only the mode CHECK widens, and operator_key stays Claude-only, matching the
-- definition CHECK in 00551. The replacement is added NOT VALID (a metadata-only change under the brief
-- lock) and validated in 00602. Both statements run in this one transaction, so no write sees the column
-- without a mode CHECK. Reviewer pins live in evals.grade_config and need no schema change.
ALTER TABLE eval_candidates DROP CONSTRAINT eval_candidates_provider_key_mode_check;
ALTER TABLE eval_candidates ADD CONSTRAINT eval_candidates_provider_key_mode_check
    CHECK (provider_key_mode IN ('user_key', 'operator_key') AND (provider_key_mode <> 'operator_key' OR harness = 'claude')) NOT VALID;

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';
-- Run this downgrade only with the API stopped, and only after the documented pre-rollback check
-- ("Before rolling back an image (organization-funded evals)" in docs/providers.md) returns zero rows.
-- Refuse while organization-funded eval state exists: an operator_key candidate, or a reviewer pin in
-- evals.grade_config whose provider_key_mode is operator_key, at the top level (the lead pin) or inside
-- cross_binding. An older image reads such a pin as user_key. Never silently rewrite a frozen mode.
-- Both tables are locked BEFORE the guard, parent before child, so a pin or candidate written
-- concurrently cannot land between the check and the constraint swap: the evals lock makes this Down
-- wait for an in-flight reviewer-pin writer, then refuse. After this Down commits, nothing in the schema
-- stops a still-running newer image from writing a new operator pin (no CHECK on grade_config constrains
-- the pin mode: 00569's object CHECK and 00572's pairwise CHECK do not), hence the API-stopped rule.
-- Runs are outside this guard: an operator eval run of a live eval is covered by the candidate or pin it
-- came from, and runs left behind by an eval delete are listed by the documented check. A rollback past
-- 00579 also refuses while any operator_key run exists.
LOCK TABLE evals IN ACCESS EXCLUSIVE MODE;
LOCK TABLE eval_candidates IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_candidates c WHERE c.provider_key_mode = 'operator_key')
       OR EXISTS (SELECT 1 FROM evals e WHERE e.grade_config ->> 'provider_key_mode' = 'operator_key'
          OR e.grade_config -> 'cross_binding' ->> 'provider_key_mode' = 'operator_key') THEN
        RAISE EXCEPTION 'refusing to roll back 00601: organization-funded eval state exists (operator_key candidate or reviewer pin); delete those evals before downgrading';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE eval_candidates DROP CONSTRAINT eval_candidates_provider_key_mode_check;
ALTER TABLE eval_candidates ADD CONSTRAINT eval_candidates_provider_key_mode_check
    CHECK (provider_key_mode = 'user_key');
