-- +goose NO TRANSACTION
-- +goose Up

-- Prepare the foreign key's composite parent key without locking writes to
-- retained trial rows during the index build. Retry an interrupted build by
-- replacing its invalid index before the next migration attaches the FK.
DROP INDEX CONCURRENTLY IF EXISTS eval_trials_eval_id_id_key;
CREATE UNIQUE INDEX CONCURRENTLY eval_trials_eval_id_id_key ON eval_trials (eval_id, id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS eval_trials_eval_id_id_key;
