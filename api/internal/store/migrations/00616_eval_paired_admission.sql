-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Taken before any DDL so contention aborts at this statement with no DDL applied.
-- This ordering is not deadlock-free: admission locks the eval row and then writes
-- trials, while settlement and cancel read trials and then lock the eval row. On
-- an abort the API exits and the deployment restarts it.
LOCK TABLE eval_trials, evals IN ACCESS EXCLUSIVE MODE;

-- Keep the old gate in place if the concurrent build left no usable backstop.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index i
        JOIN pg_attribute first_key ON first_key.attrelid = i.indrelid AND first_key.attnum = i.indkey[0]
        JOIN pg_attribute second_key ON second_key.attrelid = i.indrelid AND second_key.attnum = i.indkey[1]
        WHERE i.indexrelid = to_regclass('eval_trials_one_running_per_candidate_idx')
          AND i.indrelid = 'eval_trials'::regclass
          AND i.indisvalid AND i.indisready AND i.indisunique
          AND i.indnkeyatts = 2 AND i.indnatts = 2
          AND first_key.attname = 'eval_id' AND second_key.attname = 'candidate_id'
          AND pg_get_expr(i.indpred, i.indrelid, true) = 'status = ''running''::text'
    ) THEN
        RAISE EXCEPTION 'eval_trials_one_running_per_candidate_idx is missing, unusable or has the wrong definition; repair the concurrent index before retrying';
    END IF;
END;
$$;
-- +goose StatementEnd

-- Opt-in paired admission: both candidates of one ordinal may run together.
-- Existing rows keep the sequential behaviour.
ALTER TABLE evals ADD COLUMN paired boolean NOT NULL DEFAULT false;

-- paired is create-only: admission and settlement reason about it per eval.
-- +goose StatementBegin
CREATE FUNCTION fn_evals_paired_frozen() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'evals_paired_frozen: evals.paired is fixed at creation' USING ERRCODE = '55000';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER evals_paired_frozen
    BEFORE UPDATE OF paired ON evals
    FOR EACH ROW WHEN (NEW.paired IS DISTINCT FROM OLD.paired)
    EXECUTE FUNCTION fn_evals_paired_frozen();

-- The gate replaces the old one-running-per-eval unique index: a sequential eval
-- still admits one running trial, a paired eval admits the two trials of one
-- ordinal. The no-op eval-row UPDATE serializes every transition into running for
-- an eval. Under READ COMMITTED the second writer waits on the row lock, and the
-- VOLATILE function's next statement then sees the committed peer. Under
-- REPEATABLE READ or SERIALIZABLE a writer whose snapshot predates a concurrent
-- eval-row update gets 40001, including on a legal first transition: a documented
-- difference from the old index for raw SQL at those levels. Every product
-- admitter uses READ COMMITTED. The UPDATE does not fire evals_paired_frozen
-- because its WHEN condition is false for a no-op.
-- +goose StatementBegin
CREATE FUNCTION fn_eval_trials_running_gate() RETURNS trigger LANGUAGE plpgsql VOLATILE AS $$
DECLARE
    is_paired boolean;
BEGIN
    UPDATE evals SET paired = paired WHERE id = NEW.eval_id RETURNING paired INTO is_paired;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'eval_trials_running_gate: eval % does not exist', NEW.eval_id USING ERRCODE = '23503';
    END IF;
    IF EXISTS (
        SELECT 1 FROM eval_trials o
        WHERE o.eval_id = NEW.eval_id AND o.id <> NEW.id AND o.status = 'running'
          AND (NOT is_paired OR o.ordinal <> NEW.ordinal)
    ) THEN
        RAISE EXCEPTION 'eval_trials_running_gate: another trial of this eval is already running'
            USING ERRCODE = '23505', CONSTRAINT = 'eval_trials_running_gate';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER eval_trials_running_gate
    BEFORE INSERT OR UPDATE OF status, ordinal, candidate_id, eval_id ON eval_trials
    FOR EACH ROW WHEN (NEW.status = 'running')
    EXECUTE FUNCTION fn_eval_trials_running_gate();

DROP INDEX eval_trials_one_running_idx;

-- +goose Down
SET LOCAL lock_timeout = '5s';

-- Block concurrent writers, then refuse in three cases. (a) An eval with two running
-- trials is state the restored one-running-per-eval index cannot hold. (b) A stopped
-- paired eval with a running peer is refused because an older binary could not
-- settle that peer. The error for a cancelled eval names the running trial because
-- eval cancel skips that state. (c) An unconfirmed paired draft would be confirmed as sequential
-- under the revision its owner reviewed as paired. Revisions are not bumped here:
-- eval_publication_settings.eval_revision joins on evals.revision.
LOCK TABLE eval_trials, evals IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM eval_trials GROUP BY eval_id HAVING count(*) FILTER (WHERE status = 'running') > 1
    ) THEN
        RAISE EXCEPTION 'refusing to roll back 00616: a paired eval has two running trials; cancel it or wait for its round to finish';
    END IF;
    IF EXISTS (
        SELECT 1 FROM evals e
        WHERE e.paired AND e.status IN ('failed', 'completed')
          AND EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id AND t.status = 'running')
    ) THEN
        RAISE EXCEPTION 'refusing to roll back 00616: a stopped paired eval still has a running peer; wait for maintenance to cancel it or run uzi eval cancel';
    END IF;
    IF EXISTS (
        SELECT 1 FROM evals e
        WHERE e.paired AND e.status = 'cancelled'
          AND EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id AND t.status = 'running')
    ) THEN
        RAISE EXCEPTION 'refusing to roll back 00616: a cancelled paired eval still has a running trial; settle the trial before retrying';
    END IF;
    IF EXISTS (SELECT 1 FROM evals WHERE paired AND status = 'draft') THEN
        RAISE EXCEPTION 'refusing to roll back 00616: an unconfirmed paired draft would lose its mode; delete it or confirm it first';
    END IF;
END;
$$;
-- +goose StatementEnd

-- Down forgets which evals were paired; unfinished paired evals continue under
-- the older sequential admission.
DROP TRIGGER eval_trials_running_gate ON eval_trials;
DROP FUNCTION fn_eval_trials_running_gate();
DROP TRIGGER evals_paired_frozen ON evals;
DROP FUNCTION fn_evals_paired_frozen();
CREATE UNIQUE INDEX eval_trials_one_running_idx ON eval_trials (eval_id) WHERE status = 'running';
ALTER TABLE evals DROP COLUMN paired;
