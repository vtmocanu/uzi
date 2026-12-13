-- +goose NO TRANSACTION
-- +goose Up

-- Build the per-candidate backstop without blocking writes to retained trials.
-- The old running index stays in force. Replace any invalid index left by an
-- interrupted build before retrying.
DROP INDEX CONCURRENTLY IF EXISTS eval_trials_one_running_per_candidate_idx;
CREATE UNIQUE INDEX CONCURRENTLY eval_trials_one_running_per_candidate_idx
    ON eval_trials (eval_id, candidate_id) WHERE status = 'running';

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS eval_trials_one_running_per_candidate_idx;
