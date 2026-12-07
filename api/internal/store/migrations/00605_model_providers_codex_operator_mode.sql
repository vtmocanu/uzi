-- +goose Up
SET LOCAL lock_timeout = '5s';

-- PRD #5028 M1: admins can stage Codex operator definitions. Recipient access
-- stays closed through the API visibility, source, claim and grant fences.
ALTER TABLE model_providers DROP CONSTRAINT model_providers_operator_engine_check;

-- +goose Down
SET LOCAL lock_timeout = '5s';

-- Serialize the guard and constraint restoration with definition creation.
LOCK TABLE model_providers IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM model_providers WHERE engine = 'codex' AND credential_mode = 'operator_key') THEN
        RAISE EXCEPTION 'refusing to roll back Codex operator mode: Codex operator-key provider definition(s) exist';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE model_providers ADD CONSTRAINT model_providers_operator_engine_check
    CHECK (credential_mode IS DISTINCT FROM 'operator_key' OR engine = 'claude');
