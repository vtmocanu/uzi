-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

ALTER TABLE eval_gradings ADD COLUMN resolved_model text
    CHECK (char_length(resolved_model) BETWEEN 1 AND 256);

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

ALTER TABLE eval_gradings DROP COLUMN resolved_model;
