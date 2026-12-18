-- +goose Up
SET LOCAL lock_timeout = '5s';

-- Issue #5142: the owner of a running eval may extend its per-trial wall limit.
--
-- Taken before any DDL so contention aborts at this statement with no DDL applied.
-- Same order as the paired-admission migration: eval_trials, then evals.
LOCK TABLE eval_trials, evals IN ACCESS EXCLUSIVE MODE;

-- INVARIANT. For a stamped trial,
--   wall_deadline_at = first claim time + evals.trial_wall_seconds + wall_extension_seconds.
-- The first stamp establishes it and every later move preserves it, both enforced by
-- fn_eval_trial_immutable_deadline below. A trial that is not yet stamped carries 0.
-- Rows stamped before this migration are not re-verified.
ALTER TABLE eval_trials
    ADD COLUMN wall_extension_seconds integer NOT NULL DEFAULT 0 CHECK (wall_extension_seconds >= 0),
    ADD CONSTRAINT eval_trials_wall_extension_stamped CHECK (wall_deadline_at IS NOT NULL OR wall_extension_seconds = 0);

-- The append-only ledger of owner extensions. seconds is the amount one request added
-- and wall_seconds_after the eval's effective per-trial limit once it was applied.
-- created_txid is set by the trigger below, never by the writer: it binds a deadline move
-- to the transaction that appended the row that pays for it.
-- eval_wall_extension_deliveries (one row per extension and extended running trial,
-- keyed by (extension_id, trial_id)) records whether the worker holding the claim has
-- been told the new limit. claim_generation names the claim the row currently targets:
-- a reclaim by a worker advertising eval_wall_extend_v1 re-keys a pending row in place
-- rather than adding a row per generation; any other reclaimer fails it in place.
CREATE TABLE eval_wall_extensions (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    eval_id uuid NOT NULL REFERENCES evals(id) ON DELETE CASCADE,
    seconds integer NOT NULL CHECK (seconds > 0),
    wall_seconds_after integer NOT NULL CHECK (wall_seconds_after > 0),
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 256),
    created_by uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    created_txid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    UNIQUE (eval_id, idempotency_key),
    UNIQUE (eval_id, id)
);

-- The trial side of the composite key is the standalone unique index
-- eval_trials_eval_id_id_key, created by the trial holdout parent index migration
-- and already the parent of eval_trial_holdout_outcomes.
CREATE TABLE eval_wall_extension_deliveries (
    eval_id uuid NOT NULL,
    extension_id uuid NOT NULL,
    trial_id uuid NOT NULL,
    FOREIGN KEY (eval_id, extension_id) REFERENCES eval_wall_extensions(eval_id, id) ON DELETE CASCADE,
    FOREIGN KEY (eval_id, trial_id) REFERENCES eval_trials(eval_id, id) ON DELETE CASCADE,
    claim_generation bigint NOT NULL CHECK (claim_generation > 0),
    target_deadline_at timestamptz NOT NULL,
    state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'applied', 'failed')),
    resolved_at timestamptz,
    CHECK ((state = 'pending') = (resolved_at IS NULL)),
    PRIMARY KEY (extension_id, trial_id)
);
CREATE INDEX eval_wall_extension_deliveries_trial_gen_idx
    ON eval_wall_extension_deliveries (trial_id, claim_generation);

-- WRITER CONTRACT. Every product writer of eval_wall_extensions holds the eval row
-- lock, then the run row lock of every running trial, runs under READ COMMITTED, and
-- appends at most one ledger row per transaction. After appending it moves every
-- locked, stamped, still-running trial whose deadline has not passed (an expired one
-- is left for its sweep) and then runs the backstop
--   UPDATE eval_trials SET wall_extension_seconds = wall_extension_seconds
--   WHERE eval_id = $1 AND status = 'running' AND wall_deadline_at IS NULL
-- so a concurrent REPEATABLE READ stamper whose snapshot predates the append fails
-- 40001 instead of committing a short wall (the trigger alone cannot stop it). The run
-- row lock is load-bearing: the claim holds it until its stamp commits, so an append
-- cannot slip in after a claim's stamp read the ledger and before it committed. The
-- deadline trigger below binds a move to the rows its own transaction appended
-- (created_txid), so a move paid for by only one of two rows appended in one
-- transaction is refused. Store tests write raw SQL directly and need not lock.
-- TRIGGER SCOPE. Application writes only. A superuser disabling triggers, TRUNCATE and a
-- logical restore bypass them.

-- The function must stay VOLATILE, never STABLE: each of its statements must take a fresh
-- snapshot, so a READ COMMITTED stamp that waited on a row lock while an extension
-- committed sees that committed ledger row and raises 40001. A STABLE function reads the
-- calling statement's older snapshot and would let that stamp commit a short wall.
--
-- SEARCH PATH. The function is SECURITY INVOKER, so unqualified names would resolve
-- through the caller's search_path, where pg_temp is searched first for relations: a
-- temp table or a SET LOCAL search_path shadow named eval_wall_extensions, runs or evals
-- could fabricate the backing for a move. The ALTER FUNCTION below pins the path with
-- pg_temp last.
--
-- CASES for an UPDATE OF wall_deadline_at, wall_extension_seconds:
-- 1. Both columns unchanged: return NEW. Tested before the ledger is read, because every
--    reclaim stamp fires the trigger.
-- 2. First stamp (OLD deadline NULL, NEW not NULL): the trial must be running. A counter
--    that differs from the ledger total raises 40001, which the claim's stamp savepoint
--    retries, so an old replica's base-only stamp never commits a short wall. The deadline
--    must equal the run's claim time plus the base limit plus the total. IS DISTINCT FROM
--    is deliberate: a plain inequality is NULL for a missing run or claim time and would
--    let the stamp through.
-- 3. Move of a set deadline: all of the following. Both rows running. The counter rose
--    and equals the ledger total. The rise equals the sum of the ledger rows this very
--    transaction appended (created_txid). The deadline rose by exactly the rise.
-- 4. Anything else raises 23514: earlier, NULL, unbacked, wrong amount, settled, or a
--    counter change on an unstamped row.
-- INSERT: the trial carries no deadline and no extension.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION fn_eval_trial_immutable_deadline() RETURNS trigger LANGUAGE plpgsql VOLATILE AS $$
DECLARE
    total bigint;
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.wall_deadline_at IS NOT NULL OR NEW.wall_extension_seconds <> 0 THEN
            RAISE EXCEPTION 'eval trial deadline is set at first claim, not at insert' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.wall_deadline_at IS NOT DISTINCT FROM OLD.wall_deadline_at
       AND NEW.wall_extension_seconds IS NOT DISTINCT FROM OLD.wall_extension_seconds THEN
        RETURN NEW;
    END IF;

    SELECT COALESCE(sum(w.seconds), 0) INTO total FROM eval_wall_extensions w WHERE w.eval_id = NEW.eval_id;

    IF OLD.wall_deadline_at IS NULL AND NEW.wall_deadline_at IS NOT NULL THEN
        IF NEW.status IS DISTINCT FROM 'running' THEN
            RAISE EXCEPTION 'eval trial deadline may only be set on a running trial' USING ERRCODE = '23514';
        END IF;
        IF NEW.wall_extension_seconds IS DISTINCT FROM total THEN
            RAISE EXCEPTION 'eval trial extension counter does not match the extension ledger' USING ERRCODE = '40001';
        END IF;
        IF NEW.wall_deadline_at IS DISTINCT FROM
            (SELECT r.claimed_at FROM runs r WHERE r.id = NEW.run_id)
            + make_interval(secs => (SELECT e.trial_wall_seconds FROM evals e WHERE e.id = NEW.eval_id) + total) THEN
            RAISE EXCEPTION 'eval trial deadline must be first claim time plus the trial limit and its extensions' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.wall_deadline_at IS NOT NULL
       AND OLD.status = 'running' AND NEW.status = 'running'
       AND NEW.wall_extension_seconds > OLD.wall_extension_seconds
       AND NEW.wall_extension_seconds = total
       AND NEW.wall_extension_seconds - OLD.wall_extension_seconds = (
           SELECT COALESCE(sum(w.seconds), 0) FROM eval_wall_extensions w
           WHERE w.eval_id = NEW.eval_id AND w.created_txid = pg_current_xact_id())
       AND NEW.wall_deadline_at = OLD.wall_deadline_at
           + make_interval(secs => NEW.wall_extension_seconds - OLD.wall_extension_seconds) THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'eval trial deadline may only move forward through a recorded eval extension' USING ERRCODE = '23514';
END;
$$;
-- +goose StatementEnd

-- The tables live in whatever schema the migration runs in, so the path is built from
-- current_schema() (as 00559 does) instead of hard-coding public.
-- +goose StatementBegin
DO $$
BEGIN
    EXECUTE format('ALTER FUNCTION fn_eval_trial_immutable_deadline() SET search_path = pg_catalog, %I, pg_temp', current_schema());
END
$$;
-- +goose StatementEnd

-- The trigger gains INSERT and the counter column, so it is replaced rather than altered.
DROP TRIGGER eval_trials_immutable_deadline ON eval_trials;
CREATE TRIGGER eval_trials_immutable_deadline
    BEFORE INSERT OR UPDATE OF wall_deadline_at, wall_extension_seconds ON eval_trials
    FOR EACH ROW EXECUTE FUNCTION fn_eval_trial_immutable_deadline();

-- The ledger is append-only. INSERT stamps created_txid and ignores a supplied value.
-- UPDATE is refused outright. DELETE is refused while the eval is unfinished or has a
-- running trial (a stopped paired eval can keep a running peer), because the deadline
-- trigger and the delivery rows are anchored on the ledger. The foreign-key cascades of
-- an eval, repo or connection delete pass: the deleted parent is invisible to the
-- EXISTS below, so the one subquery over evals short-circuits. Same search path pin.
-- +goose StatementBegin
CREATE FUNCTION fn_eval_wall_extension_append_only() RETURNS trigger LANGUAGE plpgsql VOLATILE AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        NEW.created_txid := pg_current_xact_id();
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'eval wall extensions are append-only' USING ERRCODE = '23514';
    END IF;
    IF EXISTS (
        SELECT 1 FROM evals e
        WHERE e.id = OLD.eval_id
          AND (e.finished_at IS NULL
               OR EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id AND t.status = 'running'))
    ) THEN
        RAISE EXCEPTION 'eval wall extensions cannot be deleted while the eval is unfinished or has a running trial' USING ERRCODE = '23514';
    END IF;
    RETURN OLD;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
BEGIN
    EXECUTE format('ALTER FUNCTION fn_eval_wall_extension_append_only() SET search_path = pg_catalog, %I, pg_temp', current_schema());
END
$$;
-- +goose StatementEnd

CREATE TRIGGER eval_wall_extensions_append_only
    BEFORE INSERT OR UPDATE OR DELETE ON eval_wall_extensions
    FOR EACH ROW EXECUTE FUNCTION fn_eval_wall_extension_append_only();

-- +goose Down
SET LOCAL lock_timeout = '5s';

-- Block concurrent writers, then check for state the strict trigger cannot hold.
-- Same order as the paired-admission Down: eval_trials, then evals, then the new tables.
LOCK TABLE eval_trials, evals IN ACCESS EXCLUSIVE MODE;
LOCK TABLE eval_wall_extensions, eval_wall_extension_deliveries IN ACCESS EXCLUSIVE MODE;

-- Refuse while an extension belongs to an eval that is not finished (draft, running or
-- grading) or that still has a running trial (a stopped paired eval can keep a running
-- peer). This Down drops the ledger and the delivery rows, so it must not run while a
-- trial may still be executing against an extended deadline.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM eval_wall_extensions w
        JOIN evals e ON e.id = w.eval_id
        WHERE e.finished_at IS NULL
           OR EXISTS (SELECT 1 FROM eval_trials t WHERE t.eval_id = e.id AND t.status = 'running')
    ) THEN
        RAISE EXCEPTION 'refusing to roll back 00619: an eval with an extended trial time limit is unfinished or has a running trial; let it finish or cancel it first';
    END IF;
END;
$$;
-- +goose StatementEnd

-- The 00562 body again. CREATE OR REPLACE without a SET clause also clears the pinned
-- search_path. The old trigger fired on UPDATE of the deadline only, and it is recreated
-- before the column goes so nothing depends on the column. No CASCADE anywhere.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION fn_eval_trial_immutable_deadline() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.wall_deadline_at IS NOT NULL AND NEW.wall_deadline_at IS DISTINCT FROM OLD.wall_deadline_at THEN
        RAISE EXCEPTION 'eval trial deadline is immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
DROP TRIGGER eval_trials_immutable_deadline ON eval_trials;
CREATE TRIGGER eval_trials_immutable_deadline
    BEFORE UPDATE OF wall_deadline_at ON eval_trials
    FOR EACH ROW EXECUTE FUNCTION fn_eval_trial_immutable_deadline();

DROP TRIGGER eval_wall_extensions_append_only ON eval_wall_extensions;
DROP FUNCTION fn_eval_wall_extension_append_only();

ALTER TABLE eval_trials
    DROP CONSTRAINT eval_trials_wall_extension_stamped,
    DROP COLUMN wall_extension_seconds;
DROP TABLE eval_wall_extension_deliveries;
DROP TABLE eval_wall_extensions;
