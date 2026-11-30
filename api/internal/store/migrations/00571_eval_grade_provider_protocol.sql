-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION fn_eval_grade_protocol_admits(caps text[], engine text, provider_bound boolean)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT COALESCE('eval_grade_v1' = ANY(caps) AND (
        NOT provider_bound OR 'eval_grade_provider_v1' = ANY(caps) AND CASE engine
            WHEN 'claude' THEN ARRAY['claude_provider_v1', 'claude_provider_judge_v1']::text[] <@ caps
            WHEN 'codex' THEN ARRAY['codex_provider_v1', 'codex_provider_checker_v1',
                'codex_harness_v1', 'codex_runtime_v2', 'codex_runtime_v3']::text[] <@ caps
            ELSE false
        END
    ), false);
$$;
-- +goose StatementEnd

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

LOCK TABLE runs, evals, eval_gradings IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM runs WHERE kind = 'eval_grade')
       OR EXISTS (SELECT 1 FROM evals WHERE grade_config IS NOT NULL) THEN
        RAISE EXCEPTION 'refusing grading rollback: grading configuration or run history remains';
    END IF;
END;
$$;
-- +goose StatementEnd

DROP FUNCTION fn_eval_grade_protocol_admits(text[], text, boolean);
