-- Issue #4967 M1 prototype, round 2: the "v2" statement shape for the rollup candidates. Non-normative prototype artifact.
-- Load after oracle.sql, bounds.sql and templates.sql (it reuses the head template and the tails), with the tier set
-- installed (rollup.sql), in ONE psql session:
--   cat oracle.sql bounds.sql templates.sql v2.sql compare.sql | proto.sh psql -d proto -v ON_ERROR_STOP=1 \
--     -v candidate=v2HQ -v tierset=HQ -v mode=range -f -        (mode range -> v2<set>, ranges -> v2m<set>)
-- v2.sql reads the psql variables tierset, mode and rank (defaults: the installed tier set, range, oracle; rank keys / pair = round 3,
-- see the templates 'codex_shell_keys' / 'codex_shell_pair'; they use mode ranges) and creates, per
-- statement, m0.<cand>_core_<scope>_<provider> (the statement with the segment arrays as parameters) and
-- m0.<cand>_<scope>_<provider> (the oracle's signature: computes the arrays with the segmenter, then calls the core;
-- not ready = the oracle, or an error under m0.require_ready). cand = v2<set> (mode range) or v2m<set> (mode ranges).
--
-- What changed against round 1 (candidate.sql + templates.sql 'claude_mid_rollup' / 'codex_mid_rollup'):
--  1. The segments are PARAMETERS (arrays), as the Go segmenter would pass them; the plpgsql SRF m0.segments is not part
--     of the statement (m2.seg_arrays calls it outside it). unnest of a parameter array is estimated exactly.
--  2. Per kept pair and per tier ONE range read of the tier's rollup table in a LATERAL (OFFSET 0 keeps it a per-pair
--     read of the primary key), not a join of all pairs with all segments.
--       mode range  (the specified shape): one scan over [first segment start, last segment end) of the tier; every
--                   grain is assigned to its segment with width_bucket over that tier's sorted segment starts plus an end
--                   check ((e)[j] is NULL for j = 0), and the ord comes from the segment's ord array. A grain outside
--                   every segment is discarded.
--       mode ranges (variant): the segmenter merges contiguous segments of one tier (across route buckets) into scan
--                   ranges; the LATERAL scans each range (unnest of the range arrays x one index range scan); the ord is
--                   width_bucket(grain_start, p_starts). Nothing is read and discarded; a tier with sparse segments
--                   (Kolkata: 15 minute edges every day) costs one probe per range instead of one scan of the whole
--                   interval. With ONE range per tier it is the same scan as mode range.
--  3. The aggregation per (pair, window key, ord) is INSIDE the per-pair LATERAL (lever-1 style): tier rows and raw rows
--     are unioned and grouped there, so the outer plan sees one row per (pair, window, ord) and no all-pairs grouping.
--     cwt/cwr/cwm/windows (the rank by total over [from, now), rnk <= 8, window_total), the identity scan, the probes,
--     the 200 cap, labels, aliases and the ORDER BY are the oracle's (templates.sql 'head', 'claude_tail', 'codex_tail').
--  4. Raw segments are read per pair only inside the raw segments (ranges, or one scan with the same assignment).
\set ON_ERROR_STOP on
CREATE SCHEMA IF NOT EXISTS m2;

DROP TYPE IF EXISTS m2.segarr_t CASCADE;
-- a<i>: tier i (1 = the widest tier of the set), a0: the raw segments. s/e: starts/ends, sorted; o: ord of each segment.
CREATE TYPE m2.segarr_t AS (
    a0s timestamptz[], a0e timestamptz[], a0o int[],
    a1s timestamptz[], a1e timestamptz[], a1o int[],
    a2s timestamptz[], a2e timestamptz[], a2o int[],
    a3s timestamptz[], a3e timestamptz[], a3o int[],
    a4s timestamptz[], a4e timestamptz[], a4o int[]
);

-- The segment arrays the Go segmenter would pass (computed OUTSIDE the timed statement). mode 'range' = the segments
-- as m0.segments returns them; mode 'ranges' = contiguous segments of one tier merged into one scan range (the ord of a
-- merged range is not used).
CREATE OR REPLACE FUNCTION m2.seg_arrays(p_from timestamptz, p_now timestamptz, p_starts timestamptz[], p_ends timestamptz[],
                                         p_tiers int[], p_mode text) RETURNS m2.segarr_t
LANGUAGE sql STABLE AS $$
WITH seg AS MATERIALIZED (
    SELECT s.ord, s.seg_start, s.seg_end, COALESCE(array_position(p_tiers, NULLIF(s.tier_secs, 0)), 0) AS ti
    FROM m0.segments(p_from, p_now, p_starts, p_ends, p_tiers) s),
mk AS (
    SELECT s.*, CASE WHEN p_mode = 'ranges'
                     THEN lag(s.seg_end) OVER (PARTITION BY s.ti ORDER BY s.seg_start) IS DISTINCT FROM s.seg_start
                     ELSE true END AS newrun
    FROM seg s),
gr AS (
    SELECT m.*, sum(m.newrun::int) OVER (PARTITION BY m.ti ORDER BY m.seg_start) AS run FROM mk m),
r AS (
    SELECT g.ti, g.run, min(g.seg_start) AS s, max(g.seg_end) AS e, min(g.ord) AS o FROM gr g GROUP BY g.ti, g.run)
SELECT ROW(
    COALESCE((SELECT array_agg(r.s ORDER BY r.s) FROM r WHERE r.ti = 0), '{}'), COALESCE((SELECT array_agg(r.e ORDER BY r.s) FROM r WHERE r.ti = 0), '{}'), COALESCE((SELECT array_agg(r.o ORDER BY r.s) FROM r WHERE r.ti = 0), '{}'),
    COALESCE((SELECT array_agg(r.s ORDER BY r.s) FROM r WHERE r.ti = 1), '{}'), COALESCE((SELECT array_agg(r.e ORDER BY r.s) FROM r WHERE r.ti = 1), '{}'), COALESCE((SELECT array_agg(r.o ORDER BY r.s) FROM r WHERE r.ti = 1), '{}'),
    COALESCE((SELECT array_agg(r.s ORDER BY r.s) FROM r WHERE r.ti = 2), '{}'), COALESCE((SELECT array_agg(r.e ORDER BY r.s) FROM r WHERE r.ti = 2), '{}'), COALESCE((SELECT array_agg(r.o ORDER BY r.s) FROM r WHERE r.ti = 2), '{}'),
    COALESCE((SELECT array_agg(r.s ORDER BY r.s) FROM r WHERE r.ti = 3), '{}'), COALESCE((SELECT array_agg(r.e ORDER BY r.s) FROM r WHERE r.ti = 3), '{}'), COALESCE((SELECT array_agg(r.o ORDER BY r.s) FROM r WHERE r.ti = 3), '{}'),
    COALESCE((SELECT array_agg(r.s ORDER BY r.s) FROM r WHERE r.ti = 4), '{}'), COALESCE((SELECT array_agg(r.e ORDER BY r.s) FROM r WHERE r.ti = 4), '{}'), COALESCE((SELECT array_agg(r.o ORDER BY r.s) FROM r WHERE r.ti = 4), '{}')
)::m2.segarr_t
$$;

-- ---- statement part templates ------------------------------------------------------------------------------------------
-- @TN@ the tier name (table suffix), @I@ the tier index (parameter p_a@I@s / e / o).
DROP TABLE IF EXISTS m2.tpl;
CREATE TABLE m2.tpl (name text PRIMARY KEY, body text NOT NULL);

INSERT INTO m2.tpl VALUES ('claude_tier_ranges', $t$
(SELECT width_bucket(g.grain_start, p_starts) AS ord, g.samples::bigint AS samples, g.five_n::bigint AS five_n,
        g.five_max::int AS five_max, g.seven_n::bigint AS seven_n, g.seven_max::int AS seven_max
 FROM unnest(p_a@I@s, p_a@I@e) AS rg(lo, hi)
 CROSS JOIN LATERAL (
     SELECT r.grain_start, r.samples, r.five_n, r.five_max, r.seven_n, r.seven_max
     FROM m0r.anthropic_@TN@ r
     WHERE r.user_id = k.user_id AND r.user_secret_id = k.ident
       AND r.grain_start >= rg.lo AND r.grain_start < rg.hi
     OFFSET 0
 ) g)
$t$);

INSERT INTO m2.tpl VALUES ('claude_raw_ranges', $t$
(SELECT q.ord, count(*) AS samples, count(q.five_hour_pct) AS five_n, COALESCE(max(q.five_hour_pct), 0)::int AS five_max,
        count(q.seven_day_pct) AS seven_n, COALESCE(max(q.seven_day_pct), 0)::int AS seven_max
 FROM unnest(p_a0s, p_a0e) AS rg(lo, hi)
 CROSS JOIN LATERAL (
     SELECT width_bucket(s.bucket_start, p_starts) AS ord, s.five_hour_pct, s.seven_day_pct
     FROM anthropic_usage_samples s
     WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident
       AND s.bucket_start >= rg.lo AND s.bucket_start < rg.hi
     OFFSET 0
 ) q
 GROUP BY q.ord)
$t$);

INSERT INTO m2.tpl VALUES ('claude_tier_range', $t$
(SELECT (p_a@I@o)[g.j] AS ord, g.samples::bigint AS samples, g.five_n::bigint AS five_n,
        g.five_max::int AS five_max, g.seven_n::bigint AS seven_n, g.seven_max::int AS seven_max
 FROM (
     SELECT width_bucket(r.grain_start, p_a@I@s) AS j, r.grain_start, r.samples, r.five_n, r.five_max, r.seven_n, r.seven_max
     FROM m0r.anthropic_@TN@ r
     WHERE r.user_id = k.user_id AND r.user_secret_id = k.ident
       AND r.grain_start >= (p_a@I@s)[1] AND r.grain_start < (p_a@I@e)[cardinality(p_a@I@e)]
     OFFSET 0
 ) g
 WHERE g.grain_start < (p_a@I@e)[g.j])
$t$);

INSERT INTO m2.tpl VALUES ('claude_raw_range', $t$
(SELECT (p_a0o)[q.j] AS ord, count(*) AS samples, count(q.five_hour_pct) AS five_n, COALESCE(max(q.five_hour_pct), 0)::int AS five_max,
        count(q.seven_day_pct) AS seven_n, COALESCE(max(q.seven_day_pct), 0)::int AS seven_max
 FROM (
     SELECT width_bucket(s.bucket_start, p_a0s) AS j, s.bucket_start, s.five_hour_pct, s.seven_day_pct
     FROM anthropic_usage_samples s
     WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident
       AND s.bucket_start >= (p_a0s)[1] AND s.bucket_start < (p_a0e)[cardinality(p_a0e)]
     OFFSET 0
 ) q
 WHERE q.bucket_start < (p_a0e)[q.j]
 GROUP BY q.j)
$t$);

INSERT INTO m2.tpl VALUES ('codex_tier_ranges', $t$
(SELECT g.wid, g.slot, g.w, width_bucket(g.grain_start, p_starts) AS ord, g.samples::bigint AS samples,
        g.reported::bigint AS reported, g.max_used, g.approx
 FROM unnest(p_a@I@s, p_a@I@e) AS rg(lo, hi)
 CROSS JOIN LATERAL (
     SELECT r.grain_start, r.window_id COLLATE "default" AS wid, r.slot,
            CASE WHEN r.window_seconds_null THEN NULL ELSE r.window_seconds END AS w,
            r.samples, r.reported, r.max_used, r.approx
     FROM m0r.codex_@TN@ r
     WHERE r.user_id = k.user_id AND r.provider_account_id = k.ident
       AND r.grain_start >= rg.lo AND r.grain_start < rg.hi
     OFFSET 0
 ) g)
$t$);

INSERT INTO m2.tpl VALUES ('codex_raw_ranges', $t$
(SELECT c.wid, c.slot, c.w, c.ord, count(*)::bigint AS samples, count(c.p)::bigint AS reported, max(c.p) AS max_used,
        COALESCE(bool_or(c.rd), false) AS approx
 FROM (
     SELECT s.ord, (b.v ->> 'id')::text AS wid, win.slot, (win.j ->> 'w')::numeric::bigint AS w,
            (win.j ->> 'p')::numeric AS p, COALESCE((win.j ->> 'rd')::boolean, false) AS rd
     FROM unnest(p_a0s, p_a0e) AS rg(lo, hi)
     CROSS JOIN LATERAL (
         SELECT s.buckets, width_bucket(s.bucket_start, p_starts) AS ord
         FROM codex_usage_samples s
         WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident
           AND s.bucket_start >= rg.lo AND s.bucket_start < rg.hi
         -- Deliberate pull-up fence, as in the oracle.
         OFFSET 0
     ) s
     CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
     CROSS JOIN LATERAL (
         SELECT 1::smallint AS slot, b.v -> 's1' AS j
         UNION ALL
         SELECT 2::smallint AS slot, b.v -> 's2' AS j
     ) win
     WHERE jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
 ) c
 GROUP BY c.wid, c.slot, c.w, c.ord)
$t$);

INSERT INTO m2.tpl VALUES ('codex_tier_range', $t$
(SELECT g.wid, g.slot, g.w, (p_a@I@o)[g.j] AS ord, g.samples::bigint AS samples,
        g.reported::bigint AS reported, g.max_used, g.approx
 FROM (
     SELECT width_bucket(r.grain_start, p_a@I@s) AS j, r.grain_start, r.window_id COLLATE "default" AS wid, r.slot,
            CASE WHEN r.window_seconds_null THEN NULL ELSE r.window_seconds END AS w,
            r.samples, r.reported, r.max_used, r.approx
     FROM m0r.codex_@TN@ r
     WHERE r.user_id = k.user_id AND r.provider_account_id = k.ident
       AND r.grain_start >= (p_a@I@s)[1] AND r.grain_start < (p_a@I@e)[cardinality(p_a@I@e)]
     OFFSET 0
 ) g
 WHERE g.grain_start < (p_a@I@e)[g.j])
$t$);

INSERT INTO m2.tpl VALUES ('codex_raw_range', $t$
(SELECT c.wid, c.slot, c.w, (p_a0o)[c.j] AS ord, count(*)::bigint AS samples, count(c.p)::bigint AS reported, max(c.p) AS max_used,
        COALESCE(bool_or(c.rd), false) AS approx
 FROM (
     SELECT s.j, s.bucket_start, (b.v ->> 'id')::text AS wid, win.slot, (win.j ->> 'w')::numeric::bigint AS w,
            (win.j ->> 'p')::numeric AS p, COALESCE((win.j ->> 'rd')::boolean, false) AS rd
     FROM (
         SELECT s.buckets, s.bucket_start, width_bucket(s.bucket_start, p_a0s) AS j
         FROM codex_usage_samples s
         WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident
           AND s.bucket_start >= (p_a0s)[1] AND s.bucket_start < (p_a0e)[cardinality(p_a0e)]
         -- Deliberate pull-up fence, as in the oracle.
         OFFSET 0
     ) s
     CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
     CROSS JOIN LATERAL (
         SELECT 1::smallint AS slot, b.v -> 's1' AS j
         UNION ALL
         SELECT 2::smallint AS slot, b.v -> 's2' AS j
     ) win
     WHERE s.bucket_start < (p_a0e)[s.j]
       AND jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
 ) c
 GROUP BY c.wid, c.slot, c.w, c.j)
$t$);

-- the outer shells: the per-pair LATERAL around the unioned parts
INSERT INTO m2.tpl VALUES ('claude_shell', $t$
,
agg AS (
    SELECT k.user_id, k.ident,
           array_agg(a.ord ORDER BY a.ord) AS ords,
           array_agg(a.samples ORDER BY a.ord) AS samples,
           array_agg(a.five_n ORDER BY a.ord) AS five_n,
           array_agg(a.five_max ORDER BY a.ord) AS five_max,
           array_agg(a.seven_n ORDER BY a.ord) AS seven_n,
           array_agg(a.seven_max ORDER BY a.ord) AS seven_max
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT x.ord, sum(x.samples)::bigint AS samples, sum(x.five_n)::bigint AS five_n, max(x.five_max)::int AS five_max,
               sum(x.seven_n)::bigint AS seven_n, max(x.seven_max)::int AS seven_max
        FROM (
@PARTS@
        ) x
        GROUP BY x.ord
    ) a
    GROUP BY k.user_id, k.ident
)
$t$);

INSERT INTO m2.tpl VALUES ('codex_shell', $t$
,
cwo AS (
    SELECT k.user_id, k.ident, a.wid, a.slot, a.w, a.ord, a.samples, a.reported, a.max_used, a.approx
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT x.wid, (CASE x.slot WHEN 1 THEN 'primary' ELSE 'secondary' END)::text AS slot, x.w, x.ord,
               sum(x.samples)::bigint AS samples, sum(x.reported)::bigint AS reported,
               COALESCE(max(x.max_used), 0)::float8 AS max_used, COALESCE(bool_or(x.approx), false) AS approx
        FROM (
@PARTS@
        ) x
        GROUP BY x.wid, x.slot, x.w, x.ord
    ) a
)
$t$);

-- Round 3, outer ranking. The oracle ranks the per-bucket rows (about 36,000 at admin scope: 200 pairs x about 180 window-bucket rows) with
-- three window passes (cwt, cwr, cwm) and only then caps at rnk <= 8. Two restructurings, both with the oracle's output:
--   keys: cwo is MATERIALIZED; the total, the dense_rank (same ORDER BY: total DESC, wid COLLATE "C", slot COLLATE "C", w NULLS LAST)
--         and window_total are computed over the distinct (pair, window key) rows (about 800), then rnk <= 8 is joined back to cwo
--         for the per-bucket arrays (the join compares w as (w IS NULL, COALESCE(w, 0)) so that it is hashable and NULL-safe).
--   pair: the same rank / cap and the arrays are computed INSIDE the per-pair LATERAL (a pair's rows are about 180, sorts fit in memory),
--         so the outer plan sees only the rnk <= 8 rows (one per pair and window key).
--   pairk: as pair, but the window keys come first: per pair one row per window key (about 4) carries the total and the per-bucket arrays
--         (one grouped aggregate), the dense_rank and window_total are computed over those rows, rnk <= 8 caps them (no join back, no
--         per-bucket window passes).
-- Both feed the oracle's own tail from `idents AS (` on (the tail text is taken from m0.tpl 'codex_tail', not copied).
INSERT INTO m2.tpl VALUES ('codex_shell_keys', $t$
,
cwo AS MATERIALIZED (
    SELECT k.user_id, k.ident, a.wid, a.slot, a.w, a.ord, a.samples, a.reported, a.max_used, a.approx
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT x.wid, (CASE x.slot WHEN 1 THEN 'primary' ELSE 'secondary' END)::text AS slot, x.w, x.ord,
               sum(x.samples)::bigint AS samples, sum(x.reported)::bigint AS reported,
               COALESCE(max(x.max_used), 0)::float8 AS max_used, COALESCE(bool_or(x.approx), false) AS approx
        FROM (
@PARTS@
        ) x
        GROUP BY x.wid, x.slot, x.w, x.ord
    ) a
),
cwk AS (
    SELECT o.user_id, o.ident, o.wid, o.slot, o.w, (sum(o.samples))::bigint AS total
    FROM cwo o
    GROUP BY o.user_id, o.ident, o.wid, o.slot, o.w
),
cwr AS (
    SELECT t.user_id, t.ident, t.wid, t.slot, t.w, t.total,
           dense_rank() OVER (PARTITION BY t.user_id, t.ident
                              ORDER BY t.total DESC, t.wid COLLATE "C", t.slot COLLATE "C", t.w NULLS LAST) AS rnk
    FROM cwk t
),
cwm AS (
    SELECT r.user_id, r.ident, r.wid, r.slot, r.w, r.rnk,
           (max(r.rnk) OVER (PARTITION BY r.user_id, r.ident))::bigint AS window_total
    FROM cwr r
),
windows AS (
    SELECT m.user_id, m.ident, m.wid, m.slot, m.w, m.rnk, m.window_total,
           array_agg(o.ord ORDER BY o.ord) AS ords,
           array_agg(o.samples ORDER BY o.ord) AS samples,
           array_agg(o.reported ORDER BY o.ord) AS reported,
           array_agg(o.max_used ORDER BY o.ord) AS max_used,
           array_agg(o.approx ORDER BY o.ord) AS approx
    FROM cwm m
    JOIN cwo o ON o.user_id = m.user_id AND o.ident = m.ident AND o.wid = m.wid AND o.slot = m.slot
              AND (o.w IS NULL) = (m.w IS NULL) AND COALESCE(o.w, 0) = COALESCE(m.w, 0)
    WHERE m.rnk <= 8
    GROUP BY m.user_id, m.ident, m.wid, m.slot, m.w, m.rnk, m.window_total
)
$t$);

INSERT INTO m2.tpl VALUES ('codex_shell_pair', $t$
,
windows AS (
    SELECT k.user_id, k.ident, a.wid, a.slot, a.w, a.rnk, a.window_total, a.ords, a.samples, a.reported, a.max_used, a.approx
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT d.wid, d.slot, d.w, d.rnk, d.window_total,
               array_agg(d.ord ORDER BY d.ord) AS ords,
               array_agg(d.samples ORDER BY d.ord) AS samples,
               array_agg(d.reported ORDER BY d.ord) AS reported,
               array_agg(d.max_used ORDER BY d.ord) AS max_used,
               array_agg(d.approx ORDER BY d.ord) AS approx
        FROM (
            SELECT r.wid, r.slot, r.w, r.ord, r.samples, r.reported, r.max_used, r.approx, r.rnk,
                   (max(r.rnk) OVER ())::bigint AS window_total
            FROM (
                SELECT t.wid, t.slot, t.w, t.ord, t.samples, t.reported, t.max_used, t.approx,
                       dense_rank() OVER (ORDER BY t.total DESC, t.wid COLLATE "C", t.slot COLLATE "C", t.w NULLS LAST) AS rnk
                FROM (
                    SELECT o.wid, o.slot, o.w, o.ord, o.samples, o.reported, o.max_used, o.approx,
                           (sum(o.samples) OVER (PARTITION BY o.wid, o.slot, o.w))::bigint AS total
                    FROM (
                        SELECT x.wid, (CASE x.slot WHEN 1 THEN 'primary' ELSE 'secondary' END)::text AS slot, x.w, x.ord,
                               sum(x.samples)::bigint AS samples, sum(x.reported)::bigint AS reported,
                               COALESCE(max(x.max_used), 0)::float8 AS max_used, COALESCE(bool_or(x.approx), false) AS approx
                        FROM (
@PARTS@
                        ) x
                        GROUP BY x.wid, x.slot, x.w, x.ord
                    ) o
                ) t
            ) r
        ) d
        WHERE d.rnk <= 8
        GROUP BY d.wid, d.slot, d.w, d.rnk, d.window_total
    ) a
)
$t$);

INSERT INTO m2.tpl VALUES ('codex_shell_pairk', $t$
,
windows AS (
    SELECT k.user_id, k.ident, a.wid, a.slot, a.w, a.rnk, a.window_total, a.ords, a.samples, a.reported, a.max_used, a.approx
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT s.wid, s.slot, s.w, s.rnk, s.window_total, s.ords, s.samples, s.reported, s.max_used, s.approx
        FROM (
            SELECT r.wid, r.slot, r.w, r.rnk, (max(r.rnk) OVER ())::bigint AS window_total,
                   r.ords, r.samples, r.reported, r.max_used, r.approx
            FROM (
                -- one row per window key (about 4 per pair): the total, the rank over these rows, and the per-bucket arrays carried along
                SELECT t.wid, t.slot, t.w, t.ords, t.samples, t.reported, t.max_used, t.approx,
                       dense_rank() OVER (ORDER BY t.total DESC, t.wid COLLATE "C", t.slot COLLATE "C", t.w NULLS LAST) AS rnk
                FROM (
                    SELECT o.wid, o.slot, o.w, (sum(o.samples))::bigint AS total,
                           array_agg(o.ord ORDER BY o.ord) AS ords,
                           array_agg(o.samples ORDER BY o.ord) AS samples,
                           array_agg(o.reported ORDER BY o.ord) AS reported,
                           array_agg(o.max_used ORDER BY o.ord) AS max_used,
                           array_agg(o.approx ORDER BY o.ord) AS approx
                    FROM (
                        SELECT x.wid, (CASE x.slot WHEN 1 THEN 'primary' ELSE 'secondary' END)::text AS slot, x.w, x.ord,
                               sum(x.samples)::bigint AS samples, sum(x.reported)::bigint AS reported,
                               COALESCE(max(x.max_used), 0)::float8 AS max_used, COALESCE(bool_or(x.approx), false) AS approx
                        FROM (
@PARTS@
                        ) x
                        GROUP BY x.wid, x.slot, x.w, x.ord
                    ) o
                    GROUP BY o.wid, o.slot, o.w
                ) t
            ) r
        ) s
        WHERE s.rnk <= 8
    ) a
)
$t$);

-- ---- the generator -------------------------------------------------------------------------------------------------------
-- m2.gen(cand, set, mode): creates m0.<cand>_core_<scope>_<provider> and m0.<cand>_<scope>_<provider> (the four statements)
-- for the installed tier set. cand = v2<set> (mode range) or v2m<set> (mode ranges).
CREATE OR REPLACE FUNCTION m2.gen(p_cand text, p_set text, p_mode text, p_rank text DEFAULT 'oracle') RETURNS void LANGUAGE plpgsql AS $gen$
DECLARE
    v_names text[]; v_secs int[]; nt int; i int;
    v_scope text; v_prov text; v_head text; v_tail text; v_parts text; v_body text;
    v_args text; v_cols text; v_arrs text; v_call text; v_wcall text;
BEGIN
    IF p_mode NOT IN ('range', 'ranges') THEN RAISE EXCEPTION 'mode must be range or ranges'; END IF;
    IF p_rank NOT IN ('oracle', 'keys', 'pair', 'pairk') THEN RAISE EXCEPTION 'rank must be oracle, keys, pair or pairk'; END IF;
    IF (SELECT tierset FROM m0r.config) IS DISTINCT FROM p_set THEN
        RAISE EXCEPTION 'tier set % is not the installed one (%)', p_set, (SELECT tierset FROM m0r.config);
    END IF;
    SELECT array_agg(name ORDER BY secs DESC), array_agg(secs ORDER BY secs DESC) INTO v_names, v_secs FROM m0r.tier;
    nt := cardinality(v_names);
    IF nt > 4 THEN RAISE EXCEPTION 'at most 4 tiers'; END IF;
    FOREACH v_scope IN ARRAY ARRAY['owner', 'all'] LOOP
        FOREACH v_prov IN ARRAY ARRAY['claude', 'codex'] LOOP
            v_head := (SELECT body FROM m0.tpl WHERE name = 'head');
            v_tail := (SELECT body FROM m0.tpl WHERE name = v_prov || '_tail');
            -- the parts: one per tier, the raw part last
            v_parts := '';
            FOR i IN 1..nt LOOP
                v_parts := v_parts || CASE WHEN i > 1 THEN E'\nUNION ALL\n' ELSE '' END
                    || replace(replace((SELECT body FROM m2.tpl WHERE name = v_prov || '_tier_' || p_mode), '@TN@', v_names[i]), '@I@', i::text);
            END LOOP;
            v_parts := v_parts || E'\nUNION ALL\n' || (SELECT body FROM m2.tpl WHERE name = v_prov || '_raw_' || p_mode);
            IF v_prov = 'codex' AND p_rank <> 'oracle' THEN
                -- the oracle's tail from `idents AS (` on (cwt, cwr, cwm and windows are replaced by the shell)
                v_tail := ',' || substr(v_tail, strpos(v_tail, E'\nidents AS ('));
                v_body := v_head || replace((SELECT body FROM m2.tpl WHERE name = 'codex_shell_' || p_rank), '@PARTS@', v_parts) || v_tail;
            ELSE
                v_body := v_head || replace((SELECT body FROM m2.tpl WHERE name = v_prov || '_shell'), '@PARTS@', v_parts) || v_tail;
            END IF;
            v_body := replace(replace(v_body, '@T@', CASE v_prov WHEN 'claude' THEN 'anthropic_usage_samples' ELSE 'codex_usage_samples' END),
                              '@I@', CASE v_prov WHEN 'claude' THEN 'user_secret_id' ELSE 'provider_account_id' END);
            v_body := replace(replace(v_body, '@OW1@', CASE v_scope WHEN 'owner' THEN 'WHERE s.user_id = p_user' ELSE '' END),
                              '@OW2@', CASE v_scope WHEN 'owner' THEN 'AND s.user_id = p_user' ELSE '' END);
            v_body := replace(replace(v_body, '@EMAIL@', CASE v_scope WHEN 'owner' THEN '''''::text' ELSE 'COALESCE(u.email, '''')::text' END),
                              '@UJOIN@', CASE v_scope WHEN 'owner' THEN '' ELSE 'LEFT JOIN users u ON u.id = k.user_id' END);
            -- the argument lists: the oracle's now, from, outside, starts (p_ends is not needed), then the arrays
            v_arrs := ''; v_call := '';
            FOR i IN 1..nt LOOP
                v_arrs := v_arrs || format(', p_a%1$ss timestamptz[], p_a%1$se timestamptz[]', i) || CASE p_mode WHEN 'range' THEN format(', p_a%1$so int[]', i) ELSE '' END;
                v_call := v_call || format(', sa.a%1$ss, sa.a%1$se', i) || CASE p_mode WHEN 'range' THEN format(', sa.a%1$so', i) ELSE '' END;
            END LOOP;
            v_arrs := v_arrs || ', p_a0s timestamptz[], p_a0e timestamptz[]' || CASE p_mode WHEN 'range' THEN ', p_a0o int[]' ELSE '' END;
            v_call := v_call || ', sa.a0s, sa.a0e' || CASE p_mode WHEN 'range' THEN ', sa.a0o' ELSE '' END;
            v_args := CASE v_scope WHEN 'owner' THEN 'p_user uuid, ' ELSE '' END
                      || 'p_now timestamptz, p_from timestamptz, p_outside timestamptz, p_starts timestamptz[]' || v_arrs;
            v_cols := CASE v_prov WHEN 'claude'
                THEN 'user_id uuid, user_secret_id uuid, label text, deleted boolean, disabled boolean, email text, first_sample timestamptz, ords int[], samples bigint[], five_n bigint[], five_max int[], seven_n bigint[], seven_max int[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
                ELSE 'user_id uuid, provider_account_id uuid, deleted boolean, aliases text[], alias_disabled boolean[], email text, first_sample timestamptz, window_id text, window_slot text, window_seconds bigint, window_rank bigint, window_total bigint, ords int[], samples bigint[], reported bigint[], max_used float8[], approx boolean[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
                END;
            EXECUTE format('CREATE OR REPLACE FUNCTION m0.%I(%s) RETURNS TABLE (%s) LANGUAGE sql STABLE AS %L',
                           p_cand || '_core_' || v_scope || '_' || v_prov, v_args, v_cols, v_body);
            -- the wrapper with the oracle's signature
            v_wcall := CASE v_scope WHEN 'owner' THEN 'p_user, ' ELSE '' END || 'p_now, p_from, p_outside, p_starts';
            EXECUTE format($f$CREATE OR REPLACE FUNCTION m0.%1$I(%2$s) RETURNS TABLE (%3$s) LANGUAGE plpgsql STABLE AS $b$
DECLARE sa m2.segarr_t;
BEGIN
    IF (SELECT st.ready FROM m0r.state st WHERE st.provider = %4$L) IS TRUE THEN
        sa := m2.seg_arrays(p_from, p_now, p_starts, p_ends, %8$L::int[], %9$L);
        RETURN QUERY SELECT * FROM m0.%5$I(%6$s%10$s);
    ELSIF COALESCE(current_setting('m0.require_ready', true), 'off') IN ('on', 'true', '1', 'yes') THEN
        RAISE EXCEPTION USING ERRCODE = 'object_not_in_prerequisite_state',
            MESSAGE = 'm0.require_ready is on and the %4$s rollup is not ready: refusing the oracle fallback';
    ELSE
        RETURN QUERY SELECT * FROM m0.%7$I(%11$s);
    END IF;
END
$b$$f$, p_cand || '_' || v_scope || '_' || v_prov,
                CASE v_scope WHEN 'owner' THEN 'p_user uuid, ' ELSE '' END
                    || 'p_now timestamptz, p_from timestamptz, p_outside timestamptz, p_starts timestamptz[], p_ends timestamptz[]',
                v_cols,
                CASE v_prov WHEN 'claude' THEN 'anthropic' ELSE 'codex' END,
                p_cand || '_core_' || v_scope || '_' || v_prov, v_wcall,
                'oracle_' || v_scope || '_' || v_prov,
                (SELECT '{' || string_agg(s::text, ',' ORDER BY s DESC) || '}' FROM unnest(v_secs) s), p_mode, v_call,
                CASE v_scope WHEN 'owner' THEN 'p_user, ' ELSE '' END || 'p_now, p_from, p_outside, p_starts, p_ends');
        END LOOP;
    END LOOP;
    RAISE NOTICE 'candidate %: m0."%_{owner,all}_{claude,codex}" and the _core_ statements created over tiers % (mode %, outer ranking %)', p_cand, p_cand, v_names, p_mode, p_rank;
END
$gen$;

-- install: psql -v tierset=... -v mode=... (defaults: the installed set, range)
\if :{?tierset}
\else
  SELECT tierset FROM m0r.config \gset
\endif
\if :{?mode}
\else
  \set mode range
\endif
\if :{?rank}
\else
  \set rank oracle
\endif
-- candidate names: v2<set> (mode range), v2m<set> (mode ranges), v3k<set> / v3p<set> / v3q<set> (ranges, rank 'keys' / 'pair' / 'pairk')
SELECT m2.gen(CASE WHEN :'rank' = 'keys' THEN 'v3k' WHEN :'rank' = 'pair' THEN 'v3p' WHEN :'rank' = 'pairk' THEN 'v3q' WHEN :'mode' = 'range' THEN 'v2' ELSE 'v2m' END || :'tierset',
              :'tierset', :'mode', :'rank');
