-- Issue #4967 M1 prototype (0.5-scale measurement, P3 diagnostic): "lever 2", a typed Codex child table with one row per
-- (sample, bucket element, slot), built for a recent range only, and the Codex statements that read it.
-- Non-normative, diagnostic only (not a candidate: a real design would write it at insert time).
-- Load after oracle.sql, bounds.sql, templates.sql:
--   cat oracle.sql bounds.sql templates.sql m1_lever2.sql | proto.sh psql -d proto -v ON_ERROR_STOP=1 -v from=2026-11-13T00:00:00Z -f -
-- Creates m1.codex_win (typed columns wid, slot, w, p, rd) with an index on (user_id, provider_account_id, bucket_start)
-- and m0.lever2_{owner,all}_codex (Claude is the oracle). Row selection is the oracle's cw filter (string id, object
-- window). Drop with: DROP TABLE m1.codex_win; (the functions stay and fail if called).
\set ON_ERROR_STOP on
CREATE SCHEMA IF NOT EXISTS m1;
DROP TABLE IF EXISTS m1.codex_win;
CREATE TABLE m1.codex_win AS
SELECT s.user_id, s.provider_account_id, s.bucket_start,
       (b.v ->> 'id')::text AS wid,
       win.slot::text AS slot,
       (win.j ->> 'w')::numeric::bigint AS w,
       (win.j ->> 'p')::numeric AS p,
       COALESCE((win.j ->> 'rd')::boolean, false) AS rd
FROM codex_usage_samples s
CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
CROSS JOIN LATERAL (SELECT 'primary'::text AS slot, b.v -> 's1' AS j UNION ALL SELECT 'secondary'::text, b.v -> 's2') win
WHERE s.bucket_start >= :'from'::timestamptz
  AND jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object';
CREATE INDEX codex_win_pk ON m1.codex_win (user_id, provider_account_id, bucket_start);
VACUUM (ANALYZE) m1.codex_win;

INSERT INTO m0.tpl VALUES ('codex_mid_lever2', $t$
,
cwo AS (
    SELECT c.user_id, c.ident, c.wid, c.slot, c.w, c.ord,
           count(*) AS samples,
           count(c.p) AS reported,
           COALESCE(max(c.p), 0)::float8 AS max_used,
           COALESCE(bool_or(c.rd), false) AS approx
    FROM (
        SELECT k.user_id, k.ident, s.ord, s.wid, s.slot, s.w, s.p, s.rd
        FROM sel k
        CROSS JOIN LATERAL (
            SELECT t.wid, t.slot, t.w, t.p, t.rd, wb.ord
            FROM m1.codex_win t
            CROSS JOIN LATERAL (SELECT width_bucket(t.bucket_start, p_starts) AS ord) wb
            WHERE t.user_id = k.user_id AND t.provider_account_id = k.ident
              AND t.bucket_start >= p_from
              AND t.bucket_start < p_now
              AND t.bucket_start < (p_ends)[wb.ord]
            -- Deliberate pull-up fence, as in the oracle.
            OFFSET 0
        ) s
    ) c
    GROUP BY c.user_id, c.ident, c.wid, c.slot, c.w, c.ord
)
$t$) ON CONFLICT (name) DO UPDATE SET body = EXCLUDED.body;

DO $gen$
DECLARE v_scope text;
BEGIN
    FOREACH v_scope IN ARRAY ARRAY['owner', 'all'] LOOP
        PERFORM m0.gen_fn('lever2', v_scope, 'codex', 'codex_mid_lever2', NULL, NULL);
    END LOOP;
END
$gen$;
SELECT pg_size_pretty(pg_table_size('m1.codex_win')) AS child_heap, pg_size_pretty(pg_indexes_size('m1.codex_win')) AS child_index, count(*) AS child_rows FROM m1.codex_win;
