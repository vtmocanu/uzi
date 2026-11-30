-- Issue #4838: a worker-reported publication owner hold, publication_forge_auth_rejected, for a
-- forge that rejected the publication credential. It rides the existing #1324 publication park
-- (recovery_wait / forge_unreachable / phase publication / NULL stamp). The new runs column is the
-- same-generation fence: while it equals claim_generation, it refuses a late same-generation
-- report onto the queued row after Resume, a late unstamped failed report (and the branch_moved
-- supersede), and a same-generation readoption. It does not cover completed or awaiting_* reports
-- onto the recovery_wait row. A newer claim moves claim_generation past it, which lifts the fence
-- without any clearing write.

-- +goose Up
-- The first statement: both statements below wait on locks, so the bound must cover them. A lock
-- wait past it fails the migration, which can be rerun.
SET LOCAL lock_timeout = '5s';
-- runs is hot: its ALTER runs FIRST so its lock is taken before anything else (the same ordering
-- rule as 00391). The column is nullable with no default, so it is a catalog-only change.
ALTER TABLE runs ADD COLUMN publication_auth_hold_generation bigint NULL;
-- The side table is tiny; swap its hold_reason CHECK for the six-value set. Pin the constraint
-- name first: a renamed or missing constraint must fail the migration, not drop something else.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                   WHERE conrelid = 'run_publication_resume'::regclass
                     AND conname = 'run_publication_resume_hold_reason_check' AND contype = 'c') THEN
        RAISE EXCEPTION 'run_publication_resume_hold_reason_check CHECK constraint not found';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE run_publication_resume DROP CONSTRAINT run_publication_resume_hold_reason_check;
ALTER TABLE run_publication_resume ADD CONSTRAINT run_publication_resume_hold_reason_check
    CHECK (hold_reason IN (
        'publication_retry_exhausted', 'publication_model_required',
        'publication_source_unavailable', 'publication_intent_mismatch',
        'publication_custodian_unavailable', 'publication_forge_auth_rejected'));

-- +goose Down
SET LOCAL lock_timeout = '5s';
-- Lock order matches 00391: runs, then run_publication_resume. The next statement takes a fresh
-- READ COMMITTED snapshot after both locks are held.
LOCK TABLE runs IN ACCESS EXCLUSIVE MODE;
LOCK TABLE run_publication_resume IN ACCESS EXCLUSIVE MODE;
-- A live auth hold, or the history of one, has no pre-00573 equivalent: relabelling it would
-- fabricate a classification, and dropping the fence would let a late report end a live hold.
-- Refuse while any side row (in any state) carries the reason, or any non-terminal run is fenced.
-- +goose StatementBegin
DO $$
DECLARE
    n bigint;
    m bigint;
BEGIN
    -- A stricter isolation level could retain a snapshot from before the locks.
    IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'publication hold forge auth schema downgrade requires READ COMMITTED';
    END IF;
    SELECT count(*) INTO n FROM run_publication_resume WHERE hold_reason = 'publication_forge_auth_rejected';
    SELECT count(*) INTO m FROM runs
    WHERE status NOT IN ('completed', 'failed', 'cancelled')
      AND publication_auth_hold_generation = claim_generation;
    IF n > 0 OR m > 0 THEN
        RAISE EXCEPTION 'refusing to roll back 00573: % publication row(s) carry publication_forge_auth_rejected and % live run(s) are fenced; Resume, Cancel or finish those runs first', n, m;
    END IF;
END
$$;
-- +goose StatementEnd
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                   WHERE conrelid = 'run_publication_resume'::regclass
                     AND conname = 'run_publication_resume_hold_reason_check' AND contype = 'c') THEN
        RAISE EXCEPTION 'run_publication_resume_hold_reason_check CHECK constraint not found';
    END IF;
END
$$;
-- +goose StatementEnd
ALTER TABLE run_publication_resume DROP CONSTRAINT run_publication_resume_hold_reason_check;
ALTER TABLE run_publication_resume ADD CONSTRAINT run_publication_resume_hold_reason_check
    CHECK (hold_reason IN (
        'publication_retry_exhausted', 'publication_model_required',
        'publication_source_unavailable', 'publication_intent_mismatch',
        'publication_custodian_unavailable'));
ALTER TABLE runs DROP COLUMN publication_auth_hold_generation;
