-- +goose Up
-- Issue #5338: an issues-mode prompt run may go on without a human when its last automatic plan
-- cross-check round ends in REVISE. proceed_granted_at records that the server told the worker it may
-- proceed; proceeded_at records that the checked plan was then stored under that grant. Both live on
-- the plan-stage row, which already holds the candidate digest, round and lead_claim_generation.
--
-- Two nullable columns with no default: metadata-only, no table rewrite.
--
-- The migration number is a draft: it is renumbered above the live head at landing.
SET LOCAL lock_timeout = '5s';
ALTER TABLE cross_checks
    ADD COLUMN proceed_granted_at timestamptz,
    ADD COLUMN proceeded_at timestamptz;

-- +goose Down
-- Start the older api FIRST: the new api's claim query reads proceeded_at, so dropping the column
-- while the new api serves breaks claims.
SET LOCAL lock_timeout = '5s';
ALTER TABLE cross_checks
    DROP COLUMN proceed_granted_at,
    DROP COLUMN proceeded_at;
