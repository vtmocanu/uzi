-- +goose Up
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

CREATE TABLE eval_weights (
    owner_user_id uuid PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    quality smallint NOT NULL CHECK (quality BETWEEN 0 AND 10000),
    cost smallint NOT NULL CHECK (cost BETWEEN 0 AND 10000),
    active_time smallint NOT NULL CHECK (active_time BETWEEN 0 AND 10000),
    CHECK (quality + cost + active_time > 0)
);

-- +goose Down
SET LOCAL lock_timeout = '5s';
SET LOCAL transaction_timeout = '30s';

DROP TABLE eval_weights;
