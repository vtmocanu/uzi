-- Issue #4967 M1 prototype: NEGATIVE CONTROLS for compare.sql. Non-normative prototype artifact.
--
-- Three deliberately wrong candidates, each of which the harness must FAIL (compare.sql raises COMPARE FAIL and
-- psql exits non-zero under -v ON_ERROR_STOP=1):
--   negrev    the oracle's rows in REVERSE order (same rows; only the output position differs);
--   negout0   the oracle's rows with outside_calendar_samples forced to 0;
--   negident  the oracle statement keyed on the identity alone: the per-pair sample reads and the metadata joins
--             drop `user_id`, so the identity uuid shared by evid-0060 and evid-0061 merges the two owners.
-- Load after oracle.sql and bounds.sql and BEFORE compare.sql (it needs the prepared statements, not the wrappers):
--   cat oracle.sql bounds.sql negctl.sql compare.sql | proto.sh psql -d proto -v ON_ERROR_STOP=1 \
--       -v candidate=negrev -v nows=2026-11-20T12:00:00Z -v expect=84 -f -
-- (one clock x 3 zones x 14 calendars x 2 providers = 84 comparisons; the run is EXPECTED to end with COMPARE FAIL).
\set ON_ERROR_STOP on
SET check_function_bodies = off;
DO $neg$
DECLARE
    r record;
    v_scope text;
    v_prov text;
    v_args text;
    v_call text;
    v_cols text;
    v_sel text;
    v_stmt text;
    v_mut text;
BEGIN
    IF (SELECT count(*) FROM pg_prepared_statements WHERE name LIKE 'm0\_oracle\_%') <> 4 THEN
        RAISE EXCEPTION 'load oracle.sql in this session first';
    END IF;
    FOR r IN SELECT name, statement FROM pg_prepared_statements WHERE name LIKE 'm0\_oracle\_%' LOOP
        v_prov := CASE WHEN r.name LIKE '%claude' THEN 'claude' ELSE 'codex' END;
        v_scope := CASE WHEN r.name LIKE '%\_owner\_%' THEN 'owner' ELSE 'all' END;
        v_args := CASE v_scope WHEN 'owner' THEN 'p_user uuid, ' ELSE '' END
                  || 'p_now timestamptz, p_from timestamptz, p_outside timestamptz, p_starts timestamptz[], p_ends timestamptz[]';
        v_call := CASE v_scope WHEN 'owner' THEN 'p_user, ' ELSE '' END || 'p_now, p_from, p_outside, p_starts, p_ends';
        v_cols := CASE v_prov WHEN 'claude'
            THEN 'user_id uuid, user_secret_id uuid, label text, deleted boolean, disabled boolean, email text, first_sample timestamptz, ords int[], samples bigint[], five_n bigint[], five_max int[], seven_n bigint[], seven_max int[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
            ELSE 'user_id uuid, provider_account_id uuid, deleted boolean, aliases text[], alias_disabled boolean[], email text, first_sample timestamptz, window_id text, window_slot text, window_seconds bigint, window_rank bigint, window_total bigint, ords int[], samples bigint[], reported bigint[], max_used float8[], approx boolean[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
            END;
        -- the result column names, in order, as a select list over alias o
        SELECT string_agg('o.' || split_part(trim(t.c), ' ', 1), ', ' ORDER BY t.i) INTO v_sel FROM unnest(string_to_array(v_cols, ', ')) WITH ORDINALITY t(c, i);

        -- negrev: reverse the oracle's output order
        EXECUTE format($f$CREATE OR REPLACE FUNCTION m0.negrev_%1$s_%2$s(%3$s) RETURNS TABLE (%4$s) LANGUAGE plpgsql STABLE AS $b$
BEGIN
    RETURN QUERY SELECT %5$s FROM m0.oracle_%1$s_%2$s(%6$s) WITH ORDINALITY o ORDER BY o.ordinality DESC;
END
$b$$f$, v_scope, v_prov, v_args, v_cols, v_sel, v_call);

        -- negout0: outside_calendar_samples is always 0
        EXECUTE format($f$CREATE OR REPLACE FUNCTION m0.negout0_%1$s_%2$s(%3$s) RETURNS TABLE (%4$s) LANGUAGE plpgsql STABLE AS $b$
BEGIN
    RETURN QUERY SELECT %5$s FROM m0.oracle_%1$s_%2$s(%6$s) WITH ORDINALITY o ORDER BY o.ordinality;
END
$b$$f$, v_scope, v_prov, v_args, v_cols, replace(v_sel, 'o.outside_calendar_samples', '0::bigint'), v_call);

        -- negident: the oracle statement with the owner key removed from the per-pair reads and the metadata joins
        -- Each of the two replacements must change the text on its own (a first replacement that did something
        -- must not hide a second one that matched nothing).
        v_stmt := substr(r.statement, position('-- name:' IN r.statement));
        v_mut := v_stmt;
        IF v_prov = 'claude' THEN
            v_mut := replace(v_mut, 'WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident', 'WHERE s.user_secret_id = k.ident');
            IF v_mut = v_stmt THEN RAISE EXCEPTION 'the negident per-pair read replacement changed nothing in %', r.name; END IF;
            v_stmt := v_mut;
            v_mut := replace(v_mut, 'ON us.id = k.ident AND us.user_id = k.user_id', 'ON us.id = k.ident');
            IF v_mut = v_stmt THEN RAISE EXCEPTION 'the negident metadata join replacement changed nothing in %', r.name; END IF;
        ELSE
            v_mut := replace(v_mut, 'WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident', 'WHERE s.provider_account_id = k.ident');
            IF v_mut = v_stmt THEN RAISE EXCEPTION 'the negident per-pair read replacement changed nothing in %', r.name; END IF;
            v_stmt := v_mut;
            v_mut := replace(v_mut, 'ON a.id = k.ident AND a.user_id = k.user_id', 'ON a.id = k.ident');
            IF v_mut = v_stmt THEN RAISE EXCEPTION 'the negident metadata join replacement changed nothing in %', r.name; END IF;
        END IF;
        EXECUTE format('CREATE OR REPLACE FUNCTION m0.negident_%s_%s(%s) RETURNS TABLE (%s) LANGUAGE sql STABLE AS %L',
                       v_scope, v_prov, v_args, v_cols, v_mut);
    END LOOP;
    RAISE NOTICE 'negative-control candidates negrev, negout0, negident created';
END
$neg$;
RESET check_function_bodies;
