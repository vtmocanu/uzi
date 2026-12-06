-- Issue #4967 M1 prototype (part D1b): the four rewritten statements for the installed rollup tier set, as SQL
-- functions m0.<tierset>_{owner,all}_{claude,codex} with the oracle's arguments and result columns.
-- Non-normative prototype artifact.
--
-- Load order in ONE psql session (compare.sql builds the m0.oracle_* functions the wrappers fall back to):
--   cat oracle.sql bounds.sql templates.sql candidate.sql compare.sql \
--     | proto.sh psql -d proto -v ON_ERROR_STOP=1 -v candidate=HQ -v tierset=HQ [-v nows=<clocks> -v expect=<n> [-v relaxed=1]] -f -
-- (-v ON_ERROR_STOP=1 is required by compare.sql; nows, if given, needs expect; the default is the four clocks and 336
-- comparisons; relaxed=1 only after trigger_path.sql). compare.sql turns the strict mode m0.require_ready on, so a
-- wrapper whose rollup is not ready raises instead of running the oracle.
-- tierset defaults to candidate. The rollup tier set must be installed first (rollup.sql, same tier set).
--
-- Per statement two functions are created: m0.<tierset>_core_<scope>_<provider> (the rewritten statement) and
-- m0.<tierset>_<scope>_<provider> (reads m0r.state; not ready -> the oracle statement unchanged, ready -> the core).
-- The core replaces only the oracle's aggregation (agg for Claude; cw and cwo for Codex): the segmenter
-- (m0.segments) splits every route bucket into rollup grain segments and raw segments, the partial aggregates of
-- all segments are summed/maxed/or-ed per (pair[, window key], ord), and the oracle's cwt/cwr/cwm/windows (the
-- rank by total samples over [from, now), the cap rnk <= 8, window_total, arrays ordered by ord), the identity scan,
-- the probes, the 200 cap, the labels and the output are the oracle's.
\set ON_ERROR_STOP on
\if :{?tierset}
\else
  \if :{?candidate}
    \set tierset :candidate
  \else
    \echo 'candidate.sql needs -v tierset=H|HQ|6HQ (or -v candidate=...)'
    SELECT 1/0;
  \endif
\endif
SELECT set_config('m0.tierset', :'tierset', false) AS _t \gset

DO $gen$
DECLARE
    v_set text := current_setting('m0.tierset');
    t record;
    v_widths text;
    v_ru_claude text := '';
    v_ru_codex text := '';
    v_scope text;
    v_prov text;
BEGIN
    IF (SELECT tierset FROM m0r.config) IS DISTINCT FROM v_set THEN
        RAISE EXCEPTION 'tier set % is not the installed one (%)', v_set, (SELECT tierset FROM m0r.config);
    END IF;
    SELECT string_agg(secs::text, ',' ORDER BY secs DESC) INTO v_widths FROM m0r.tier;
    FOR t IN SELECT name, secs FROM m0r.tier ORDER BY secs DESC LOOP
        v_ru_claude := v_ru_claude || format($r$
        SELECT sg.ord, r.samples::bigint AS samples, r.five_n::bigint AS five_n, r.five_max::int AS five_max,
               r.seven_n::bigint AS seven_n, r.seven_max::int AS seven_max
        FROM seg sg
        JOIN m0r.anthropic_%1$s r ON r.user_id = k.user_id AND r.user_secret_id = k.ident
             AND r.grain_start >= sg.seg_start AND r.grain_start < sg.seg_end
        WHERE sg.tier_secs = %2$s
        UNION ALL
$r$, t.name, t.secs);
        v_ru_codex := v_ru_codex || CASE WHEN v_ru_codex = '' THEN '' ELSE E'\n    UNION ALL\n' END || format($r$
    SELECT k.user_id, k.ident, r.window_id COLLATE "default" AS wid,
           (CASE r.slot WHEN 1 THEN 'primary' ELSE 'secondary' END)::text AS slot,
           CASE WHEN r.window_seconds_null THEN NULL ELSE r.window_seconds END AS w, sg.ord AS ord,
           r.samples::bigint AS samples, r.reported::bigint AS reported, r.max_used AS max_used, r.approx AS approx
    FROM sel k
    CROSS JOIN seg sg
    JOIN m0r.codex_%1$s r ON r.user_id = k.user_id AND r.provider_account_id = k.ident
         AND r.grain_start >= sg.seg_start AND r.grain_start < sg.seg_end
    WHERE sg.tier_secs = %2$s$r$, t.name, t.secs);
    END LOOP;
    FOREACH v_scope IN ARRAY ARRAY['owner', 'all'] LOOP
        PERFORM m0.gen_fn(v_set || '_core', v_scope, 'claude', 'claude_mid_rollup', v_widths, v_ru_claude);
        PERFORM m0.gen_fn(v_set || '_core', v_scope, 'codex', 'codex_mid_rollup', v_widths, v_ru_codex);
        FOREACH v_prov IN ARRAY ARRAY['claude', 'codex'] LOOP
            PERFORM m0.gen_wrapper(v_set, v_scope, v_prov);
        END LOOP;
    END LOOP;
    RAISE NOTICE 'candidate %: functions m0."%_{owner,all}_{claude,codex}" created over tiers (%)', v_set, v_set, v_widths;
END
$gen$;
