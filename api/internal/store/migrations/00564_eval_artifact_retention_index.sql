-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE INDEX eval_trials_retained_bytes_idx ON eval_trials (eval_id)
    WHERE patch IS NOT NULL OR neutral_pack IS NOT NULL;

-- +goose Down
DROP INDEX eval_trials_retained_bytes_idx;
