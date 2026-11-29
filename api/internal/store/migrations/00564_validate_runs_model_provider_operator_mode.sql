-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #4540 M2 R14: validates the mode CHECK 00563 added NOT VALID (a write-compatible scan).
ALTER TABLE runs VALIDATE CONSTRAINT runs_model_provider_key_mode_check;

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- A guarded no-op: the constraint stays as 00563 left it. The guard keeps a rollback to the version
-- between 00563 and 00564 in step with 00563's, refused while an operator-bound run exists. The table is
-- locked BEFORE the guard so a binding cannot land between the check and the commit.
LOCK TABLE runs IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runs WHERE model_provider_id IS NOT NULL AND model_provider_key_mode = 'operator_key') THEN
        RAISE EXCEPTION 'refusing to roll back 00564: run(s) are still bound to an organization-funded provider; delete them explicitly before downgrading';
    END IF;
END
$$;
-- +goose StatementEnd
