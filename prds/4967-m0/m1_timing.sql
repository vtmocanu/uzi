-- Issue #4967 M1 prototype (0.5-scale measurement): helpers that let the compared STATEMENTS (not SQL-function
-- wrappers) be timed. Non-normative prototype artifact. Load after oracle.sql, bounds.sql and (for a candidate)
-- templates.sql + candidate.sql / lever1.sql, in the session that uses it:
--   cat oracle.sql bounds.sql m1_timing.sql | proto.sh psql -d proto -v ON_ERROR_STOP=1 -f -
--
-- m1.to_stmt(body, scope)   turns the body of a generated candidate function (named parameters p_user, p_now, p_from,
--                           p_outside, p_starts, p_ends) into statement text with $n parameters, in the oracle's
--                           parameter order (owner: user, now, from, outside, starts, ends; all: now, from, outside,
--                           starts, ends). Raises if a p_ token is left.
-- m1.prep(candidate)        PREPAREs m1_{owner,all}_{claude,codex} for the candidate: H/HQ/6HQ = the core function's
--                           statement; lever1 / lever2 = Claude oracle text + the lever's Codex function statement;
--                           oracle = nothing (the m0_oracle_* statements of oracle.sql are timed as they are).
-- m1.build_cases(now)       m1.tcase: the eight timing cases in UTC and Asia/Kolkata with the literal EXECUTE arguments.
-- m1.script(...)            the complete timing script text for one case and zone.
CREATE SCHEMA IF NOT EXISTS m1;

CREATE OR REPLACE FUNCTION m1.to_stmt(p_body text, p_scope text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
    t text := p_body;
    names text[] := ARRAY['p_user', 'p_now', 'p_from', 'p_outside', 'p_starts', 'p_ends'];
    i int;
    off int := CASE p_scope WHEN 'owner' THEN 0 ELSE 1 END;
BEGIN
    FOR i IN 1..6 LOOP
        IF p_scope = 'all' AND i = 1 THEN CONTINUE; END IF;
        t := regexp_replace(t, '\y' || names[i] || '\y', '$' || (i - off)::text, 'g');
    END LOOP;
    IF t ~ '\yp_(user|now|from|outside|starts|ends)\y' THEN
        RAISE EXCEPTION 'a p_ parameter token is left in the statement text';
    END IF;
    RETURN regexp_replace(t, '[;[:space:]]+$', '');
END
$$;

CREATE OR REPLACE FUNCTION m1.prep(p_cand text) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    sc text; pv text; src text; ty text; nm text; from_fn boolean;
BEGIN
    IF p_cand = 'oracle' THEN RETURN; END IF;
    FOREACH sc IN ARRAY ARRAY['owner', 'all'] LOOP
        FOREACH pv IN ARRAY ARRAY['claude', 'codex'] LOOP
            nm := format('m1_%s_%s', sc, pv);
            from_fn := true;
            IF p_cand IN ('lever1', 'lever2') AND pv = 'claude' THEN
                SELECT substr(statement, position('-- name:' IN statement)) INTO src
                  FROM pg_prepared_statements WHERE name = format('m0_oracle_%s_%s', sc, pv);
                from_fn := false;
            ELSE
                SELECT p.prosrc INTO src FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
                 WHERE n.nspname = 'm0'
                   AND p.proname = CASE WHEN p_cand IN ('lever1', 'lever2') THEN format('%s_%s_codex', p_cand, sc)
                                        ELSE format('%s_core_%s_%s', p_cand, sc, pv) END;
            END IF;
            IF src IS NULL THEN RAISE EXCEPTION 'no statement source for % %/%', p_cand, sc, pv; END IF;
            IF from_fn THEN src := m1.to_stmt(src, sc); ELSE src := regexp_replace(src, '[;[:space:]]+$', ''); END IF;
            ty := CASE sc WHEN 'owner' THEN 'uuid, ' ELSE '' END || 'timestamptz, timestamptz, timestamptz, timestamptz[], timestamptz[]';
            IF EXISTS (SELECT 1 FROM pg_prepared_statements WHERE name = nm) THEN EXECUTE 'DEALLOCATE ' || nm; END IF;
            EXECUTE format('PREPARE %s (%s) AS %s', nm, ty, src);
        END LOOP;
    END LOOP;
END
$$;

-- the arguments of one EXECUTE, as SQL literals
CREATE OR REPLACE FUNCTION m1.mk_args(p_scope text, p_uid uuid, p_tz text, p_win text, p_now timestamptz, p_earliest timestamptz)
RETURNS text LANGUAGE plpgsql AS $$
DECLARE b m0.bounds_t;
BEGIN
    b := m0.case_bounds(p_now, p_tz, p_win, p_earliest);
    PERFORM m0.check_bounds(b);
    RETURN CASE WHEN p_scope = 'owner' THEN format('%L::uuid, ', p_uid) ELSE '' END
        || format('%L::timestamptz, %L::timestamptz, %L::timestamptz, %L::timestamptz[], %L::timestamptz[]',
                  b.now_ts, b.from_ts, b.outside_before, b.bucket_starts, b.bucket_ends);
END
$$;

CREATE OR REPLACE FUNCTION m1.build_cases(p_now timestamptz) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    r record; z text; uid uuid; ea timestamptz;
BEGIN
    SET LOCAL TimeZone = 'UTC';
    DROP TABLE IF EXISTS m1.tcase;
    CREATE TABLE m1.tcase (cid text, zone text, scope text, win text, args text, PRIMARY KEY (cid, zone));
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
            INSERT INTO m1.tcase VALUES (r.cid, z, r.scope, r.win, m1.mk_args(r.scope, uid, z, r.win, p_now, ea));
        END LOOP;
    END LOOP;
END
$$;

-- m1.script(cand, cid, zone, runs, work_mem, stmt_timeout, temp_limit, set_local_wm): the psql script for one case and
-- zone. Run 0 is the warm-up, 1..runs are timed; each run is one REPEATABLE READ READ ONLY transaction with the Claude
-- statement then the Codex statement (a marker line precedes each EXECUTE; the "Time:" line after it is the statement's
-- time including the transfer of all rows to the client, which discards them with \o /dev/null).
-- p_providers: 'both', 'claude' or 'codex'.
CREATE OR REPLACE FUNCTION m1.script(p_cand text, p_cid text, p_zone text, p_runs int, p_wm text, p_timeout text, p_templimit text,
                                     p_local_wm text, p_providers text DEFAULT 'both') RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    c record;
    s text := '';
    k int; pv text; nm text;
BEGIN
    SELECT * INTO STRICT c FROM m1.tcase WHERE cid = p_cid AND zone = p_zone;
    s := E'\\timing on\n\\o /dev/null\n'
      || format(E'SET plan_cache_mode = force_custom_plan;\nSET work_mem = %L;\nSET jit = off;\nSET statement_timeout = %L;\nSET temp_file_limit = %L;\n',
                p_wm, p_timeout, p_templimit)
      || format(E'SELECT m1.prep(%L);\n', p_cand);
    FOR k IN 0..p_runs LOOP
        s := s || E'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\n';
        IF p_local_wm IS NOT NULL THEN s := s || format(E'SET LOCAL work_mem = %L;\n', p_local_wm); END IF;
        FOREACH pv IN ARRAY ARRAY['claude', 'codex'] LOOP
            CONTINUE WHEN p_providers <> 'both' AND p_providers <> pv;
            nm := CASE WHEN p_cand = 'oracle' THEN format('m0_oracle_%s_%s', CASE c.scope WHEN 'admin' THEN 'all' ELSE 'owner' END, pv) ELSE format('m1_%s_%s', CASE c.scope WHEN 'admin' THEN 'all' ELSE 'owner' END, pv) END;
            s := s || format(E'\\echo @@ %s %s %s %s %s\nEXECUTE %s(%s);\n', p_cand, p_cid, p_zone, pv, k, nm, c.args);
        END LOOP;
        s := s || E'COMMIT;\n';
    END LOOP;
    RETURN s;
END
$$;

-- m1.check_script(cand, cid, zone): statement-text equivalence check for one case: the PREPAREd candidate statement and the
-- oracle statement are each materialised (CREATE TEMP TABLE ... AS EXECUTE, one snapshot) and compared with EXCEPT ALL in
-- both directions; prints one line per provider: CHECK cand case zone provider oracle_rows cand_rows only_oracle only_cand.
-- (Row ORDER is not part of this check; compare.sql pass A covers the order on the function wrappers of the same text.)
CREATE OR REPLACE FUNCTION m1.check_script(p_cand text, p_cid text, p_zone text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    c record; s text; pv text; sc text;
BEGIN
    SELECT * INTO STRICT c FROM m1.tcase WHERE cid = p_cid AND zone = p_zone;
    sc := CASE c.scope WHEN 'admin' THEN 'all' ELSE 'owner' END;
    s := format(E'SET plan_cache_mode = force_custom_plan;\nSET jit = off;\nSET statement_timeout = 0;\nSET work_mem = ''256MB'';\nSET temp_file_limit = ''5GB'';\nSELECT m1.prep(%L);\n', p_cand);
    s := s || E'BEGIN ISOLATION LEVEL REPEATABLE READ;\n';
    FOREACH pv IN ARRAY ARRAY['claude', 'codex'] LOOP
        s := s || format(E'CREATE TEMP TABLE chk_o_%1$s ON COMMIT DROP AS EXECUTE m0_oracle_%2$s_%1$s(%3$s);\nCREATE TEMP TABLE chk_c_%1$s ON COMMIT DROP AS EXECUTE m1_%2$s_%1$s(%3$s);\n', pv, sc, c.args)
          || format(E'SELECT ''CHECK %s %s %s %s'' AS what, (SELECT count(*) FROM chk_o_%4$s) AS oracle_rows, (SELECT count(*) FROM chk_c_%4$s) AS cand_rows, (SELECT count(*) FROM (SELECT * FROM chk_o_%4$s EXCEPT ALL SELECT * FROM chk_c_%4$s) x) AS only_oracle, (SELECT count(*) FROM (SELECT * FROM chk_c_%4$s EXCEPT ALL SELECT * FROM chk_o_%4$s) y) AS only_cand;\n', p_cand, p_cid, p_zone, pv);
    END LOOP;
    RETURN s || E'COMMIT;\n';
END
$$;
