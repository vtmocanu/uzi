-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE run_schedules VALIDATE CONSTRAINT run_schedules_provider_choice_check;

-- +goose Down
-- The constraint is still valid under the prior schema version.
SELECT 1;
