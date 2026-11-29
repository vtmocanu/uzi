-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION fn_eval_grade_protocol_admits(caps text[], engine text, provider_bound boolean)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT COALESCE('eval_grade_v1' = ANY(caps) AND (
        NOT provider_bound OR CASE engine
            WHEN 'claude' THEN ARRAY['claude_provider_v1', 'claude_provider_judge_v1']::text[] <@ caps
            WHEN 'codex' THEN ARRAY['codex_provider_v1', 'codex_provider_checker_v1',
                'codex_harness_v1', 'codex_runtime_v2', 'codex_runtime_v3']::text[] <@ caps
            ELSE false
        END
    ), false);
$$;
-- +goose StatementEnd

-- +goose Down
DROP FUNCTION fn_eval_grade_protocol_admits(text[], text, boolean);
