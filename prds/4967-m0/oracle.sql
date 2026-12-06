-- Issue #4967 M1 prototype: the four raw provider-headroom statements, the ORACLE the candidate read
-- designs are compared with. Non-normative prototype artifact.
--
-- Source: the sqlc-generated api/internal/store/analytics_capacity.sql.go at base SHA 6029060da, the SQL
-- text of the constants analyticsOwnerAnthropicHeadroom, analyticsAllAnthropicHeadroom,
-- analyticsOwnerCodexHeadroom and analyticsAllCodexHeadroom, copied VERBATIM (including the leading
-- "-- name:" line and every comment). Only the PREPARE line and the trailing semicolon are added. The
-- statements are listed here in this order: owner Claude, all-users Claude, owner Codex, all-users Codex. (The
-- generated Go file lists the constants alphabetically: all Claude, all Codex, owner Claude, owner Codex; each
-- statement here is copied from its own constant.)
--
-- Parameter order (see the generated *Params structs):
--   owner: $1 user_id uuid, $2 now, $3 from, $4 outside_before, $5 bucket_starts[], $6 bucket_ends[]
--   all:   $1 now, $2 from, $3 outside_before, $4 bucket_starts[], $5 bucket_ends[]
-- every instant a timestamptz. outside_before is -infinity for the day windows and `from` for window=all
-- (hevOutsideBefore). Prepared statements live in one session: load this file in the same psql session
-- that runs them (compare.sql does). The route runs them under ForceCustomPlans; use
-- SET plan_cache_mode = force_custom_plan before EXECUTE to match.
--
-- Result columns (same for owner and all): Claude
--   user_id, user_secret_id, label, deleted, disabled, email, first_sample, ords, samples, five_n, five_max,
--   seven_n, seven_max, history_start, outside_calendar_samples, truncated
-- ordered by user_id, user_secret_id; Codex
--   user_id, provider_account_id, deleted, aliases, alias_disabled, email, first_sample, window_id,
--   window_slot, window_seconds, window_rank, window_total, ords, samples, reported, max_used, approx,
--   history_start, outside_calendar_samples, truncated
-- ordered by user_id, provider_account_id, window_rank NULLS LAST.

-- AnalyticsOwnerAnthropicHeadroom: $1 user_id uuid, $2 now, $3 from, $4 outside_before, $5 bucket_starts, $6 bucket_ends
PREPARE m0_oracle_owner_claude (uuid, timestamptz, timestamptz, timestamptz, timestamptz[], timestamptz[]) AS
-- name: AnalyticsOwnerAnthropicHeadroom :many
WITH RECURSIVE
pairs AS (
    (SELECT s.user_id, s.user_secret_id AS ident
     FROM anthropic_usage_samples s
     WHERE s.user_id = $1::uuid  -- owner-only
     ORDER BY s.user_id, s.user_secret_id
     LIMIT 1)
    UNION ALL
    SELECT n.user_id, n.ident
    FROM pairs p
    CROSS JOIN LATERAL (
        SELECT s.user_id, s.user_secret_id AS ident
        FROM anthropic_usage_samples s
        WHERE (s.user_id, s.user_secret_id) > (p.user_id, p.ident)
          AND s.user_id = $1::uuid  -- owner-only
        ORDER BY s.user_id, s.user_secret_id
        LIMIT 1
    ) n
),
pf AS (
    SELECT p.user_id, p.ident,
           (SELECT s.bucket_start
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start < $2::timestamptz
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start >= $3::timestamptz
              AND s.bucket_start < $2::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start < LEAST($4::timestamptz, $2::timestamptz)) AS outside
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
),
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
        SELECT w.ord,
               count(*) AS samples,
               count(s.five_hour_pct) AS five_n,
               COALESCE(max(s.five_hour_pct), 0)::int AS five_max,
               count(s.seven_day_pct) AS seven_n,
               COALESCE(max(s.seven_day_pct), 0)::int AS seven_max
        FROM anthropic_usage_samples s
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, $5::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident
          AND s.bucket_start >= $3::timestamptz
          AND s.bucket_start < $2::timestamptz
          AND s.bucket_start < ($6::timestamptz[])[w.ord]
        GROUP BY w.ord
    ) a
    GROUP BY k.user_id, k.ident
),
idents AS (
    SELECT k.user_id, k.ident, k.first_sample,
           us.label AS label,
           (us.id IS NULL) AS deleted,
           (us.disabled_at IS NOT NULL) AS disabled,
           ''::text AS email,  -- owner-only
           COALESCE(agg.ords, '{}')::int[] AS ords,
           COALESCE(agg.samples, '{}')::bigint[] AS samples,
           COALESCE(agg.five_n, '{}')::bigint[] AS five_n,
           COALESCE(agg.five_max, '{}')::int[] AS five_max,
           COALESCE(agg.seven_n, '{}')::bigint[] AS seven_n,
           COALESCE(agg.seven_max, '{}')::int[] AS seven_max
    FROM sel k
    LEFT JOIN user_secrets us ON us.id = k.ident AND us.user_id = k.user_id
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
;

-- AnalyticsAllAnthropicHeadroom: $1 now, $2 from, $3 outside_before, $4 bucket_starts, $5 bucket_ends
PREPARE m0_oracle_all_claude (timestamptz, timestamptz, timestamptz, timestamptz[], timestamptz[]) AS
-- name: AnalyticsAllAnthropicHeadroom :many
WITH RECURSIVE
pairs AS (
    (SELECT s.user_id, s.user_secret_id AS ident
     FROM anthropic_usage_samples s
     ORDER BY s.user_id, s.user_secret_id
     LIMIT 1)
    UNION ALL
    SELECT n.user_id, n.ident
    FROM pairs p
    CROSS JOIN LATERAL (
        SELECT s.user_id, s.user_secret_id AS ident
        FROM anthropic_usage_samples s
        WHERE (s.user_id, s.user_secret_id) > (p.user_id, p.ident)
        ORDER BY s.user_id, s.user_secret_id
        LIMIT 1
    ) n
),
pf AS (
    SELECT p.user_id, p.ident,
           (SELECT s.bucket_start
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start < $1::timestamptz
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start >= $2::timestamptz
              AND s.bucket_start < $1::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start < LEAST($3::timestamptz, $1::timestamptz)) AS outside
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
),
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
        SELECT w.ord,
               count(*) AS samples,
               count(s.five_hour_pct) AS five_n,
               COALESCE(max(s.five_hour_pct), 0)::int AS five_max,
               count(s.seven_day_pct) AS seven_n,
               COALESCE(max(s.seven_day_pct), 0)::int AS seven_max
        FROM anthropic_usage_samples s
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, $4::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident
          AND s.bucket_start >= $2::timestamptz
          AND s.bucket_start < $1::timestamptz
          AND s.bucket_start < ($5::timestamptz[])[w.ord]
        GROUP BY w.ord
    ) a
    GROUP BY k.user_id, k.ident
),
idents AS (
    SELECT k.user_id, k.ident, k.first_sample,
           us.label AS label,
           (us.id IS NULL) AS deleted,
           (us.disabled_at IS NOT NULL) AS disabled,
           COALESCE(u.email, '')::text AS email,  -- all-only
           COALESCE(agg.ords, '{}')::int[] AS ords,
           COALESCE(agg.samples, '{}')::bigint[] AS samples,
           COALESCE(agg.five_n, '{}')::bigint[] AS five_n,
           COALESCE(agg.five_max, '{}')::int[] AS five_max,
           COALESCE(agg.seven_n, '{}')::bigint[] AS seven_n,
           COALESCE(agg.seven_max, '{}')::int[] AS seven_max
    FROM sel k
    LEFT JOIN user_secrets us ON us.id = k.ident AND us.user_id = k.user_id
    LEFT JOIN users u ON u.id = k.user_id  -- all-only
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
;

-- AnalyticsOwnerCodexHeadroom: $1 user_id uuid, $2 now, $3 from, $4 outside_before, $5 bucket_starts, $6 bucket_ends
PREPARE m0_oracle_owner_codex (uuid, timestamptz, timestamptz, timestamptz, timestamptz[], timestamptz[]) AS
-- name: AnalyticsOwnerCodexHeadroom :many
WITH RECURSIVE
pairs AS (
    (SELECT s.user_id, s.provider_account_id AS ident
     FROM codex_usage_samples s
     WHERE s.user_id = $1::uuid  -- owner-only
     ORDER BY s.user_id, s.provider_account_id
     LIMIT 1)
    UNION ALL
    SELECT n.user_id, n.ident
    FROM pairs p
    CROSS JOIN LATERAL (
        SELECT s.user_id, s.provider_account_id AS ident
        FROM codex_usage_samples s
        WHERE (s.user_id, s.provider_account_id) > (p.user_id, p.ident)
          AND s.user_id = $1::uuid  -- owner-only
        ORDER BY s.user_id, s.provider_account_id
        LIMIT 1
    ) n
),
pf AS (
    SELECT p.user_id, p.ident,
           (SELECT s.bucket_start
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start < $2::timestamptz
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start >= $3::timestamptz
              AND s.bucket_start < $2::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start < LEAST($4::timestamptz, $2::timestamptz)) AS outside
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
),
cw AS (
    SELECT k.user_id, k.ident, s.ord,
           (b.v ->> 'id')::text AS wid,
           win.slot,
           (win.j ->> 'w')::numeric::bigint AS w,
           (win.j ->> 'p')::numeric AS p,
           COALESCE((win.j ->> 'rd')::boolean, false) AS rd
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT s.buckets, w.ord
        FROM codex_usage_samples s
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, $5::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident
          AND s.bucket_start >= $3::timestamptz
          AND s.bucket_start < $2::timestamptz
          AND s.bucket_start < ($6::timestamptz[])[w.ord]
        -- Deliberate pull-up fence, not redundant: OFFSET 0 keeps this per-pair read a subquery, a
        -- LATERAL range read of the primary key under the kept pair, and keeps owner reads on that key
        -- (plan guard analytics_capacity_headroom_plan_livedb_test.go). It sorts nothing: the per-bucket
        -- aggregates below do not depend on the order of the rows read.
        OFFSET 0
    ) s
    CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
    CROSS JOIN LATERAL (
        SELECT 'primary'::text AS slot, b.v -> 's1' AS j
        UNION ALL
        SELECT 'secondary'::text AS slot, b.v -> 's2' AS j
    ) win
    WHERE jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
),
cwo AS (
    SELECT c.user_id, c.ident, c.wid, c.slot, c.w, c.ord,
           count(*) AS samples,
           count(c.p) AS reported,
           COALESCE(max(c.p), 0)::float8 AS max_used,
           COALESCE(bool_or(c.rd), false) AS approx
    FROM cw c
    GROUP BY c.user_id, c.ident, c.wid, c.slot, c.w, c.ord
),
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
           ''::text AS email,  -- owner-only
           (a.id IS NULL) AS deleted,
           COALESCE(al.aliases, '{}')::text[] AS aliases,
           COALESCE(al.alias_disabled, '{}')::boolean[] AS alias_disabled
    FROM sel k
    LEFT JOIN codex_provider_account a ON a.id = k.ident AND a.user_id = k.user_id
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
;

-- AnalyticsAllCodexHeadroom: $1 now, $2 from, $3 outside_before, $4 bucket_starts, $5 bucket_ends
PREPARE m0_oracle_all_codex (timestamptz, timestamptz, timestamptz, timestamptz[], timestamptz[]) AS
-- name: AnalyticsAllCodexHeadroom :many
WITH RECURSIVE
pairs AS (
    (SELECT s.user_id, s.provider_account_id AS ident
     FROM codex_usage_samples s
     ORDER BY s.user_id, s.provider_account_id
     LIMIT 1)
    UNION ALL
    SELECT n.user_id, n.ident
    FROM pairs p
    CROSS JOIN LATERAL (
        SELECT s.user_id, s.provider_account_id AS ident
        FROM codex_usage_samples s
        WHERE (s.user_id, s.provider_account_id) > (p.user_id, p.ident)
        ORDER BY s.user_id, s.provider_account_id
        LIMIT 1
    ) n
),
pf AS (
    SELECT p.user_id, p.ident,
           (SELECT s.bucket_start
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start < $1::timestamptz
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start >= $2::timestamptz
              AND s.bucket_start < $1::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start < LEAST($3::timestamptz, $1::timestamptz)) AS outside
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
),
cw AS (
    SELECT k.user_id, k.ident, s.ord,
           (b.v ->> 'id')::text AS wid,
           win.slot,
           (win.j ->> 'w')::numeric::bigint AS w,
           (win.j ->> 'p')::numeric AS p,
           COALESCE((win.j ->> 'rd')::boolean, false) AS rd
    FROM sel k
    CROSS JOIN LATERAL (
        SELECT s.buckets, w.ord
        FROM codex_usage_samples s
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, $4::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident
          AND s.bucket_start >= $2::timestamptz
          AND s.bucket_start < $1::timestamptz
          AND s.bucket_start < ($5::timestamptz[])[w.ord]
        -- Deliberate pull-up fence, not redundant: OFFSET 0 keeps this per-pair read a subquery, a
        -- LATERAL range read of the primary key under the kept pair, and keeps owner reads on that key
        -- (plan guard analytics_capacity_headroom_plan_livedb_test.go). It sorts nothing: the per-bucket
        -- aggregates below do not depend on the order of the rows read.
        OFFSET 0
    ) s
    CROSS JOIN LATERAL jsonb_array_elements(s.buckets) AS b(v)
    CROSS JOIN LATERAL (
        SELECT 'primary'::text AS slot, b.v -> 's1' AS j
        UNION ALL
        SELECT 'secondary'::text AS slot, b.v -> 's2' AS j
    ) win
    WHERE jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
),
cwo AS (
    SELECT c.user_id, c.ident, c.wid, c.slot, c.w, c.ord,
           count(*) AS samples,
           count(c.p) AS reported,
           COALESCE(max(c.p), 0)::float8 AS max_used,
           COALESCE(bool_or(c.rd), false) AS approx
    FROM cw c
    GROUP BY c.user_id, c.ident, c.wid, c.slot, c.w, c.ord
),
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
           COALESCE(u.email, '')::text AS email,  -- all-only
           (a.id IS NULL) AS deleted,
           COALESCE(al.aliases, '{}')::text[] AS aliases,
           COALESCE(al.alias_disabled, '{}')::boolean[] AS alias_disabled
    FROM sel k
    LEFT JOIN codex_provider_account a ON a.id = k.ident AND a.user_id = k.user_id
    LEFT JOIN users u ON u.id = k.user_id  -- all-only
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
;
