-- Issue #4838: validate the widened publication hold CHECK after the runs lock has been released.
-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE run_publication_resume VALIDATE CONSTRAINT run_publication_resume_hold_reason_check;

-- +goose Down
-- Validation cannot introduce data that the preceding migration could not already accept.
SELECT 1;
