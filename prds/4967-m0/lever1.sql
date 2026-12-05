-- Issue #4967 M1 prototype (part D1b): "lever 1" as functions m0.lever1_{owner,all}_{claude,codex}.
-- Non-normative prototype artifact.
--
-- Claude is the oracle unchanged. Codex is the oracle statement with the aggregation of cw and cwo pushed inside
-- the per-pair LATERAL (GROUP BY per pair, window, ord inside the LATERAL, so the outer plan sees one row per
-- (pair, window, ord) and the outer grouping has nothing to spill). Same arguments, same columns, same output.
--
--   cat oracle.sql bounds.sql templates.sql lever1.sql compare.sql | proto.sh psql -d proto -v candidate=lever1 -f -
-- It does not need any rollup table.
\set ON_ERROR_STOP on
DO $gen$
DECLARE
    v_scope text;
BEGIN
    FOREACH v_scope IN ARRAY ARRAY['owner', 'all'] LOOP
        PERFORM m0.gen_fn('lever1', v_scope, 'codex', 'codex_mid_lever1', NULL, NULL);
        -- Claude: the oracle, unchanged (resolved at call time: compare.sql builds m0.oracle_* from the prepared statements)
        EXECUTE format($f$CREATE OR REPLACE FUNCTION m0.lever1_%1$s_claude(%2$s) RETURNS TABLE (user_id uuid, user_secret_id uuid, label text, deleted boolean, disabled boolean, email text, first_sample timestamptz, ords int[], samples bigint[], five_n bigint[], five_max int[], seven_n bigint[], seven_max int[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean)
            LANGUAGE plpgsql STABLE AS $b$
BEGIN
    RETURN QUERY SELECT * FROM m0.oracle_%1$s_claude(%3$s);
END
$b$$f$, v_scope,
            CASE v_scope WHEN 'owner' THEN 'p_user uuid, ' ELSE '' END
                || 'p_now timestamptz, p_from timestamptz, p_outside timestamptz, p_starts timestamptz[], p_ends timestamptz[]',
            CASE v_scope WHEN 'owner' THEN 'p_user, ' ELSE '' END || 'p_now, p_from, p_outside, p_starts, p_ends');
    END LOOP;
END
$gen$;
