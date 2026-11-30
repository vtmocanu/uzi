-- +goose Up
SET LOCAL lock_timeout = '5s';

CREATE INDEX evals_progress_scan_idx ON evals (created_at, id) WHERE status = 'running';
CREATE INDEX evals_expiry_scan_idx ON evals (finished_at, id) WHERE finished_at IS NOT NULL;

-- +goose Down
DROP INDEX evals_expiry_scan_idx;
DROP INDEX evals_progress_scan_idx;
