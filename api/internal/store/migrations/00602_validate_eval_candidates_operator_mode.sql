-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Issue #4900: validates the mode CHECK 00601 added NOT VALID (a write-compatible scan).
ALTER TABLE eval_candidates VALIDATE CONSTRAINT eval_candidates_provider_key_mode_check;

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';
-- A guarded no-op: the constraint keeps 00601's definition and stays validated. The guard keeps a rollback to the version
-- between 00601 and 00602 in step with 00601's: refused while an operator_key candidate or an
-- operator_key reviewer pin (top level or cross_binding in evals.grade_config) exists. Run it only with
-- the API stopped, and only after the documented pre-rollback check ("Before rolling back an image
-- (organization-funded evals)" in docs/providers.md) returns zero rows. Both tables are locked BEFORE
-- the guard, parent before child, so a pin or candidate cannot land between the check and the commit.
-- No CHECK on grade_config constrains the pin mode, so only the API-stopped rule keeps a still-running
-- newer image from writing a new pin after this commits; runs are outside this guard (see 00601's Down).
LOCK TABLE evals IN ACCESS EXCLUSIVE MODE;
LOCK TABLE eval_candidates IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM eval_candidates c WHERE c.provider_key_mode = 'operator_key')
       OR EXISTS (SELECT 1 FROM evals e WHERE e.grade_config ->> 'provider_key_mode' = 'operator_key'
          OR e.grade_config -> 'cross_binding' ->> 'provider_key_mode' = 'operator_key') THEN
        RAISE EXCEPTION 'refusing to roll back 00602: organization-funded eval state exists (operator_key candidate or reviewer pin); delete those evals before downgrading';
    END IF;
END
$$;
-- +goose StatementEnd
