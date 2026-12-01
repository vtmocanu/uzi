-- name: GetEvalWeights :one
SELECT quality, cost, active_time
FROM eval_weights WHERE owner_user_id = $1;

-- name: UpsertEvalWeights :exec
INSERT INTO eval_weights (owner_user_id, quality, cost, active_time)
VALUES ($1, $2, $3, $4)
ON CONFLICT (owner_user_id) DO UPDATE SET
    quality = EXCLUDED.quality,
    cost = EXCLUDED.cost,
    active_time = EXCLUDED.active_time;
