-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

ALTER TABLE eval_gradings ADD COLUMN resolved_model text
    CHECK (char_length(resolved_model) BETWEEN 1 AND 256);

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

ALTER TABLE eval_gradings DROP COLUMN resolved_model;
