-- +goose Up
SET LOCAL lock_timeout = '5s';
-- Prompt-run output mode (mr|issues), frozen onto the run row at fire time (#5157)
-- so a claim (and every reclaim) delivers the mode the fire resolved, not whatever
-- the schedule says later. NULL = legacy, unscheduled or CI-repair run.
-- NOT VALID: every existing row is NULL, so validating would only scan the table
-- under the add-column lock; the constraint still checks every new write.
ALTER TABLE runs ADD COLUMN output_mode text;
ALTER TABLE runs ADD CONSTRAINT runs_output_mode_check CHECK (
    output_mode IS NULL
    OR (kind = 'prompt' AND output_mode IN ('mr', 'issues'))
) NOT VALID;

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- Lossy: the frozen modes are discarded.
ALTER TABLE runs DROP CONSTRAINT runs_output_mode_check;
ALTER TABLE runs DROP COLUMN output_mode;
