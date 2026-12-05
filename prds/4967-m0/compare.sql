-- Issue #4967 M1 prototype: the per-case bidirectional EXCEPT ALL harness. Non-normative prototype artifact.
--
-- Run it in ONE psql session after oracle.sql and bounds.sql (the PREPAREd oracle statements are session-local):
--   cat oracle.sql bounds.sql compare.sql | ./proto.sh psql -d proto -v now=2026-11-20T12:00:00Z -v candidate=oracle -f -
--
-- Variables:
--   now        the pinned clock, default 2026-11-20T12:00:00Z (seed.sql's).
--   candidate  the candidate design, default oracle (the oracle compared with itself: every case must give 0 / 0).
--              A candidate is four functions m0.<candidate>_owner_claude, m0.<candidate>_all_claude,
--              m0.<candidate>_owner_codex and m0.<candidate>_all_codex with exactly the oracle's argument list
--              (owner: user_id, now, from, outside_before, bucket_starts, bucket_ends; all: the last five) and
--              exactly the oracle's result columns, types and meaning. A later dispatch loads its candidate
--              functions before this file and passes -v candidate=<name>.
--
-- Per case (a calendar from bounds.sql, a scope, a time zone) and per provider, ONE transaction
-- BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY covers both providers and both sides, so oracle and
-- candidate read the same snapshot. The temp tables are created BEFORE the BEGIN (a read-only transaction may
-- write temp tables but not create them), and cleared before it. Each side is INSERT ... SELECT with an extra
-- row_number() OVER (ORDER BY <the statement's own ORDER BY keys>) column, so a row-order difference is a
-- difference. Then count(oracle EXCEPT ALL candidate) and count(candidate EXCEPT ALL oracle). The session
-- TimeZone is set to a zone different from the case's before BEGIN (the function raises if they were equal), so
-- a candidate that leaned on the session zone would show up. statement_timeout is off and the untimed
-- materialisation may SET LOCAL work_mem = '256MB'. A failing side is recorded as an error row, never skipped.
\set ON_ERROR_STOP on
\if :{?now}
\else
  \set now '2026-11-20T12:00:00Z'
\endif
\if :{?candidate}
\else
  \set candidate oracle
\endif
SET statement_timeout = 0;
SET jit = off;
SELECT set_config('m0.candidate', :'candidate', false) AS _c \gset

-- ---- the oracle as functions ---------------------------------------------------------------------------
-- A PREPAREd statement cannot be the source of an INSERT ... SELECT, so each oracle statement's text is read back
-- from pg_prepared_statements (oracle.sql, verbatim) and wrapped, unchanged, as the body of a SQL function with
-- the same parameters. The declared result columns are checked by the server against the statement.
DO $gen$
DECLARE
    r record;
    v_cols text;
BEGIN
    IF (SELECT count(*) FROM pg_prepared_statements WHERE name LIKE 'm0\_oracle\_%') <> 4 THEN
        RAISE EXCEPTION 'load oracle.sql in this session first (4 prepared m0_oracle_* statements expected)';
    END IF;
    FOR r IN SELECT name, statement, parameter_types FROM pg_prepared_statements WHERE name LIKE 'm0\_oracle\_%' LOOP
        v_cols := CASE WHEN r.name LIKE '%claude'
            THEN 'user_id uuid, user_secret_id uuid, label text, deleted boolean, disabled boolean, email text, first_sample timestamptz, ords int[], samples bigint[], five_n bigint[], five_max int[], seven_n bigint[], seven_max int[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
            ELSE 'user_id uuid, provider_account_id uuid, deleted boolean, aliases text[], alias_disabled boolean[], email text, first_sample timestamptz, window_id text, window_slot text, window_seconds bigint, window_rank bigint, window_total bigint, ords int[], samples bigint[], reported bigint[], max_used float8[], approx boolean[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
            END;
        EXECUTE format('CREATE OR REPLACE FUNCTION m0.%I(%s) RETURNS TABLE (%s) LANGUAGE sql STABLE AS %L',
                       substr(r.name, 4), array_to_string(r.parameter_types, ', '), v_cols,
                       substr(r.statement, position('-- name:' IN r.statement)));
    END LOOP;
END
$gen$;

-- ---- cases -----------------------------------------------------------------------------------------------
-- 8 calendars x 2 zones = 16 cases, each run for both providers. session_tz is the zone the session is set to.
DROP TABLE IF EXISTS m0.cases;
CREATE TABLE m0.cases AS
SELECT row_number() OVER (ORDER BY z.zi, s.si) AS case_id,
       format('%s %s', s.label, s.win) AS name, s.scope, s.owner_email, s.win, z.tz, z.session_tz
FROM (VALUES (1, 'admin all-users', 'admin', NULL, '7d'),
             (2, 'admin all-users', 'admin', NULL, '30d'),
             (3, 'admin all-users', 'admin', NULL, '90d'),
             (4, 'owner evid-0002', 'owner', 'evid-0002@e2e', '7d'),
             (5, 'owner evid-0002', 'owner', 'evid-0002@e2e', '30d'),
             (6, 'owner evid-0002', 'owner', 'evid-0002@e2e', '90d'),
             (7, 'owner evid-0001', 'owner', 'evid-0001@e2e', 'all'),
             (8, 'admin all-users', 'admin', NULL, 'all')) s(si, label, scope, owner_email, win)
CROSS JOIN (VALUES (1, 'UTC', 'America/Los_Angeles'), (2, 'Asia/Kolkata', 'Pacific/Auckland')) z(zi, tz, session_tz);

-- ---- temp tables, created BEFORE any BEGIN -----------------------------------------------------------------
DROP TABLE IF EXISTS pg_temp.m0_o_claude, pg_temp.m0_c_claude, pg_temp.m0_o_codex, pg_temp.m0_c_codex, pg_temp.m0_results;
CREATE TEMP TABLE m0_o_claude ON COMMIT PRESERVE ROWS AS
    SELECT o.*, 0::bigint AS rn FROM m0.oracle_all_claude(NULL, NULL, NULL, NULL, NULL) o WITH NO DATA;
CREATE TEMP TABLE m0_c_claude ON COMMIT PRESERVE ROWS AS
    SELECT o.*, 0::bigint AS rn FROM m0.oracle_all_claude(NULL, NULL, NULL, NULL, NULL) o WITH NO DATA;
CREATE TEMP TABLE m0_o_codex ON COMMIT PRESERVE ROWS AS
    SELECT o.*, 0::bigint AS rn FROM m0.oracle_all_codex(NULL, NULL, NULL, NULL, NULL) o WITH NO DATA;
CREATE TEMP TABLE m0_c_codex ON COMMIT PRESERVE ROWS AS
    SELECT o.*, 0::bigint AS rn FROM m0.oracle_all_codex(NULL, NULL, NULL, NULL, NULL) o WITH NO DATA;
CREATE TEMP TABLE m0_results (
    case_id int, provider text, oracle_rows bigint, cand_rows bigint, only_oracle bigint, only_cand bigint,
    ms numeric, error text
) ON COMMIT PRESERVE ROWS;

-- ---- one case, both providers ------------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION m0.run_case(p_case int, p_candidate text, p_now timestamptz) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    c m0.cases%ROWTYPE;
    b m0.bounds_t;
    uid uuid;
    prov text;
    keys text;
    t0 timestamptz;
    n_o bigint;
    n_c bigint;
    d_oc bigint;
    d_co bigint;
BEGIN
    SELECT * INTO STRICT c FROM m0.cases WHERE case_id = p_case;
    IF current_setting('TimeZone') = c.tz THEN
        RAISE EXCEPTION 'session TimeZone % equals the case zone', c.tz;
    END IF;
    IF c.scope = 'owner' THEN
        SELECT id INTO STRICT uid FROM users WHERE email = c.owner_email;
    END IF;
    b := m0.case_bounds(p_now, c.tz, c.win, m0.scope_earliest(c.scope = 'admin', uid));
    PERFORM m0.check_bounds(b);
    FOREACH prov IN ARRAY ARRAY['claude', 'codex'] LOOP
        t0 := clock_timestamp();
        keys := CASE prov WHEN 'claude' THEN 'o.user_id, o.user_secret_id'
                          ELSE 'o.user_id, o.provider_account_id, o.window_rank' END;
        BEGIN
            FOR i IN 1..2 LOOP   -- 1 = oracle, 2 = candidate
                IF c.scope = 'owner' THEN
                    EXECUTE format('INSERT INTO pg_temp.%I SELECT o.*, row_number() OVER (ORDER BY %s) FROM m0.%I($1, $2, $3, $4, $5, $6) o',
                                   CASE i WHEN 1 THEN 'm0_o_' ELSE 'm0_c_' END || prov, keys,
                                   CASE i WHEN 1 THEN 'oracle' ELSE p_candidate END || '_owner_' || prov)
                        USING uid, b.now_ts, b.from_ts, b.outside_before, b.bucket_starts, b.bucket_ends;
                ELSE
                    EXECUTE format('INSERT INTO pg_temp.%I SELECT o.*, row_number() OVER (ORDER BY %s) FROM m0.%I($1, $2, $3, $4, $5) o',
                                   CASE i WHEN 1 THEN 'm0_o_' ELSE 'm0_c_' END || prov, keys,
                                   CASE i WHEN 1 THEN 'oracle' ELSE p_candidate END || '_all_' || prov)
                        USING b.now_ts, b.from_ts, b.outside_before, b.bucket_starts, b.bucket_ends;
                END IF;
            END LOOP;
            EXECUTE format('SELECT (SELECT count(*) FROM pg_temp.m0_o_%1$s), (SELECT count(*) FROM pg_temp.m0_c_%1$s), '
                           '(SELECT count(*) FROM (SELECT * FROM pg_temp.m0_o_%1$s EXCEPT ALL SELECT * FROM pg_temp.m0_c_%1$s) x), '
                           '(SELECT count(*) FROM (SELECT * FROM pg_temp.m0_c_%1$s EXCEPT ALL SELECT * FROM pg_temp.m0_o_%1$s) y)', prov)
                INTO n_o, n_c, d_oc, d_co;
            INSERT INTO pg_temp.m0_results VALUES (p_case, prov, n_o, n_c, d_oc, d_co,
                round(1000 * extract(epoch FROM clock_timestamp() - t0), 1), NULL);
        EXCEPTION WHEN OTHERS THEN
            INSERT INTO pg_temp.m0_results VALUES (p_case, prov, NULL, NULL, NULL, NULL,
                round(1000 * extract(epoch FROM clock_timestamp() - t0), 1), SQLSTATE || ' ' || SQLERRM);
        END;
    END LOOP;
END
$$;

-- A candidate must provide all four functions (the oracle always does).
DO $chk$
DECLARE
    v_name text;
BEGIN
    FOREACH v_name IN ARRAY ARRAY['owner_claude', 'all_claude', 'owner_codex', 'all_codex'] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
                       WHERE n.nspname = 'm0' AND p.proname = current_setting('m0.candidate') || '_' || v_name) THEN
            RAISE EXCEPTION 'candidate function m0.%_% does not exist', current_setting('m0.candidate'), v_name;
        END IF;
    END LOOP;
END
$chk$;

-- ---- the driver: each case is its own statement sequence, in case order ---------------------------------------
\o /dev/null
SELECT s FROM (
    SELECT c.case_id AS id, 1 AS ord, format('SET TimeZone = %L', c.session_tz) AS s FROM m0.cases c
    UNION ALL SELECT c.case_id, 2, 'TRUNCATE m0_o_claude, m0_c_claude, m0_o_codex, m0_c_codex' FROM m0.cases c
    UNION ALL SELECT c.case_id, 3, 'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY' FROM m0.cases c
    UNION ALL SELECT c.case_id, 4, 'SET LOCAL work_mem = ''256MB''' FROM m0.cases c
    UNION ALL SELECT c.case_id, 5, format('SELECT m0.run_case(%s, %L, %L)', c.case_id, :'candidate', :'now') FROM m0.cases c
    UNION ALL SELECT c.case_id, 6, 'COMMIT' FROM m0.cases c
) x ORDER BY id, ord \gexec
\o
RESET TimeZone;

-- ---- report ---------------------------------------------------------------------------------------------------
\echo
\echo 'candidate:' :candidate '  now:' :now
SELECT r.case_id AS id, c.name, c.tz, c.session_tz, r.provider, r.oracle_rows, r.cand_rows,
       r.only_oracle AS "oracle-cand", r.only_cand AS "cand-oracle", r.ms, r.error
FROM m0_results r JOIN m0.cases c USING (case_id)
ORDER BY r.case_id, r.provider;

SELECT count(*) AS comparisons, count(DISTINCT case_id) AS cases,
       count(*) FILTER (WHERE error IS NOT NULL) AS errors,
       coalesce(sum(only_oracle + only_cand), 0) AS total_diff_rows,
       count(*) FILTER (WHERE oracle_rows = 0) AS empty_oracle_results
FROM m0_results;

DO $verdict$
DECLARE
    v_want int := (SELECT count(*) FROM m0.cases) * 2;
    v_have int; v_err int; v_diff bigint;
BEGIN
    SELECT count(*), count(*) FILTER (WHERE error IS NOT NULL), coalesce(sum(only_oracle + only_cand), 0)
      INTO v_have, v_err, v_diff FROM m0_results;
    IF v_have <> v_want OR v_err > 0 OR v_diff > 0 THEN
        RAISE EXCEPTION 'COMPARE FAIL: % of % comparisons ran, % errors, % differing rows', v_have, v_want, v_err, v_diff;
    END IF;
    RAISE NOTICE 'COMPARE PASS: % of % comparisons ran, 0 errors, 0 differing rows', v_have, v_want;
END
$verdict$;
