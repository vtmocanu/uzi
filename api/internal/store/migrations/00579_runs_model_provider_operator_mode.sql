-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #4540 M2 R8/R14: a run may freeze an organization-funded (operator_key) binding. Only the mode
-- CHECK widens; the all-or-none binding CHECK and the exclusive CHECK from 00481 are unchanged, and runs
-- get no provider or key FK. The replacement is added NOT VALID (a metadata-only change under the brief
-- lock) and validated in 00580. Both statements run in this one transaction, so no write sees the
-- column without a mode CHECK.
ALTER TABLE runs DROP CONSTRAINT runs_model_provider_key_mode_check;
ALTER TABLE runs ADD CONSTRAINT runs_model_provider_key_mode_check
    CHECK (model_provider_key_mode IS NULL OR model_provider_key_mode IN ('user_key', 'operator_key')) NOT VALID;

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- Refuse rather than leave an operator-bound run violating the restored user_key-only CHECK, and never
-- silently rewrite its frozen mode (the 00481 convention): terminal runs count too. The table is locked
-- BEFORE the guard so a binding created concurrently cannot land between the check and the constraint
-- swap (ACCESS EXCLUSIVE blocks every reader and writer, and is taken up front so no lock upgrade can
-- deadlock). The guard reads only bound runs (the partial idx_runs_model_provider from 00483). The restored
-- CHECK is added validated, as 00481 left it, so it scans all of runs while ACCESS EXCLUSIVE blocks every
-- reader and writer: run this one-off downgrade with the API stopped.
LOCK TABLE runs IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runs WHERE model_provider_id IS NOT NULL AND model_provider_key_mode = 'operator_key') THEN
        RAISE EXCEPTION 'refusing to roll back 00579: run(s) are still bound to an organization-funded provider; delete them explicitly before downgrading';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE runs DROP CONSTRAINT runs_model_provider_key_mode_check;
ALTER TABLE runs ADD CONSTRAINT runs_model_provider_key_mode_check
    CHECK (model_provider_key_mode IS NULL OR model_provider_key_mode IN ('user_key'));
