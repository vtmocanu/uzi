-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE model_providers VALIDATE CONSTRAINT model_providers_operator_all_users_check;

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- A guarded no-op: the constraint stays as 00561 left it. The guard exists so a rollback to a version
-- between 00561 and 00562 is refused while an all-users definition or a named recipient grant exists, in
-- step with 00561. Every table the guard reads is locked BEFORE it, parents first (model_providers, users,
-- then the grants table whose foreign keys reference both), so no grant or all-users write can land between
-- the check and the commit. Run a Down with the API stopped: a transaction holding a lock on users or grants
-- that then touches model_providers can deadlock with this one (PostgreSQL aborts one side, nothing is
-- lost, and lock_timeout bounds the wait).
LOCK TABLE model_providers IN ACCESS EXCLUSIVE MODE;
LOCK TABLE users IN ACCESS EXCLUSIVE MODE;
LOCK TABLE model_provider_grants IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM model_provider_grants) THEN
        RAISE EXCEPTION 'refusing to roll back 00562: recipient grant(s) exist';
    END IF;
    IF EXISTS (SELECT 1 FROM model_providers WHERE operator_all_users) THEN
        RAISE EXCEPTION 'refusing to roll back 00562: all-users organization definition(s) exist';
    END IF;
END
$$;
-- +goose StatementEnd
