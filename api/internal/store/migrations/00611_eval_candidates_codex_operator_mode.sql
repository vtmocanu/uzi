-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

-- Preserve the older grading signatures for API images that do not pass frozen mode.
-- +goose StatementBegin
CREATE FUNCTION fn_codex_operator_eval_protocol_admits(caps text[], engine text, provider_key_mode text)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT engine IS DISTINCT FROM 'codex'
        OR provider_key_mode IS DISTINCT FROM 'operator_key'
        OR COALESCE(ARRAY['codex_provider_v1', 'codex_harness_v1', 'codex_runtime_v2', 'codex_runtime_v3',
            'codex_provider_operator_v1', 'codex_provider_operator_eval_v1']::text[] <@ caps, false);
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION fn_eval_grade_protocol_admits(caps text[], engine text, provider_bound boolean, provider_key_mode text)
RETURNS boolean LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT fn_eval_grade_protocol_admits(caps, engine, provider_bound)
        AND fn_codex_operator_eval_protocol_admits(caps, engine, provider_key_mode);
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION fn_eval_grade_run_protocol_admits(caps text[], engine text, provider_bound boolean, provider_key_mode text, grade_run_id uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT fn_eval_grade_protocol_admits(caps, engine, provider_bound, provider_key_mode) AND (
        COALESCE('eval_grade_pairwise_v1' = ANY(caps), false) OR NOT EXISTS (
            SELECT 1 FROM eval_gradings WHERE run_id = grade_run_id AND mode = 'pairwise'
        )
    );
$$;
-- +goose StatementEnd

-- PRD #5028 M3: widen 00603's candidate CHECK to both supported harnesses.
-- Validate in 00612 so the swap does not scan under the exclusive lock.
ALTER TABLE eval_candidates DROP CONSTRAINT eval_candidates_provider_key_mode_check;
ALTER TABLE eval_candidates ADD CONSTRAINT eval_candidates_provider_key_mode_check
    CHECK (provider_key_mode IN ('user_key', 'operator_key') AND (provider_key_mode <> 'operator_key' OR harness IN ('claude', 'codex'))) NOT VALID;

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
        RAISE EXCEPTION 'refusing to roll back 00611: Codex organization-funded eval state exists (operator_key candidate or reviewer pin)';
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE eval_candidates DROP CONSTRAINT eval_candidates_provider_key_mode_check;
ALTER TABLE eval_candidates ADD CONSTRAINT eval_candidates_provider_key_mode_check
    CHECK (provider_key_mode IN ('user_key', 'operator_key') AND (provider_key_mode <> 'operator_key' OR harness = 'claude'));

DROP FUNCTION fn_eval_grade_run_protocol_admits(text[], text, boolean, text, uuid);
DROP FUNCTION fn_eval_grade_protocol_admits(text[], text, boolean, text);
DROP FUNCTION fn_codex_operator_eval_protocol_admits(text[], text, text);
