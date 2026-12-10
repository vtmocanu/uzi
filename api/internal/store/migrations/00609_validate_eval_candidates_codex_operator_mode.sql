-- +goose Up
SET LOCAL lock_timeout = '5s';

ALTER TABLE eval_candidates VALIDATE CONSTRAINT eval_candidates_provider_key_mode_check;

-- The Down keeps the expanded CHECK validated, with the same guard as 00608.
-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

-- Stop the API before downgrading. Reviewer pins live in JSON and have no schema fence
-- against new writes after the downgrade. Lock the parent before the child, as in 00603.
LOCK TABLE evals IN ACCESS EXCLUSIVE MODE;
LOCK TABLE eval_candidates IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM eval_candidates c
        WHERE c.harness = 'codex' AND c.provider_key_mode = 'operator_key'
    ) OR EXISTS (
        SELECT 1 FROM evals e
        WHERE (e.grade_config -> 'lead_reviewer' ->> 'harness' = 'codex'
               AND e.grade_config ->> 'provider_key_mode' = 'operator_key')
           OR (e.grade_config -> 'cross_reviewer' ->> 'harness' = 'codex'
               AND e.grade_config -> 'cross_binding' ->> 'provider_key_mode' = 'operator_key')
    ) THEN
        RAISE EXCEPTION 'refusing to roll back 00609: Codex organization-funded eval state exists (operator_key candidate or reviewer pin)';
    END IF;
END
$$;
-- +goose StatementEnd
