-- Issue #4967 M1 prototype: the per-case bidirectional EXCEPT ALL harness. Non-normative prototype artifact.
--
-- Run it in ONE psql session after oracle.sql and bounds.sql (the PREPAREd oracle statements are session-local),
-- ALWAYS with -v ON_ERROR_STOP=1 (the script refuses to run without it):
--   cat oracle.sql bounds.sql compare.sql | ./proto.sh psql -d proto -v ON_ERROR_STOP=1 -v candidate=oracle -f -
--
-- Variables:
--   nows       comma-separated clocks, default 2026-11-20T12:00:00Z (the seed's clock, on the five-minute grid),
--              11:52:30Z and 09:37:30Z (off-grid, before samples that exist), 18:29:59Z (after every sample, one
--              second before Kolkata midnight and already the next local day in Kathmandu). Every case runs at
--              every clock against the same seed, so rollup grains are cut by `now` at different places. A clock
--              exactly at a local midnight is not used. Passing nows requires passing expect (below).
--   expect     the number of comparisons the run must perform (default 336 for the default nows = 4 clocks x 3 zones
--              x 14 calendars x 2 providers). The harness fails if fewer ran; the number is typed here, not derived
--              from the case table it would otherwise just count.
--   relaxed    0 (default) or 1. 1 relaxes the admin identity minimum and the truncated check; use it only after
--              trigger_path.sql, which deletes four fleet identities.
--   candidate  the candidate design, default oracle (the oracle compared with itself: every case must give 0 / 0).
--              A candidate is four functions m0.<candidate>_owner_claude, m0.<candidate>_all_claude,
--              m0.<candidate>_owner_codex and m0.<candidate>_all_codex whose argument TYPES and NAMES (p_user,
--              p_now, p_from, p_outside, p_starts, p_ends; owner has p_user, all has not) and RESULT columns and types
--              are exactly the oracle wrappers' (checked below with pg_get_function_identity_arguments and
--              pg_get_function_result). A later dispatch loads its candidate functions before this file and passes
--              -v candidate=<name>.
--
-- Per case (a calendar from bounds.sql, a scope, a time zone) and per clock, ONE transaction
-- BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY covers both providers and both sides, so oracle and candidate read
-- the same snapshot. The temp tables are created BEFORE the BEGIN (a read-only transaction may write temp tables
-- but not create them), and cleared before it. Each side is INSERT ... SELECT * FROM <function> WITH ORDINALITY:
-- the function's own output position is the last column, so a row-ORDER difference is a difference. Then
-- count(oracle EXCEPT ALL candidate) and count(candidate EXCEPT ALL oracle). The session TimeZone is set to a zone
-- different from the case's before BEGIN (the function raises if they were equal), so a candidate that leaned on
-- the session zone would show up. statement_timeout is off and the untimed materialisation may SET LOCAL work_mem =
-- '256MB'.
--
-- Failure policy. An error INSIDE one provider's evaluation (a statement of either side) is recorded as an error
-- row and fails the verdict; the other provider and the later cases still run. An error OUTSIDE it (the owner
-- lookup, the calendar, check_bounds, a missing candidate function, the type check) is not caught: it aborts the
-- whole run, which exits non-zero because -v ON_ERROR_STOP=1 is required. Nothing is skipped silently.
--
-- The oracle's own result is also checked against the fixture (the case table below): minimum identity rows,
-- truncated, outside_calendar_samples > 0 for the late-history cases, window_total >= 9 for the owners that have the
-- wide-rank fixtures. A failed expectation fails the verdict like a difference does.
-- psql defines ON_ERROR_STOP (as off) even when the command line does not set it, so test its VALUE.
\if :ON_ERROR_STOP
\else
  \set ON_ERROR_STOP on
  \echo 'compare.sql needs -v ON_ERROR_STOP=1 on the psql command line'
  DO $$ BEGIN RAISE EXCEPTION 'compare.sql needs -v ON_ERROR_STOP=1 on the psql command line'; END $$;
\endif
\set ON_ERROR_STOP on
\if :{?nows}
  \if :{?expect}
  \else
    \echo 'compare.sql: passing -v nows=... requires -v expect=<number of comparisons>'
    DO $$ BEGIN RAISE EXCEPTION 'compare.sql: passing -v nows=... requires -v expect=<number of comparisons>'; END $$;
  \endif
\else
  \set nows '2026-11-20T12:00:00Z,2026-11-20T11:52:30Z,2026-11-20T09:37:30Z,2026-11-20T18:29:59Z'
  \set expect 336
\endif
\if :{?candidate}
\else
  \set candidate oracle
\endif
\if :{?relaxed}
\else
  \set relaxed 0
\endif
SET statement_timeout = 0;
SET jit = off;
-- Strict mode: a rollup candidate wrapper RAISES (an error row, a failed verdict) when its provider's rollup is not
-- ready, instead of silently running the oracle. The oracle self-compare and lever1 do not read the state.
SELECT set_config('m0.require_ready', 'on', false) AS _r \gset
SELECT set_config('m0.candidate', :'candidate', false) AS _c \gset

-- ---- the oracle as functions ---------------------------------------------------------------------------
-- A PREPAREd statement cannot be the source of an INSERT ... SELECT, so each oracle statement's text is read back
-- from pg_prepared_statements (oracle.sql, verbatim) and wrapped, unchanged, as the body of a SQL function with
-- the same parameters (given the names the candidates use; the statement text refers to them as $n only). The
-- declared result columns are checked by the server against the statement.
DO $gen$
DECLARE
    r record;
    v_cols text;
    v_args text;
BEGIN
    IF (SELECT count(*) FROM pg_prepared_statements WHERE name LIKE 'm0\_oracle\_%') <> 4 THEN
        RAISE EXCEPTION 'load oracle.sql in this session first (4 prepared m0_oracle_* statements expected)';
    END IF;
    FOR r IN SELECT name, statement, parameter_types FROM pg_prepared_statements WHERE name LIKE 'm0\_oracle\_%' LOOP
        v_cols := CASE WHEN r.name LIKE '%claude'
            THEN 'user_id uuid, user_secret_id uuid, label text, deleted boolean, disabled boolean, email text, first_sample timestamptz, ords int[], samples bigint[], five_n bigint[], five_max int[], seven_n bigint[], seven_max int[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
            ELSE 'user_id uuid, provider_account_id uuid, deleted boolean, aliases text[], alias_disabled boolean[], email text, first_sample timestamptz, window_id text, window_slot text, window_seconds bigint, window_rank bigint, window_total bigint, ords int[], samples bigint[], reported bigint[], max_used float8[], approx boolean[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
            END;
        v_args := CASE WHEN r.name LIKE '%\_owner\_%' THEN 'p_user uuid, ' ELSE '' END
                  || 'p_now timestamptz, p_from timestamptz, p_outside timestamptz, p_starts timestamptz[], p_ends timestamptz[]';
        IF cardinality(r.parameter_types) <> (CASE WHEN r.name LIKE '%\_owner\_%' THEN 6 ELSE 5 END) THEN
            RAISE EXCEPTION 'unexpected parameter count of %', r.name;
        END IF;
        EXECUTE format('CREATE OR REPLACE FUNCTION m0.%I(%s) RETURNS TABLE (%s) LANGUAGE sql STABLE AS %L',
                       substr(r.name, 4), v_args, v_cols,
                       substr(r.statement, position('-- name:' IN r.statement)));
    END LOOP;
END
$gen$;

-- A candidate must provide all four functions, each exactly once, with the oracle wrappers' argument list and
-- result columns (the oracle is its own reference, so candidate=oracle passes trivially).
DO $chk$
DECLARE
    v_name text;
    v_n int;
    v_cres text; v_cargs text; v_ores text; v_oargs text;
BEGIN
    FOREACH v_name IN ARRAY ARRAY['owner_claude', 'all_claude', 'owner_codex', 'all_codex'] LOOP
        SELECT count(*), min(pg_get_function_result(p.oid)), min(pg_get_function_identity_arguments(p.oid))
          INTO v_n, v_cres, v_cargs
          FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
         WHERE n.nspname = 'm0' AND p.proname = current_setting('m0.candidate') || '_' || v_name;
        IF v_n <> 1 THEN
            RAISE EXCEPTION 'candidate function m0.%_% must exist exactly once (found %)', current_setting('m0.candidate'), v_name, v_n;
        END IF;
        SELECT min(pg_get_function_result(p.oid)), min(pg_get_function_identity_arguments(p.oid))
          INTO v_ores, v_oargs
          FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
         WHERE n.nspname = 'm0' AND p.proname = 'oracle_' || v_name;
        IF v_cres IS DISTINCT FROM v_ores THEN
            RAISE EXCEPTION 'candidate m0.%_% result differs from the oracle wrapper''s: % vs %', current_setting('m0.candidate'), v_name, v_cres, v_ores;
        END IF;
        IF v_cargs IS DISTINCT FROM v_oargs THEN
            RAISE EXCEPTION 'candidate m0.%_% arguments differ from the oracle wrapper''s: (%) vs (%)', current_setting('m0.candidate'), v_name, v_cargs, v_oargs;
        END IF;
    END LOOP;
END
$chk$;

-- ---- cases -----------------------------------------------------------------------------------------------
-- 14 calendars x 3 zones = 42 cases (the verdict also demands exactly 42), each run for both providers and every
-- clock. session_tz is the zone the session is set to. late = window=all with an explicit history start
-- (m0.run_case: the Wednesday 13:37Z five days after the owner evid-0001's first sample), so samples lie before
-- `from` and outside_calendar_samples is positive. Expectations (the oracle's own output, checked in run_case):
--   min_c / min_x  minimum distinct identities in the Claude / Codex result (owner evid-0002 has 4 of each,
--                  evid-0001 2, the admin cap is 200);
--   trunc          the oracle must report truncated (admin) or not check it (NULL);
--   out_pos        outside_calendar_samples must be positive;
--   min_wt         the largest window_total of the Codex result must reach this (the rank cap is 8).
DROP TABLE IF EXISTS m0.cases;
CREATE TABLE m0.cases AS
SELECT row_number() OVER (ORDER BY z.zi, s.si) AS case_id,
       format('%s %s%s', s.label, s.win, CASE WHEN s.late THEN ' (late history start)' ELSE '' END) AS name,
       s.scope, s.owner_email, s.win, s.late, z.tz, z.session_tz,
       s.min_c, s.min_x, s.trunc, s.out_pos, s.min_wt
FROM (VALUES (1, 'admin all-users', 'admin', NULL, '7d', false, 200, 200, true, false, 0),
             (2, 'admin all-users', 'admin', NULL, '30d', false, 200, 200, true, false, 0),
             (3, 'admin all-users', 'admin', NULL, '90d', false, 200, 200, true, false, 0),
             (4, 'owner evid-0002', 'owner', 'evid-0002@e2e', '7d', false, 4, 4, NULL, false, 0),
             (5, 'owner evid-0002', 'owner', 'evid-0002@e2e', '30d', false, 4, 4, NULL, false, 0),
             (6, 'owner evid-0002', 'owner', 'evid-0002@e2e', '90d', false, 4, 4, NULL, false, 0),
             (7, 'owner evid-0001', 'owner', 'evid-0001@e2e', 'all', false, 2, 2, NULL, false, 0),
             (8, 'admin all-users', 'admin', NULL, 'all', false, 200, 200, true, false, 0),
             (9, 'owner evid-0060', 'owner', 'evid-0060@e2e', '7d', false, 1, 1, NULL, false, 9),
             (10, 'owner evid-0060', 'owner', 'evid-0060@e2e', 'all', false, 1, 1, NULL, false, 9),
             (11, 'owner evid-0061', 'owner', 'evid-0061@e2e', '7d', false, 1, 2, NULL, false, 9),
             (12, 'owner evid-0061', 'owner', 'evid-0061@e2e', 'all', false, 2, 3, NULL, false, 9),
             (13, 'owner evid-0001', 'owner', 'evid-0001@e2e', 'all', true, 2, 2, NULL, true, 0),
             (14, 'admin all-users', 'admin', NULL, 'all', true, 200, 200, true, true, 0))
     s(si, label, scope, owner_email, win, late, min_c, min_x, trunc, out_pos, min_wt)
CROSS JOIN (VALUES (1, 'UTC', 'America/Los_Angeles'), (2, 'Asia/Kolkata', 'Pacific/Auckland'),
                   (3, 'Asia/Kathmandu', 'Pacific/Chatham')) z(zi, tz, session_tz);

-- ---- temp tables, created BEFORE any BEGIN -----------------------------------------------------------------
-- The last column of each side table is the function's output position ("ordinality"), part of every comparison.
DROP TABLE IF EXISTS pg_temp.m0_o_claude, pg_temp.m0_c_claude, pg_temp.m0_o_codex, pg_temp.m0_c_codex, pg_temp.m0_results;
CREATE TEMP TABLE m0_o_claude ON COMMIT PRESERVE ROWS AS
    SELECT o.* FROM m0.oracle_all_claude(NULL, NULL, NULL, NULL, NULL) WITH ORDINALITY o WITH NO DATA;
CREATE TEMP TABLE m0_c_claude ON COMMIT PRESERVE ROWS AS
    SELECT o.* FROM m0.oracle_all_claude(NULL, NULL, NULL, NULL, NULL) WITH ORDINALITY o WITH NO DATA;
CREATE TEMP TABLE m0_o_codex ON COMMIT PRESERVE ROWS AS
    SELECT o.* FROM m0.oracle_all_codex(NULL, NULL, NULL, NULL, NULL) WITH ORDINALITY o WITH NO DATA;
CREATE TEMP TABLE m0_c_codex ON COMMIT PRESERVE ROWS AS
    SELECT o.* FROM m0.oracle_all_codex(NULL, NULL, NULL, NULL, NULL) WITH ORDINALITY o WITH NO DATA;
CREATE TEMP TABLE m0_results (
    now_ts timestamptz, case_id int, provider text, oracle_rows bigint, cand_rows bigint, only_oracle bigint,
    only_cand bigint, ms numeric, error text, expect_fail text,
    PRIMARY KEY (now_ts, case_id, provider)
) ON COMMIT PRESERVE ROWS;

-- ---- one case at one clock, both providers -----------------------------------------------------------------
CREATE OR REPLACE FUNCTION m0.run_case(p_case int, p_candidate text, p_now timestamptz, p_relaxed boolean) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    c m0.cases%ROWTYPE;
    b m0.bounds_t;
    uid uuid;
    v_earliest timestamptz;
    prov text;
    t0 timestamptz;
    n_o bigint;
    n_c bigint;
    d_oc bigint;
    d_co bigint;
    v_ids bigint;
    v_outside bigint;
    v_trunc boolean;
    v_wt bigint;
    v_min bigint;
    v_exp text;
BEGIN
    -- Everything up to the provider loop fails closed: an exception here is not caught and aborts the run.
    SELECT * INTO STRICT c FROM m0.cases WHERE case_id = p_case;
    IF current_setting('TimeZone') = c.tz THEN
        RAISE EXCEPTION 'session TimeZone % equals the case zone', c.tz;
    END IF;
    IF c.scope = 'owner' THEN
        SELECT id INTO uid FROM users WHERE email = c.owner_email;
        IF uid IS NULL THEN
            RAISE EXCEPTION 'case %: owner % does not exist (seed.sql not loaded?)', p_case, c.owner_email;
        END IF;
    END IF;
    IF c.late THEN
        -- A history start later than the first samples: the Wednesday 13:37Z five days after evid-0001's first
        -- sample (a Monday-based calendar then starts the Monday before it, with older samples outside).
        v_earliest := (date_trunc('day', m0.scope_earliest(false, (SELECT id FROM users WHERE email = 'evid-0001@e2e')) AT TIME ZONE 'UTC')
                       + interval '5 days 13 hours 37 minutes') AT TIME ZONE 'UTC';
    ELSE
        v_earliest := m0.scope_earliest(c.scope = 'admin', uid);
    END IF;
    b := m0.case_bounds(p_now, c.tz, c.win, v_earliest);
    PERFORM m0.check_bounds(b);
    FOREACH prov IN ARRAY ARRAY['claude', 'codex'] LOOP
        t0 := clock_timestamp();
        BEGIN
            FOR i IN 1..2 LOOP   -- 1 = oracle, 2 = candidate
                IF c.scope = 'owner' THEN
                    EXECUTE format('INSERT INTO pg_temp.%I SELECT o.* FROM m0.%I($1, $2, $3, $4, $5, $6) WITH ORDINALITY o',
                                   CASE i WHEN 1 THEN 'm0_o_' ELSE 'm0_c_' END || prov,
                                   CASE i WHEN 1 THEN 'oracle' ELSE p_candidate END || '_owner_' || prov)
                        USING uid, b.now_ts, b.from_ts, b.outside_before, b.bucket_starts, b.bucket_ends;
                ELSE
                    EXECUTE format('INSERT INTO pg_temp.%I SELECT o.* FROM m0.%I($1, $2, $3, $4, $5) WITH ORDINALITY o',
                                   CASE i WHEN 1 THEN 'm0_o_' ELSE 'm0_c_' END || prov,
                                   CASE i WHEN 1 THEN 'oracle' ELSE p_candidate END || '_all_' || prov)
                        USING b.now_ts, b.from_ts, b.outside_before, b.bucket_starts, b.bucket_ends;
                END IF;
            END LOOP;
            EXECUTE format('SELECT (SELECT count(*) FROM pg_temp.m0_o_%1$s), (SELECT count(*) FROM pg_temp.m0_c_%1$s), '
                           '(SELECT count(*) FROM (SELECT * FROM pg_temp.m0_o_%1$s EXCEPT ALL SELECT * FROM pg_temp.m0_c_%1$s) x), '
                           '(SELECT count(*) FROM (SELECT * FROM pg_temp.m0_c_%1$s EXCEPT ALL SELECT * FROM pg_temp.m0_o_%1$s) y)', prov)
                INTO n_o, n_c, d_oc, d_co;
            -- The fixture expectations, read from the ORACLE side.
            IF prov = 'claude' THEN
                SELECT count(*) FILTER (WHERE user_id IS NOT NULL), coalesce(max(outside_calendar_samples), 0),
                       coalesce(bool_or(truncated), false), 0
                  INTO v_ids, v_outside, v_trunc, v_wt FROM pg_temp.m0_o_claude;
                v_min := c.min_c;
            ELSE
                SELECT count(DISTINCT (user_id, provider_account_id)) FILTER (WHERE user_id IS NOT NULL),
                       coalesce(max(outside_calendar_samples), 0), coalesce(bool_or(truncated), false),
                       coalesce(max(window_total), 0)
                  INTO v_ids, v_outside, v_trunc, v_wt FROM pg_temp.m0_o_codex;
                v_min := c.min_x;
            END IF;
            v_exp := NULL;
            IF c.scope = 'admin' AND p_relaxed THEN v_min := 190; END IF;
            IF v_ids < v_min THEN
                v_exp := format('%s identities, want at least %s', v_ids, v_min);
            END IF;
            IF c.trunc IS TRUE AND NOT p_relaxed AND NOT v_trunc THEN
                v_exp := concat_ws('; ', v_exp, 'not truncated');
            END IF;
            IF c.out_pos AND v_outside <= 0 THEN
                v_exp := concat_ws('; ', v_exp, 'outside_calendar_samples is 0');
            END IF;
            IF prov = 'codex' AND v_wt < c.min_wt THEN
                v_exp := concat_ws('; ', v_exp, format('window_total %s, want at least %s', v_wt, c.min_wt));
            END IF;
            INSERT INTO pg_temp.m0_results VALUES (p_now, p_case, prov, n_o, n_c, d_oc, d_co,
                round(1000 * extract(epoch FROM clock_timestamp() - t0), 1), NULL, v_exp);
        EXCEPTION WHEN OTHERS THEN
            INSERT INTO pg_temp.m0_results VALUES (p_now, p_case, prov, NULL, NULL, NULL, NULL,
                round(1000 * extract(epoch FROM clock_timestamp() - t0), 1), SQLSTATE || ' ' || SQLERRM, NULL);
        END;
    END LOOP;
END
$$;

-- ---- the driver: each (clock, case) is its own statement sequence, in clock then case order -------------------
-- m0.cases must be exactly the 42 typed above.
DO $c42$
BEGIN
    IF (SELECT count(*) FROM m0.cases) <> 42 THEN RAISE EXCEPTION 'm0.cases must hold exactly 42 cases'; END IF;
END
$c42$;
\o /dev/null
SELECT s FROM (
    SELECT n.ni AS ni, c.case_id AS id, 1 AS ord, format('SET TimeZone = %L', c.session_tz) AS s
      FROM m0.cases c CROSS JOIN unnest(string_to_array(:'nows', ',')) WITH ORDINALITY n(t, ni)
    UNION ALL SELECT n.ni, c.case_id, 2, 'TRUNCATE m0_o_claude, m0_c_claude, m0_o_codex, m0_c_codex'
      FROM m0.cases c CROSS JOIN unnest(string_to_array(:'nows', ',')) WITH ORDINALITY n(t, ni)
    UNION ALL SELECT n.ni, c.case_id, 3, 'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY'
      FROM m0.cases c CROSS JOIN unnest(string_to_array(:'nows', ',')) WITH ORDINALITY n(t, ni)
    UNION ALL SELECT n.ni, c.case_id, 4, 'SET LOCAL work_mem = ''256MB'''
      FROM m0.cases c CROSS JOIN unnest(string_to_array(:'nows', ',')) WITH ORDINALITY n(t, ni)
    UNION ALL SELECT n.ni, c.case_id, 5, format('SELECT m0.run_case(%s, %L, %L, %L)', c.case_id, :'candidate', btrim(n.t), (:'relaxed' = '1'))
      FROM m0.cases c CROSS JOIN unnest(string_to_array(:'nows', ',')) WITH ORDINALITY n(t, ni)
    UNION ALL SELECT n.ni, c.case_id, 6, 'COMMIT'
      FROM m0.cases c CROSS JOIN unnest(string_to_array(:'nows', ',')) WITH ORDINALITY n(t, ni)
) x ORDER BY ni, id, ord \gexec
\o
RESET TimeZone;

-- ---- report ---------------------------------------------------------------------------------------------------
\echo
\echo 'candidate:' :candidate '  clocks:' :nows '  relaxed:' :relaxed
SELECT r.now_ts, c.tz, r.provider, count(*) AS cases, sum(r.oracle_rows) AS oracle_rows, sum(r.cand_rows) AS cand_rows,
       sum(r.only_oracle) AS "oracle-cand", sum(r.only_cand) AS "cand-oracle",
       count(*) FILTER (WHERE r.error IS NOT NULL) AS errors, count(*) FILTER (WHERE r.expect_fail IS NOT NULL) AS expect_fails,
       round(sum(r.ms)) AS ms
FROM m0_results r JOIN m0.cases c USING (case_id)
GROUP BY r.now_ts, c.tz, r.provider
ORDER BY r.now_ts DESC, c.tz, r.provider;

-- every failing row, in full
SELECT r.now_ts, r.case_id AS id, c.name, c.tz, r.provider, r.oracle_rows, r.cand_rows,
       r.only_oracle AS "oracle-cand", r.only_cand AS "cand-oracle", r.error, r.expect_fail
FROM m0_results r JOIN m0.cases c USING (case_id)
WHERE r.error IS NOT NULL OR r.expect_fail IS NOT NULL OR r.only_oracle <> 0 OR r.only_cand <> 0
ORDER BY r.now_ts, r.case_id, r.provider
LIMIT 40;

SELECT count(*) AS comparisons, count(DISTINCT case_id) AS cases, count(DISTINCT now_ts) AS clocks,
       count(*) FILTER (WHERE error IS NOT NULL) AS errors,
       count(*) FILTER (WHERE expect_fail IS NOT NULL) AS expectation_failures,
       coalesce(sum(only_oracle + only_cand), 0) AS total_diff_rows,
       count(*) FILTER (WHERE oracle_rows = 0) AS empty_oracle_results
FROM m0_results;

SELECT set_config('m0.expect', :'expect', false) AS _e \gset
DO $verdict$
DECLARE
    v_want int := current_setting('m0.expect')::int;
    v_have int; v_err int; v_diff bigint; v_exp int;
BEGIN
    SELECT count(*), count(*) FILTER (WHERE error IS NOT NULL), coalesce(sum(only_oracle + only_cand), 0),
           count(*) FILTER (WHERE expect_fail IS NOT NULL)
      INTO v_have, v_err, v_diff, v_exp FROM m0_results;
    IF v_have <> v_want OR v_err > 0 OR v_diff > 0 OR v_exp > 0 THEN
        RAISE EXCEPTION 'COMPARE FAIL: % of % comparisons ran, % errors, % differing rows, % failed fixture expectations',
            v_have, v_want, v_err, v_diff, v_exp;
    END IF;
    RAISE NOTICE 'COMPARE PASS: % of % comparisons ran, 0 errors, 0 differing rows, 0 failed fixture expectations', v_have, v_want;
END
$verdict$;
