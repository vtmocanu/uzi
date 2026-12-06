-- Issue #4967 M1 prototype (part D1b): the statement templates and the segmenter shared by candidate.sql and
-- lever1.sql. Non-normative prototype artifact. Load it after oracle.sql and bounds.sql (it needs schema m0).
--
-- m0.segments(from, now, bucket_starts, bucket_ends, tiers) is the SQL stand-in for the Go segmenter of the real
-- design. For every bucket [lo, hi) with lo = max(start, from) and hi = min(end, now) it returns contiguous
-- segments, each either a run of whole grains of ONE tier (tier_secs = the tier's width) or a raw segment
-- (tier_secs = 0). Greedy: at the current position take the largest tier that is aligned there and fits before hi,
-- as many grains of it as stay inside the next larger tier's grid point; otherwise read raw up to the next finest
-- grid point (or hi). So every edge off the finest grid and the grain containing hi (= the grain containing now,
-- for the last bucket) is read raw, and every sample of the oracle's set falls in exactly one segment.
-- Calendar buckets are non-overlapping and ascending (m0.check_bounds), as in the route.
-- Tier widths are in seconds, descending. All arithmetic is on absolute intervals (seconds), never days, so the
-- session TimeZone cannot matter.
CREATE SCHEMA IF NOT EXISTS m0;

CREATE OR REPLACE FUNCTION m0.segments(p_from timestamptz, p_now timestamptz, p_starts timestamptz[],
                                       p_ends timestamptz[], p_tiers int[])
RETURNS TABLE (ord int, seg_start timestamptz, seg_end timestamptz, tier_secs int)
LANGUAGE plpgsql STABLE AS $$
DECLARE
    c_origin constant timestamptz := '2000-01-01 00:00:00+00';
    n  int := COALESCE(cardinality(p_starts), 0);
    nt int := COALESCE(cardinality(p_tiers), 0);
    i int; k int;
    lo timestamptz; hi timestamptz; pos timestamptz; e timestamptz; lim timestamptz; g timestamptz;
    w interval; wl interval; wf interval; done boolean;
BEGIN
    FOR i IN 1..n LOOP
        lo := greatest(p_starts[i], p_from);
        hi := least(p_ends[i], p_now);
        pos := lo;
        WHILE pos < hi LOOP
            done := false;
            FOR k IN 1..nt LOOP
                w := make_interval(secs => p_tiers[k]);
                IF date_bin(w, pos, c_origin) = pos AND pos + w <= hi THEN
                    lim := hi;
                    IF k > 1 THEN
                        wl := make_interval(secs => p_tiers[k - 1]);
                        g := date_bin(wl, pos, c_origin);
                        IF g <> pos THEN lim := least(hi, g + wl); END IF;
                    END IF;
                    e := pos + (floor(extract(epoch FROM lim - pos) / p_tiers[k]))::float8 * w;
                    ord := i; seg_start := pos; seg_end := e; tier_secs := p_tiers[k];
                    RETURN NEXT;
                    pos := e;
                    done := true;
                    EXIT;
                END IF;
            END LOOP;
            IF NOT done THEN
                IF nt = 0 THEN
                    e := hi;
                ELSE
                    wf := make_interval(secs => p_tiers[nt]);
                    g := date_bin(wf, pos, c_origin);
                    IF g = pos THEN e := hi; ELSE e := least(hi, g + wf); END IF;
                END IF;
                ord := i; seg_start := pos; seg_end := e; tier_secs := 0;
                RETURN NEXT;
                pos := e;
            END IF;
        END LOOP;
    END LOOP;
END
$$;

-- The tiling test: raises unless, for every bucket, the segments tile [lo, hi) exactly (no gap, no overlap, in
-- order), tier segments sit on their grid, and every probe instant (every segment edge +-1 microsecond, every
-- distinct sample bucket_start of both tables) is covered by exactly one segment when the oracle's predicate
-- admits it and by none when it does not. Returns the number of segments.
CREATE OR REPLACE FUNCTION m0.segments_check(p_from timestamptz, p_now timestamptz, p_starts timestamptz[],
                                             p_ends timestamptz[], p_tiers int[]) RETURNS int
LANGUAGE plpgsql AS $$
DECLARE
    c_origin constant timestamptz := '2000-01-01 00:00:00+00';
    n int := COALESCE(cardinality(p_starts), 0);
    i int; v_cnt int; v_bad bigint; r record; v_prev timestamptz;
BEGIN
    CREATE TEMP TABLE IF NOT EXISTS m0_seg_tmp (ord int, seg_start timestamptz, seg_end timestamptz, tier_secs int) ON COMMIT PRESERVE ROWS;
    TRUNCATE m0_seg_tmp;
    INSERT INTO m0_seg_tmp SELECT * FROM m0.segments(p_from, p_now, p_starts, p_ends, p_tiers);
    SELECT count(*) INTO v_cnt FROM m0_seg_tmp;
    FOR i IN 1..n LOOP
        v_prev := NULL;
        FOR r IN SELECT * FROM m0_seg_tmp s WHERE s.ord = i ORDER BY s.seg_start LOOP
            IF NOT (r.seg_start < r.seg_end) THEN RAISE EXCEPTION 'bucket %: empty segment %', i, r; END IF;
            IF v_prev IS NULL THEN
                IF r.seg_start <> greatest(p_starts[i], p_from) THEN RAISE EXCEPTION 'bucket %: first segment starts at % not at lo %', i, r.seg_start, greatest(p_starts[i], p_from); END IF;
            ELSIF r.seg_start <> v_prev THEN
                RAISE EXCEPTION 'bucket %: gap or overlap at % (previous end %)', i, r.seg_start, v_prev;
            END IF;
            IF r.tier_secs > 0 THEN
                IF date_bin(make_interval(secs => r.tier_secs), r.seg_start, c_origin) <> r.seg_start
                   OR date_bin(make_interval(secs => r.tier_secs), r.seg_end, c_origin) <> r.seg_end THEN
                    RAISE EXCEPTION 'bucket %: tier-% segment % is off its grid', i, r.tier_secs, r;
                END IF;
            END IF;
            v_prev := r.seg_end;
        END LOOP;
        IF greatest(p_starts[i], p_from) < least(p_ends[i], p_now) THEN
            IF v_prev IS DISTINCT FROM least(p_ends[i], p_now) THEN RAISE EXCEPTION 'bucket %: last segment ends at % not at hi %', i, v_prev, least(p_ends[i], p_now); END IF;
        ELSIF v_prev IS NOT NULL THEN
            RAISE EXCEPTION 'bucket %: segments for an empty bucket', i;
        END IF;
    END LOOP;
    IF EXISTS (SELECT 1 FROM m0_seg_tmp s WHERE s.ord < 1 OR s.ord > n) THEN RAISE EXCEPTION 'segment with an ord outside 1..%', n; END IF;
    -- sample-level exactly-once, on probes and on the real data
    SELECT count(*) INTO v_bad
    FROM (SELECT x.ts,
                 (x.ts >= p_from AND x.ts < p_now AND width_bucket(x.ts, p_starts) >= 1
                  AND x.ts < p_ends[GREATEST(width_bucket(x.ts, p_starts), 1)]) AS inc
          FROM (SELECT s.seg_start + d AS ts FROM m0_seg_tmp s CROSS JOIN (VALUES (interval '-1 microsecond'), (interval '0'), (interval '1 microsecond')) d(d)
                UNION SELECT s.seg_end + d FROM m0_seg_tmp s CROSS JOIN (VALUES (interval '-1 microsecond'), (interval '0'), (interval '1 microsecond')) d(d)
                UNION SELECT p_now + d FROM (VALUES (interval '-1 microsecond'), (interval '0'), (interval '1 microsecond')) d(d)
                UNION SELECT p_from + d FROM (VALUES (interval '-1 microsecond'), (interval '0'), (interval '1 microsecond')) d(d)
                UNION SELECT bucket_start FROM anthropic_usage_samples
                UNION SELECT bucket_start FROM codex_usage_samples) x
          WHERE x.ts IS NOT NULL) q
    WHERE (SELECT count(*) FROM m0_seg_tmp s WHERE q.ts >= s.seg_start AND q.ts < s.seg_end) <> CASE WHEN q.inc THEN 1 ELSE 0 END;
    IF v_bad > 0 THEN RAISE EXCEPTION '% probe instants are not covered exactly once (or covered although excluded)', v_bad; END IF;
    RETURN v_cnt;
END
$$;

-- ---- statement templates ---------------------------------------------------------------------------------------
-- Fragments of the oracle statements with named parameters (p_user p_now p_from p_outside p_starts p_ends). The
-- identity scan (pairs), the per-pair probes (pf: first_sample, in_window, outside), the 200 cap (kept, sel), scope,
-- the label/alias joins, the output columns and the ORDER BY are the oracle's, unchanged in behaviour.
-- Placeholders: @T@ sample table, @I@ identity column, @OW1@ / @OW2@ owner filters, @EMAIL@ / @UJOIN@ the
-- owner-only or all-users email.
DROP TABLE IF EXISTS m0.tpl;
CREATE TABLE m0.tpl (name text PRIMARY KEY, body text NOT NULL);

INSERT INTO m0.tpl VALUES ('head', $t$
WITH RECURSIVE
pairs AS (
    (SELECT s.user_id, s.@I@ AS ident
     FROM @T@ s
     @OW1@
     ORDER BY s.user_id, s.@I@
     LIMIT 1)
    UNION ALL
    SELECT n.user_id, n.ident
    FROM pairs p
    CROSS JOIN LATERAL (
        SELECT s.user_id, s.@I@ AS ident
        FROM @T@ s
        WHERE (s.user_id, s.@I@) > (p.user_id, p.ident)
          @OW2@
        ORDER BY s.user_id, s.@I@
        LIMIT 1
    ) n
),
pf AS (
    SELECT p.user_id, p.ident,
           (SELECT s.bucket_start
            FROM @T@ s
            WHERE s.user_id = p.user_id AND s.@I@ = p.ident
              AND s.bucket_start < p_now
            ORDER BY s.user_id, s.@I@, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM @T@ s
            WHERE s.user_id = p.user_id AND s.@I@ = p.ident
              AND s.bucket_start >= p_from
              AND s.bucket_start < p_now
            -- Deliberate pull-up/hash fence, as in the oracle: the ORDER BY .. LIMIT 1 keeps this a per-pair probe.
            ORDER BY s.user_id, s.@I@, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM @T@ s
            WHERE s.user_id = p.user_id AND s.@I@ = p.ident
              AND s.bucket_start < LEAST(p_outside, p_now)) AS outside
    FROM pairs p
),
kept AS (
    SELECT n.user_id, n.ident, n.first_sample, n.rn
    FROM (
        SELECT pf.user_id, pf.ident, pf.first_sample,
               row_number() OVER (ORDER BY pf.user_id, pf.ident) AS rn
        FROM pf
        WHERE pf.in_window
    ) n
    WHERE n.rn <= 201
),
sel AS (
    SELECT k.user_id, k.ident, k.first_sample
    FROM kept k
    WHERE k.rn <= 200
),
scope AS (
    SELECT min(pf.first_sample)::timestamptz AS history_start,
           COALESCE(sum(pf.outside), 0)::bigint AS outside_calendar_samples,
           EXISTS (SELECT 1 FROM kept k WHERE k.rn = 201) AS truncated
    FROM pf
)
$t$);

INSERT INTO m0.tpl VALUES ('claude_tail', $t$
,
idents AS (
    SELECT k.user_id, k.ident, k.first_sample,
           us.label AS label,
           (us.id IS NULL) AS deleted,
           (us.disabled_at IS NOT NULL) AS disabled,
           @EMAIL@ AS email,
           COALESCE(agg.ords, '{}')::int[] AS ords,
           COALESCE(agg.samples, '{}')::bigint[] AS samples,
           COALESCE(agg.five_n, '{}')::bigint[] AS five_n,
           COALESCE(agg.five_max, '{}')::int[] AS five_max,
           COALESCE(agg.seven_n, '{}')::bigint[] AS seven_n,
           COALESCE(agg.seven_max, '{}')::int[] AS seven_max
    FROM sel k
    LEFT JOIN user_secrets us ON us.id = k.ident AND us.user_id = k.user_id
    @UJOIN@
    LEFT JOIN agg ON agg.user_id = k.user_id AND agg.ident = k.ident
)
SELECT i.user_id AS user_id,
       i.ident AS user_secret_id,
       i.label AS label,
       COALESCE(i.deleted, false)::boolean AS deleted,
       COALESCE(i.disabled, false)::boolean AS disabled,
       COALESCE(i.email, '')::text AS email,
       i.first_sample AS first_sample,
       COALESCE(i.ords, '{}')::int[] AS ords,
       COALESCE(i.samples, '{}')::bigint[] AS samples,
       COALESCE(i.five_n, '{}')::bigint[] AS five_n,
       COALESCE(i.five_max, '{}')::int[] AS five_max,
       COALESCE(i.seven_n, '{}')::bigint[] AS seven_n,
       COALESCE(i.seven_max, '{}')::int[] AS seven_max,
       sc.history_start,
       sc.outside_calendar_samples,
       sc.truncated
FROM scope sc
LEFT JOIN idents i ON true
ORDER BY i.user_id, i.ident
$t$);

-- Codex: everything after the per-bucket window aggregates cwo (the oracle's cwt onward).
INSERT INTO m0.tpl VALUES ('codex_tail', $t$
,
cwt AS (
    SELECT o.user_id, o.ident, o.wid, o.slot, o.w, o.ord, o.samples, o.reported, o.max_used, o.approx,
           (sum(o.samples) OVER (PARTITION BY o.user_id, o.ident, o.wid, o.slot, o.w))::bigint AS total
    FROM cwo o
),
cwr AS (
    SELECT t.user_id, t.ident, t.wid, t.slot, t.w, t.ord, t.samples, t.reported, t.max_used, t.approx, t.total,
           dense_rank() OVER (PARTITION BY t.user_id, t.ident
                              ORDER BY t.total DESC, t.wid COLLATE "C", t.slot COLLATE "C", t.w NULLS LAST) AS rnk
    FROM cwt t
),
cwm AS (
    SELECT r.user_id, r.ident, r.wid, r.slot, r.w, r.ord, r.samples, r.reported, r.max_used, r.approx, r.total, r.rnk,
           (max(r.rnk) OVER (PARTITION BY r.user_id, r.ident))::bigint AS window_total
    FROM cwr r
),
windows AS (
    SELECT m.user_id, m.ident, m.wid, m.slot, m.w, m.rnk, m.window_total,
           array_agg(m.ord ORDER BY m.ord) AS ords,
           array_agg(m.samples ORDER BY m.ord) AS samples,
           array_agg(m.reported ORDER BY m.ord) AS reported,
           array_agg(m.max_used ORDER BY m.ord) AS max_used,
           array_agg(m.approx ORDER BY m.ord) AS approx
    FROM cwm m
    WHERE m.rnk <= 8
    GROUP BY m.user_id, m.ident, m.wid, m.slot, m.w, m.rnk, m.window_total
),
idents AS (
    SELECT k.user_id, k.ident, k.first_sample,
           @EMAIL@ AS email,
           (a.id IS NULL) AS deleted,
           COALESCE(al.aliases, '{}')::text[] AS aliases,
           COALESCE(al.alias_disabled, '{}')::boolean[] AS alias_disabled
    FROM sel k
    LEFT JOIN codex_provider_account a ON a.id = k.ident AND a.user_id = k.user_id
    @UJOIN@
    LEFT JOIN LATERAL (
        SELECT array_agg(us.label ORDER BY us.is_default DESC, lower(us.label), us.id) AS aliases,
               array_agg(us.disabled_at IS NOT NULL ORDER BY us.is_default DESC, lower(us.label), us.id) AS alias_disabled
        FROM codex_credential_state s
        JOIN user_secrets us ON us.id = s.user_secret_id AND us.user_id = s.user_id
        WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident AND s.status = 'linked'
    ) al ON true
),
idw AS (
    SELECT i.user_id, i.ident, i.first_sample, i.deleted, i.aliases, i.alias_disabled, i.email,
           w.wid, w.slot, w.w, w.rnk, w.window_total,
           w.ords, w.samples, w.reported, w.max_used, w.approx
    FROM idents i
    LEFT JOIN windows w ON w.user_id = i.user_id AND w.ident = i.ident
)
SELECT i.user_id AS user_id,
       i.ident AS provider_account_id,
       COALESCE(i.deleted, false)::boolean AS deleted,
       COALESCE(i.aliases, '{}')::text[] AS aliases,
       COALESCE(i.alias_disabled, '{}')::boolean[] AS alias_disabled,
       COALESCE(i.email, '')::text AS email,
       i.first_sample AS first_sample,
       i.wid AS window_id,
       i.slot AS window_slot,
       i.w AS window_seconds,
       i.rnk AS window_rank,
       i.window_total AS window_total,
       COALESCE(i.ords, '{}')::int[] AS ords,
       COALESCE(i.samples, '{}')::bigint[] AS samples,
       COALESCE(i.reported, '{}')::bigint[] AS reported,
       COALESCE(i.max_used, '{}')::float8[] AS max_used,
       COALESCE(i.approx, '{}')::boolean[] AS approx,
       sc.history_start,
       sc.outside_calendar_samples,
       sc.truncated
FROM scope sc
LEFT JOIN idw i ON true
ORDER BY i.user_id, i.ident, i.rnk NULLS LAST
$t$);

-- The tier-set aggregation of Claude: per kept pair the partial aggregates of every segment (rollup rows for tier
-- segments, the oracle's own expressions over raw rows for raw segments), summed per (pair, ord).
-- @WIDTHS@ = the tier widths in seconds, @RU@ = one UNION ALL-terminated SELECT per tier.
INSERT INTO m0.tpl VALUES ('claude_mid_rollup', $t$
,
seg AS MATERIALIZED (SELECT * FROM m0.segments(p_from, p_now, p_starts, p_ends, ARRAY[@WIDTHS@]::int[])),
parts AS (
    SELECT k.user_id, k.ident, a.ord, a.samples, a.five_n, a.five_max, a.seven_n, a.seven_max
    FROM sel k
    CROSS JOIN LATERAL (
        @RU@
        SELECT sg.ord,
               count(*) AS samples,
               count(s.five_hour_pct) AS five_n,
               COALESCE(max(s.five_hour_pct), 0)::int AS five_max,
               count(s.seven_day_pct) AS seven_n,
               COALESCE(max(s.seven_day_pct), 0)::int AS seven_max
        FROM seg sg
        JOIN anthropic_usage_samples s ON s.user_id = k.user_id AND s.user_secret_id = k.ident
             AND s.bucket_start >= sg.seg_start AND s.bucket_start < sg.seg_end
        WHERE sg.tier_secs = 0
        GROUP BY sg.ord
    ) a
),
agg AS (
    SELECT p.user_id, p.ident,
           array_agg(p.ord ORDER BY p.ord) AS ords,
           array_agg(p.samples ORDER BY p.ord) AS samples,
           array_agg(p.five_n ORDER BY p.ord) AS five_n,
           array_agg(p.five_max ORDER BY p.ord) AS five_max,
           array_agg(p.seven_n ORDER BY p.ord) AS seven_n,
           array_agg(p.seven_max ORDER BY p.ord) AS seven_max
    FROM (SELECT x.user_id, x.ident, x.ord,
                 sum(x.samples)::bigint AS samples, sum(x.five_n)::bigint AS five_n, max(x.five_max)::int AS five_max,
                 sum(x.seven_n)::bigint AS seven_n, max(x.seven_max)::int AS seven_max
          FROM parts x
          GROUP BY x.user_id, x.ident, x.ord) p
    GROUP BY p.user_id, p.ident
)
$t$);

-- The tier-set aggregation of Codex (replaces the oracle's cw and cwo): raw segments through the oracle's own cw
-- expressions, tier segments from the rollup rows, then the composed per-bucket values cwo.
-- @RU@ = the rollup SELECTs joined with UNION ALL (no trailing UNION ALL).
INSERT INTO m0.tpl VALUES ('codex_mid_rollup', $t$
,
seg AS MATERIALIZED (SELECT * FROM m0.segments(p_from, p_now, p_starts, p_ends, ARRAY[@WIDTHS@]::int[])),
cwraw AS (
    SELECT c.user_id, c.ident, c.wid, c.slot, c.w, c.ord,
           count(*) AS samples,
           count(c.p) AS reported,
           max(c.p) AS max_used,
           bool_or(c.rd) AS approx
    FROM (
        SELECT k.user_id, k.ident, s.ord,
               (b.v ->> 'id')::text AS wid,
               win.slot,
               (win.j ->> 'w')::numeric::bigint AS w,
               (win.j ->> 'p')::numeric AS p,
               COALESCE((win.j ->> 'rd')::boolean, false) AS rd
        FROM sel k
        CROSS JOIN LATERAL (
            SELECT s.buckets, sg.ord
            FROM seg sg
            JOIN codex_usage_samples s ON s.user_id = k.user_id AND s.provider_account_id = k.ident
                 AND s.bucket_start >= sg.seg_start AND s.bucket_start < sg.seg_end
            WHERE sg.tier_secs = 0
            -- Deliberate pull-up fence, as in the oracle.
            OFFSET 0
        ) s
        CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
        CROSS JOIN LATERAL (
            SELECT 'primary'::text AS slot, b.v -> 's1' AS j
            UNION ALL
            SELECT 'secondary'::text AS slot, b.v -> 's2' AS j
        ) win
        WHERE jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
    ) c
    GROUP BY c.user_id, c.ident, c.wid, c.slot, c.w, c.ord
),
cwparts AS (
    SELECT * FROM cwraw
    UNION ALL
    @RU@
),
cwo AS (
    SELECT p.user_id, p.ident, p.wid, p.slot, p.w, p.ord,
           sum(p.samples)::bigint AS samples,
           sum(p.reported)::bigint AS reported,
           COALESCE(max(p.max_used), 0)::float8 AS max_used,
           COALESCE(bool_or(p.approx), false) AS approx
    FROM cwparts p
    GROUP BY p.user_id, p.ident, p.wid, p.slot, p.w, p.ord
)
$t$);

-- Lever 1: the oracle's cw and cwo with the aggregation pushed inside the per-pair LATERAL, so the outer plan sees
-- one row per (pair, window, ord) instead of one per window occurrence.
INSERT INTO m0.tpl VALUES ('codex_mid_lever1', $t$
,
cwo AS (
    SELECT k.user_id, k.ident, a.wid, a.slot, a.w, a.ord, a.samples, a.reported, a.max_used, a.approx
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT c.wid, c.slot, c.w, c.ord,
               count(*) AS samples,
               count(c.p) AS reported,
               COALESCE(max(c.p), 0)::float8 AS max_used,
               COALESCE(bool_or(c.rd), false) AS approx
        FROM (
            SELECT s.ord,
                   (b.v ->> 'id')::text AS wid,
                   win.slot,
                   (win.j ->> 'w')::numeric::bigint AS w,
                   (win.j ->> 'p')::numeric AS p,
                   COALESCE((win.j ->> 'rd')::boolean, false) AS rd
            FROM (
                SELECT s.buckets, w.ord
                FROM codex_usage_samples s
                CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, p_starts) AS ord) w
                WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident
                  AND s.bucket_start >= p_from
                  AND s.bucket_start < p_now
                  AND s.bucket_start < (p_ends)[w.ord]
                -- Deliberate pull-up fence, as in the oracle.
                OFFSET 0
            ) s
            CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
            CROSS JOIN LATERAL (
                SELECT 'primary'::text AS slot, b.v -> 's1' AS j
                UNION ALL
                SELECT 'secondary'::text AS slot, b.v -> 's2' AS j
            ) win
            WHERE jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
        ) c
        GROUP BY c.wid, c.slot, c.w, c.ord
    ) a
)
$t$);

-- ---- generator ---------------------------------------------------------------------------------------------------
-- m0.gen_fn(name, scope, provider, mid_template, widths, ru) creates the SQL function m0.<name>_<scope>_<provider>
-- from head + mid + tail with the oracle's argument list and result columns.
CREATE OR REPLACE FUNCTION m0.gen_fn(p_name text, p_scope text, p_prov text, p_mid text, p_widths text, p_ru text)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    v_body text;
    v_args text;
    v_cols text;
BEGIN
    v_body := (SELECT body FROM m0.tpl WHERE name = 'head')
           || (SELECT body FROM m0.tpl WHERE name = p_mid)
           || (SELECT body FROM m0.tpl WHERE name = p_prov || '_tail');
    v_body := replace(replace(v_body, '@T@', CASE p_prov WHEN 'claude' THEN 'anthropic_usage_samples' ELSE 'codex_usage_samples' END),
                      '@I@', CASE p_prov WHEN 'claude' THEN 'user_secret_id' ELSE 'provider_account_id' END);
    v_body := replace(replace(v_body, '@OW1@', CASE p_scope WHEN 'owner' THEN 'WHERE s.user_id = p_user' ELSE '' END),
                      '@OW2@', CASE p_scope WHEN 'owner' THEN 'AND s.user_id = p_user' ELSE '' END);
    v_body := replace(replace(v_body, '@EMAIL@', CASE p_scope WHEN 'owner' THEN '''''::text' ELSE 'COALESCE(u.email, '''')::text' END),
                      '@UJOIN@', CASE p_scope WHEN 'owner' THEN '' ELSE 'LEFT JOIN users u ON u.id = k.user_id' END);
    v_body := replace(replace(v_body, '@WIDTHS@', COALESCE(p_widths, '')), '@RU@', COALESCE(p_ru, ''));
    v_args := CASE p_scope WHEN 'owner' THEN 'p_user uuid, ' ELSE '' END
              || 'p_now timestamptz, p_from timestamptz, p_outside timestamptz, p_starts timestamptz[], p_ends timestamptz[]';
    v_cols := CASE p_prov WHEN 'claude'
        THEN 'user_id uuid, user_secret_id uuid, label text, deleted boolean, disabled boolean, email text, first_sample timestamptz, ords int[], samples bigint[], five_n bigint[], five_max int[], seven_n bigint[], seven_max int[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
        ELSE 'user_id uuid, provider_account_id uuid, deleted boolean, aliases text[], alias_disabled boolean[], email text, first_sample timestamptz, window_id text, window_slot text, window_seconds bigint, window_rank bigint, window_total bigint, ords int[], samples bigint[], reported bigint[], max_used float8[], approx boolean[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
        END;
    EXECUTE format('CREATE OR REPLACE FUNCTION m0.%I(%s) RETURNS TABLE (%s) LANGUAGE sql STABLE AS %L',
                   p_name || '_' || p_scope || '_' || p_prov, v_args, v_cols, v_body);
END
$$;

-- m0.assert_ready(): raises unless the rollup state has exactly the two provider rows and both are ready=true,
-- poisoned=false. Called by the validation scripts before and after every compare, so a compare that ran the oracle
-- fallback (state not ready) cannot be mistaken for a rollup run. plpgsql: m0r.state exists only while a tier set is
-- installed.
CREATE OR REPLACE FUNCTION m0.assert_ready() RETURNS void LANGUAGE plpgsql STABLE AS $$
DECLARE
    v_n int; v_bad text;
BEGIN
    SELECT count(*), string_agg(st.provider || ': ready=' || st.ready || ' poisoned=' || st.poisoned, ', ') FILTER (WHERE NOT st.ready OR st.poisoned)
      INTO v_n, v_bad FROM m0r.state st;
    IF v_n <> 2 OR v_bad IS NOT NULL THEN
        RAISE EXCEPTION 'm0.assert_ready: the rollup is not ready for both providers (% state rows; %)', v_n, COALESCE(v_bad, 'none flagged');
    END IF;
END
$$;

-- m0.gen_wrapper(name, core_name, scope, provider, state_provider): m0.<name>_<scope>_<provider> reads the
-- provider's rollup state; ready -> the core statement, otherwise the oracle, exactly, EXCEPT under the GUC
-- m0.require_ready = on (strict mode, set by compare.sql and the timing scripts), where not ready is an error. (The
-- route reads state and data in one snapshot; the compare harness's REPEATABLE READ transaction does too.)
CREATE OR REPLACE FUNCTION m0.gen_wrapper(p_name text, p_scope text, p_prov text) RETURNS void LANGUAGE plpgsql AS $wrap$
DECLARE
    v_args text := CASE p_scope WHEN 'owner' THEN 'p_user uuid, ' ELSE '' END
                   || 'p_now timestamptz, p_from timestamptz, p_outside timestamptz, p_starts timestamptz[], p_ends timestamptz[]';
    v_call text := CASE p_scope WHEN 'owner' THEN 'p_user, ' ELSE '' END || 'p_now, p_from, p_outside, p_starts, p_ends';
    v_cols text;
BEGIN
    v_cols := CASE p_prov WHEN 'claude'
        THEN 'user_id uuid, user_secret_id uuid, label text, deleted boolean, disabled boolean, email text, first_sample timestamptz, ords int[], samples bigint[], five_n bigint[], five_max int[], seven_n bigint[], seven_max int[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
        ELSE 'user_id uuid, provider_account_id uuid, deleted boolean, aliases text[], alias_disabled boolean[], email text, first_sample timestamptz, window_id text, window_slot text, window_seconds bigint, window_rank bigint, window_total bigint, ords int[], samples bigint[], reported bigint[], max_used float8[], approx boolean[], history_start timestamptz, outside_calendar_samples bigint, truncated boolean'
        END;
    EXECUTE format($f$CREATE OR REPLACE FUNCTION m0.%1$I(%2$s) RETURNS TABLE (%3$s) LANGUAGE plpgsql STABLE AS $b$
BEGIN
    IF (SELECT st.ready FROM m0r.state st WHERE st.provider = %4$L) IS TRUE THEN
        RETURN QUERY SELECT * FROM m0.%5$I(%6$s);
    ELSIF COALESCE(current_setting('m0.require_ready', true), 'off') IN ('on', 'true', '1', 'yes') THEN
        -- strict mode (every compare and timing run): a rollup that is not ready is an error, never a silent oracle run
        RAISE EXCEPTION USING ERRCODE = 'object_not_in_prerequisite_state',
            MESSAGE = 'm0.require_ready is on and the %4$s rollup is not ready: refusing the oracle fallback';
    ELSE
        RETURN QUERY SELECT * FROM m0.%7$I(%6$s);
    END IF;
END
$b$$f$, p_name || '_' || p_scope || '_' || p_prov, v_args, v_cols,
        CASE p_prov WHEN 'claude' THEN 'anthropic' ELSE 'codex' END,
        p_name || '_core_' || p_scope || '_' || p_prov, v_call,
        'oracle_' || p_scope || '_' || p_prov);
END
$wrap$;
