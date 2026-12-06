-- Issue #4967 M1 prototype, round 2: helpers that let the v2 STATEMENTS (v2.sql) be timed, EXPLAINed and checked against the
-- oracle statements. Non-normative prototype artifact. Loaded by m2_run.sh load (after oracle.sql, bounds.sql, templates.sql,
-- m1_timing.sql, v2.sql), in a database whose tier set is installed:
--   m2.tiers()                       the installed tier widths in seconds, widest first
--   m2.to_stmt(cand, scope, prov)    the statement text of m0.<cand>_core_<scope>_<prov> with the named parameters as $n
--   m2.prep(cand)                    PREPAREs m2_{owner,all}_{claude,codex} from those statements
--   m2.mk_args(...)                  the literal arguments of one EXECUTE: the oracle's now/from/outside/starts, then the
--                                    segment arrays the segmenter computes OUTSIDE the timed statement (m2.seg_arrays)
--   m2.build_cases(now, mode)        m2.tcase: the eight timing cases x UTC and Asia/Kolkata (as m1.build_cases)
--   m2.script(...)                   the timing script for one case and zone (as m1.script; strict readiness asserted)
--   m2.build_eq(mode)                m2.eq: the 14 equivalence cases (7 calendars x now 12:00:00Z and 11:52:30Z), with the
--                                    oracle's arguments (oargs) and the v2 arguments (vargs)
--   m2.oracle_script()               script that caches the ORACLE result of every equivalence case in m2.o_<eid>_<provider>
--                                    (CREATE TABLE AS EXECUTE + an identity column that records the output order); skips
--                                    the ones that exist
--   m2.eq_script(cand)               script: CREATE TABLE AS EXECUTE of the v2 statement, the same identity column, then
--                                    EXCEPT ALL both ways over every column INCLUDING the output position; prints EQ lines
--   m2.data_fp()                     fingerprint (a quiescence heuristic, see below) of the data the cached oracle results depend on: per table (users, user_secrets,
--                                    codex_provider_account, codex_credential_state, anthropic_usage_samples, codex_usage_samples)
--                                    row count, max(xmin) and the pg_stat counters n_tup_ins / n_tup_upd / n_tup_del
--   m2.fp_begin()                    first statement of oracle_script: store the fingerprint when the cache is first built (refuse to extend a
--                                    cache that has no fingerprint or a different one); oracle_script ends with m2.fp_check() (data unchanged)
--   m2.fp_check()                    called by eq_script at its start and end: RAISE (so psql exits non-zero) when the data differs from
--                                    the fingerprint stored with the cache; prints one FP line
--   m2.calibrate(tbl, mode)          order-capture calibration: re-materialise a cached oracle result in the same, the reversed or a random
--                                    heap order, add the identity column the check adds, and EXCEPT ALL it against the cache
CREATE SCHEMA IF NOT EXISTS m2;

CREATE OR REPLACE FUNCTION m2.tiers() RETURNS int[] LANGUAGE sql STABLE AS $$ SELECT array_agg(secs ORDER BY secs DESC) FROM m0r.tier $$;

CREATE OR REPLACE FUNCTION m2.to_stmt(p_cand text, p_scope text, p_prov text) RETURNS text LANGUAGE plpgsql STABLE AS $$
DECLARE
    p record; t text; i int;
BEGIN
    SELECT pr.prosrc, pr.proargnames, pr.pronargs INTO p FROM pg_proc pr JOIN pg_namespace n ON n.oid = pr.pronamespace
     WHERE n.nspname = 'm0' AND pr.proname = format('%s_core_%s_%s', p_cand, p_scope, p_prov);
    IF NOT FOUND THEN RAISE EXCEPTION 'no core function for % %/%', p_cand, p_scope, p_prov; END IF;
    t := p.prosrc;
    -- the input arguments only (the RETURNS TABLE columns follow them in proargnames)
    FOR i IN 1..p.pronargs LOOP
        t := regexp_replace(t, '\y' || p.proargnames[i] || '\y', '$' || i::text, 'g');
    END LOOP;
    IF t ~ '\yp_[a-z0-9_]+\y' THEN RAISE EXCEPTION 'a p_ parameter token is left in the statement text'; END IF;
    RETURN regexp_replace(t, '[;[:space:]]+$', '');
END
$$;

CREATE OR REPLACE FUNCTION m2.prep(p_cand text) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    sc text; pv text; nm text; ty text;
BEGIN
    FOREACH sc IN ARRAY ARRAY['owner', 'all'] LOOP
        FOREACH pv IN ARRAY ARRAY['claude', 'codex'] LOOP
            nm := format('m2_%s_%s', sc, pv);
            SELECT string_agg(format_type(u.t, NULL), ', ' ORDER BY u.ord) INTO ty
              FROM pg_proc pr JOIN pg_namespace n ON n.oid = pr.pronamespace,
                   unnest(pr.proargtypes::oid[]) WITH ORDINALITY u(t, ord)
             WHERE n.nspname = 'm0' AND pr.proname = format('%s_core_%s_%s', p_cand, sc, pv);
            IF EXISTS (SELECT 1 FROM pg_prepared_statements WHERE name = nm) THEN EXECUTE 'DEALLOCATE ' || nm; END IF;
            EXECUTE format('PREPARE %s (%s) AS %s', nm, ty, m2.to_stmt(p_cand, sc, pv));
        END LOOP;
    END LOOP;
END
$$;

CREATE OR REPLACE FUNCTION m2.fmt_arr(p_s timestamptz[], p_e timestamptz[], p_o int[], p_mode text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
SELECT format(', %L::timestamptz[], %L::timestamptz[]', p_s, p_e) || CASE p_mode WHEN 'range' THEN format(', %L::int[]', p_o) ELSE '' END
$$;

CREATE OR REPLACE FUNCTION m2.mk_args(p_scope text, p_uid uuid, p_tz text, p_win text, p_now timestamptz, p_earliest timestamptz, p_mode text)
RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    b m0.bounds_t; sa m2.segarr_t; v_tiers int[] := m2.tiers(); nt int; s text;
BEGIN
    nt := cardinality(v_tiers);
    b := m0.case_bounds(p_now, p_tz, p_win, p_earliest);
    PERFORM m0.check_bounds(b);
    sa := m2.seg_arrays(b.from_ts, b.now_ts, b.bucket_starts, b.bucket_ends, v_tiers, p_mode);
    s := CASE WHEN p_scope = 'owner' THEN format('%L::uuid, ', p_uid) ELSE '' END
         || format('%L::timestamptz, %L::timestamptz, %L::timestamptz, %L::timestamptz[]', b.now_ts, b.from_ts, b.outside_before, b.bucket_starts);
    IF nt >= 1 THEN s := s || m2.fmt_arr(sa.a1s, sa.a1e, sa.a1o, p_mode); END IF;
    IF nt >= 2 THEN s := s || m2.fmt_arr(sa.a2s, sa.a2e, sa.a2o, p_mode); END IF;
    IF nt >= 3 THEN s := s || m2.fmt_arr(sa.a3s, sa.a3e, sa.a3o, p_mode); END IF;
    IF nt >= 4 THEN s := s || m2.fmt_arr(sa.a4s, sa.a4e, sa.a4o, p_mode); END IF;
    RETURN s || m2.fmt_arr(sa.a0s, sa.a0e, sa.a0o, p_mode);
END
$$;

CREATE OR REPLACE FUNCTION m2.build_cases(p_now timestamptz, p_mode text) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    r record; z text; uid uuid; ea timestamptz;
BEGIN
    SET LOCAL TimeZone = 'UTC';
    DROP TABLE IF EXISTS m2.tcase;
    CREATE TABLE m2.tcase (cid text, zone text, scope text, win text, args text, PRIMARY KEY (cid, zone));
    FOR r IN SELECT * FROM (VALUES ('admin-7d', 'admin', NULL, '7d'), ('admin-30d', 'admin', NULL, '30d'),
                                   ('admin-90d', 'admin', NULL, '90d'),
                                   ('owner0002-7d', 'owner', 'evid-0002@e2e', '7d'), ('owner0002-30d', 'owner', 'evid-0002@e2e', '30d'),
                                   ('owner0002-90d', 'owner', 'evid-0002@e2e', '90d'),
                                   ('owner0001-all', 'owner', 'evid-0001@e2e', 'all'), ('admin-all', 'admin', NULL, 'all'))
                  v(cid, scope, email, win) LOOP
        uid := NULL;
        IF r.scope = 'owner' THEN
            SELECT id INTO STRICT uid FROM users WHERE email = r.email;
        END IF;
        ea := CASE WHEN r.win = 'all' THEN m0.scope_earliest(r.scope = 'admin', uid) END;
        FOREACH z IN ARRAY ARRAY['UTC', 'Asia/Kolkata'] LOOP
            INSERT INTO m2.tcase VALUES (r.cid, z, r.scope, r.win, m2.mk_args(r.scope, uid, z, r.win, p_now, ea, p_mode));
        END LOOP;
    END LOOP;
END
$$;

-- m2.script(cand, cid, zone, runs, work_mem, stmt_timeout, temp_limit, providers): as m1.script. Strict readiness: the
-- session sets m0.require_ready = on and asserts m0.assert_ready() before the first and after the last run.
CREATE OR REPLACE FUNCTION m2.script(p_cand text, p_cid text, p_zone text, p_runs int, p_wm text, p_timeout text, p_templimit text,
                                     p_providers text DEFAULT 'both') RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    c record; s text := ''; k int; pv text; nm text;
BEGIN
    SELECT * INTO STRICT c FROM m2.tcase WHERE cid = p_cid AND zone = p_zone;
    s := E'\\timing on\n\\o /dev/null\n'
      || format(E'SET plan_cache_mode = force_custom_plan;\nSET work_mem = %L;\nSET jit = off;\nSET statement_timeout = %L;\nSET temp_file_limit = %L;\nSET m0.require_ready = on;\n',
                p_wm, p_timeout, p_templimit)
      || format(E'SELECT m2.prep(%L);\nSELECT m0.assert_ready();\n', p_cand);
    FOR k IN 0..p_runs LOOP
        s := s || E'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\n';
        FOREACH pv IN ARRAY ARRAY['claude', 'codex'] LOOP
            CONTINUE WHEN p_providers <> 'both' AND p_providers <> pv;
            nm := format('m2_%s_%s', CASE c.scope WHEN 'admin' THEN 'all' ELSE 'owner' END, pv);
            s := s || format(E'\\echo @@ %s %s %s %s %s\nEXECUTE %s(%s);\n', p_cand, p_cid, p_zone, pv, k, nm, c.args);
        END LOOP;
        s := s || E'COMMIT;\n';
    END LOOP;
    RETURN s || E'SELECT m0.assert_ready();\n';
END
$$;

-- ---- equivalence ---------------------------------------------------------------------------------------------------------
-- 7 calendars x 2 clocks. eid = <spec>_<hhmm>.
CREATE OR REPLACE FUNCTION m2.build_eq(p_mode text) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    r record; n record; uid uuid; ea timestamptz;
BEGIN
    SET LOCAL TimeZone = 'UTC';
    DROP TABLE IF EXISTS m2.eq;
    CREATE TABLE m2.eq (eid text PRIMARY KEY, scope text, win text, zone text, now_ts timestamptz, oargs text, vargs text);
    FOR r IN SELECT * FROM (VALUES ('admin90_utc', 'admin', NULL, '90d', 'UTC'), ('admin90_kol', 'admin', NULL, '90d', 'Asia/Kolkata'),
                                   ('admin30_kol', 'admin', NULL, '30d', 'Asia/Kolkata'),
                                   ('own0002_7_utc', 'owner', 'evid-0002@e2e', '7d', 'UTC'),
                                   ('own0001_all_kol', 'owner', 'evid-0001@e2e', 'all', 'Asia/Kolkata'),
                                   ('adminall_utc', 'admin', NULL, 'all', 'UTC'),
                                   ('own0060_all_kat', 'owner', 'evid-0060@e2e', 'all', 'Asia/Kathmandu'))
                  v(spec, scope, email, win, zone) LOOP
        uid := NULL;
        IF r.scope = 'owner' THEN SELECT id INTO STRICT uid FROM users WHERE email = r.email; END IF;
        ea := CASE WHEN r.win = 'all' THEN m0.scope_earliest(r.scope = 'admin', uid) END;
        FOR n IN SELECT * FROM (VALUES ('1200', TIMESTAMPTZ '2026-11-20 12:00:00+00'), ('1152', TIMESTAMPTZ '2026-11-20 11:52:30+00')) t(hhmm, ts) LOOP
            INSERT INTO m2.eq VALUES (r.spec || '_' || n.hhmm, r.scope, r.win, r.zone, n.ts,
                                      m1.mk_args(r.scope, uid, r.zone, r.win, n.ts, ea),
                                      m2.mk_args(r.scope, uid, r.zone, r.win, n.ts, ea, p_mode));
        END LOOP;
    END LOOP;
END
$$;


-- ---- data fingerprint of the cached oracle results ---------------------------------------------------------------------------
-- The cached oracle results (m2.o_*) are only valid while the data the oracle statements read is unchanged. The fingerprint is
-- taken when the cache is built and re-checked by every equivalence run; a mismatch RAISEs. Known false positives (they fail closed):
-- a crash or pg_stat_reset (the counters restart), a VACUUM FREEZE (frozen tuples report xmin 2).
-- WHAT THIS IS: a quiescence heuristic, not a snapshot proof. The six tables are read one statement at a time, outside one snapshot, so
-- the fingerprint only means something when NOTHING writes the compared tables between the moment the cache is built and the moment it is
-- checked (true in the recorded runs: no writer ran). A concurrent writer, or a change that leaves the counts as they were, is not
-- guaranteed to be detected. The exact method is the same-snapshot comparison of compare.sql (oracle and candidate in one transaction).
CREATE TABLE IF NOT EXISTS m2.oracle_fp (
    id int PRIMARY KEY CHECK (id = 1), taken_at timestamptz NOT NULL DEFAULT clock_timestamp(), fp text NOT NULL
);

CREATE OR REPLACE FUNCTION m2.data_fp() RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    t text; n bigint; x bigint; s record; r text := '';
BEGIN
    PERFORM pg_stat_clear_snapshot();
    FOREACH t IN ARRAY ARRAY['users', 'user_secrets', 'codex_provider_account', 'codex_credential_state', 'anthropic_usage_samples', 'codex_usage_samples'] LOOP
        EXECUTE format('SELECT count(*), COALESCE(max(xmin::text::bigint), 0) FROM %I', t) INTO n, x;
        SELECT n_tup_ins, n_tup_upd, n_tup_del INTO s FROM pg_stat_user_tables WHERE relid = t::regclass;
        r := r || format('%s:rows=%s,maxxmin=%s,ins=%s,upd=%s,del=%s;', t, n, x, s.n_tup_ins, s.n_tup_upd, s.n_tup_del);
    END LOOP;
    RETURN r;
END
$$;

CREATE OR REPLACE FUNCTION m2.fp_begin() RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    v_have text; v_now text := m2.data_fp(); v_n int;
BEGIN
    SELECT count(*) INTO v_n FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'm2' AND c.relname LIKE 'o\_%' AND c.relkind = 'r';
    SELECT fp INTO v_have FROM m2.oracle_fp WHERE id = 1;
    IF v_have IS NULL AND v_n > 0 THEN
        RAISE EXCEPTION 'm2.o_* holds % cached oracle results but no data fingerprint: the cache is of unknown currency; drop the m2.o_* tables and rebuild', v_n;
    ELSIF v_have IS NOT NULL AND v_have IS DISTINCT FROM v_now THEN
        RAISE EXCEPTION 'the data changed since the oracle cache was built (stored % / now %); drop m2.o_* and m2.oracle_fp and rebuild', v_have, v_now;
    ELSIF v_have IS NULL THEN
        INSERT INTO m2.oracle_fp (id, fp) VALUES (1, v_now);
    END IF;
    RETURN 'FP stored ' || md5(v_now);
END
$$;

CREATE OR REPLACE FUNCTION m2.fp_check() RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    v_have text; v_when timestamptz; v_now text := m2.data_fp();
BEGIN
    SELECT fp, taken_at INTO v_have, v_when FROM m2.oracle_fp WHERE id = 1;
    IF v_have IS NULL THEN
        RAISE EXCEPTION 'no data fingerprint is stored with the oracle cache: rebuild it (m2_run.sh oracle after dropping m2.o_*)';
    ELSIF v_have IS DISTINCT FROM v_now THEN
        RAISE EXCEPTION 'the data changed since the oracle cache was built: stored % / now %; the cached oracle results are stale', v_have, v_now;
    END IF;
    RETURN format('FP ok %s taken_at=%s', md5(v_now), to_char(v_when AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'));
END
$$;

CREATE OR REPLACE FUNCTION m2.calibrate(p_tbl regclass, p_mode text) RETURNS TABLE (what text, oracle_rows bigint, copy_rows bigint, only_oracle bigint, only_copy bigint)
LANGUAGE plpgsql AS $$
DECLARE
    cols text; a bigint; b bigint; n bigint; m bigint;
BEGIN
    IF p_mode NOT IN ('same', 'reverse', 'random') THEN RAISE EXCEPTION 'mode same|reverse|random'; END IF;
    SELECT string_agg(quote_ident(attname), ', ' ORDER BY attnum) INTO cols FROM pg_attribute
     WHERE attrelid = p_tbl AND attnum > 0 AND NOT attisdropped AND attname <> 'ord';
    DROP TABLE IF EXISTS cal_x;
    EXECUTE format('CREATE TEMP TABLE cal_x AS SELECT %s FROM %s ORDER BY %s', cols, p_tbl,
                   CASE p_mode WHEN 'same' THEN 'ord' WHEN 'reverse' THEN 'ord DESC' ELSE 'random()' END);
    ALTER TABLE cal_x ADD COLUMN ord bigint GENERATED ALWAYS AS IDENTITY;
    EXECUTE format('SELECT (SELECT count(*) FROM %s), (SELECT count(*) FROM cal_x), (SELECT count(*) FROM (SELECT * FROM %s EXCEPT ALL SELECT * FROM cal_x) q), (SELECT count(*) FROM (SELECT * FROM cal_x EXCEPT ALL SELECT * FROM %s) q)', p_tbl, p_tbl, p_tbl)
        INTO n, m, a, b;
    DROP TABLE cal_x;
    RETURN QUERY SELECT format('%s %s', p_tbl, p_mode), n, m, a, b;
END
$$;

CREATE OR REPLACE FUNCTION m2.oracle_script() RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    e record; pv text; tn text; s text;
BEGIN
    s := E'SET plan_cache_mode = force_custom_plan;\nSET jit = off;\nSET statement_timeout = 0;\nSET work_mem = ''256MB'';\nSET temp_file_limit = ''5GB'';\nSELECT m2.fp_begin();\n';
    FOR e IN SELECT * FROM m2.eq ORDER BY eid LOOP
        FOREACH pv IN ARRAY ARRAY['claude', 'codex'] LOOP
            tn := format('o_%s_%s', e.eid, pv);
            CONTINUE WHEN to_regclass('m2.' || tn) IS NOT NULL;
            s := s || format(E'BEGIN ISOLATION LEVEL REPEATABLE READ;\nCREATE TABLE m2.%1$s AS EXECUTE m0_oracle_%2$s_%3$s(%4$s);\nALTER TABLE m2.%1$s ADD COLUMN ord bigint GENERATED ALWAYS AS IDENTITY;\nCOMMIT;\n\\echo cached %1$s\n',
                             tn, CASE e.scope WHEN 'admin' THEN 'all' ELSE 'owner' END, pv, e.oargs);
        END LOOP;
    END LOOP;
    RETURN s || E'SELECT ''end '' || m2.fp_check();\n';
END
$$;

-- The check: the v2 statement (m2_* PREPAREs) is materialised the same way as the cached oracle result; both have the
-- output position as the LAST column, so a different row order is a difference. EQ cand eid provider oracle_rows cand_rows
-- only_oracle only_cand. The last block is the negative control of the method itself: the cached oracle result with its
-- output positions reversed must DIFFER from the cached oracle result.
CREATE OR REPLACE FUNCTION m2.eq_script(p_cand text, p_negctl boolean DEFAULT true) RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    e record; pv text; on_ text; s text;
BEGIN
    s := format(E'SET plan_cache_mode = force_custom_plan;\nSET jit = off;\nSET statement_timeout = 0;\nSET work_mem = ''256MB'';\nSET temp_file_limit = ''5GB'';\nSET m0.require_ready = on;\nSELECT m2.prep(%L);\nSELECT m0.assert_ready();\nSELECT ''start '' || m2.fp_check();\n', p_cand);
    FOR e IN SELECT * FROM m2.eq ORDER BY eid LOOP
        FOREACH pv IN ARRAY ARRAY['claude', 'codex'] LOOP
            on_ := format('m2.o_%s_%s', e.eid, pv);
            s := s || format(E'BEGIN ISOLATION LEVEL REPEATABLE READ;\nCREATE TEMP TABLE c_x ON COMMIT DROP AS EXECUTE m2_%1$s_%2$s(%3$s);\nALTER TABLE c_x ADD COLUMN ord bigint GENERATED ALWAYS AS IDENTITY;\nSELECT ''EQ %4$s %5$s %2$s'' AS what, (SELECT count(*) FROM %6$s) AS oracle_rows, (SELECT count(*) FROM c_x) AS cand_rows, (SELECT count(*) FROM (SELECT * FROM %6$s EXCEPT ALL SELECT * FROM c_x) a) AS only_oracle, (SELECT count(*) FROM (SELECT * FROM c_x EXCEPT ALL SELECT * FROM %6$s) b) AS only_cand;\nCOMMIT;\n',
                             CASE e.scope WHEN 'admin' THEN 'all' ELSE 'owner' END, pv, e.vargs, p_cand, e.eid, on_);
        END LOOP;
    END LOOP;
    IF p_negctl THEN
        s := s || E'BEGIN;\nCREATE TEMP TABLE c_neg ON COMMIT DROP AS SELECT * FROM m2.o_admin90_utc_1200_codex;\nUPDATE c_neg SET ord = (SELECT max(ord) + 1 FROM m2.o_admin90_utc_1200_codex) - ord;\nSELECT ''NEGCTL order-reversed oracle copy'' AS what, (SELECT count(*) FROM m2.o_admin90_utc_1200_codex) AS oracle_rows, (SELECT count(*) FROM c_neg) AS cand_rows, (SELECT count(*) FROM (SELECT * FROM m2.o_admin90_utc_1200_codex EXCEPT ALL SELECT * FROM c_neg) a) AS only_oracle, (SELECT count(*) FROM (SELECT * FROM c_neg EXCEPT ALL SELECT * FROM m2.o_admin90_utc_1200_codex) b) AS only_cand;\nCOMMIT;\n';
    END IF;
    RETURN s || E'SELECT m0.assert_ready();\nSELECT ''end '' || m2.fp_check();\n';
END
$$;
