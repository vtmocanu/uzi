-- +goose Up
SET LOCAL lock_timeout = '5s';
-- Issue #5068: when the worker's plan-approval timer expires on an unanswered ordinary plan gate,
-- the run must end 'cancelled' (stop_kind='cancelled', stop_reason='plan approval timed out'), not
-- 'failed'. The outcome is decided by one typed server transaction (the worker's
-- plan_approval_expired report, CancelRunByWorkerPlanExpiry), protected against a racing owner
-- verdict.
--
-- plan_expired_at: written ONLY by that expiry terminal. NULL for every other run, with no default,
-- so it is also the provenance bit that tells a plan expiry from an owner cancel on a cancelled row.
ALTER TABLE runs ADD COLUMN plan_expired_at timestamptz;

-- A verdict writer that lost the race to the expiry terminal must not insert its input row or
-- stamp the run. Every verdict writer holds the run row lock until commit (its CTE UPDATE or
-- SELECT ... FOR UPDATE), so a writer blocked behind the expiry resumes after the expiry commits.
-- The new api pods also carry a row-local runs.plan_expired_at IS NULL guard, but an OLD api pod
-- running the pre-change statement (a plan verdict with no expected revision, or the stop/cancel/
-- reject statement CreateStopVerdictInput) has no such guard, so this trigger is the cross-version
-- backstop: it takes the same run row lock (FOR NO KEY UPDATE conflicts with the expiry UPDATE
-- and does not block the run's FK-checked child inserts) and refuses with SQLSTATE UZ417, the
-- next dedicated guard code after UZ415 (follow-up finalize) and UZ416 (fresh resume). The kinds
-- are the plan verdicts and the deliberate-stop kinds CreateStopVerdictInput inserts.
-- +goose StatementBegin
CREATE FUNCTION run_user_inputs_plan_expired() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    expired timestamptz;
BEGIN
    SELECT plan_expired_at INTO expired FROM runs WHERE id = NEW.run_id FOR NO KEY UPDATE;
    IF expired IS NOT NULL THEN
        RAISE EXCEPTION 'plan approval expired; verdict refused' USING ERRCODE = 'UZ417';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER run_user_inputs_plan_expired_trg BEFORE INSERT ON run_user_inputs
FOR EACH ROW WHEN (NEW.kind IN ('approve_plan', 'revise_plan', 'reject_plan', 'cancel', 'stop'))
EXECUTE FUNCTION run_user_inputs_plan_expired();

-- +goose Down
SET LOCAL lock_timeout = '5s';
DROP TRIGGER IF EXISTS run_user_inputs_plan_expired_trg ON run_user_inputs;
DROP FUNCTION IF EXISTS run_user_inputs_plan_expired();
ALTER TABLE runs DROP COLUMN IF EXISTS plan_expired_at;
