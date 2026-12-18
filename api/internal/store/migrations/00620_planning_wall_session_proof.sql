-- +goose Up
SET LOCAL lock_timeout = '5s';

-- The resume marker is the generation that parked. Later session writes can
-- establish proof for the exact ID without changing the marker.
ALTER TABLE runs
    ADD COLUMN planning_wall_generation bigint,
    ADD COLUMN planning_wall_session_proof_generation bigint,
    ADD COLUMN planning_wall_session_proof_id text;

-- +goose Down
SET LOCAL lock_timeout = '5s';

ALTER TABLE runs
    DROP COLUMN planning_wall_session_proof_id,
    DROP COLUMN planning_wall_session_proof_generation,
    DROP COLUMN planning_wall_generation;
