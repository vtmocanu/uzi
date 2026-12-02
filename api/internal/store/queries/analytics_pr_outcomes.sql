-- name: AnalyticsOwnerPROutcomes :one
-- Issue #4892: PR merge and close history for the Spend, Quality and Flow documents, one jsonb value
-- read from pr_history_heads and pr_history_events (PRD #4691): per bucket, the first merges and
-- the closes with their time sources, the observation-only bootstraps that are excluded, the
-- first observation time and the number of days with at least one merge. The owner and all-scope
-- statements are kept textually identical except the scope lines, each tagged with a trailing
-- marker comment (a Go test drops them and fails on any other drift). Every range comes from the
-- parameters (half-open: start <= ts < end); there is no calendar arithmetic and no clock read
-- here, and the only zone conversion is the UTC rendering of the history start.
--
-- Population: a PR is (repo_id, mr_iid). It is in scope when a run of the scope that passes the
-- repo, harness and kind filters references it; the owner statement also needs the PR's repo
-- connection to belong to the scoped user (4691 records connection-owner observations only). PRs
-- are deduplicated before any event is read; the window filters events, not runs.
--
-- Event time: the provider time when the source is provider, else the observation time. A first
-- merge counts once, ever (unique index). A close counts at most once per PR per bucket, with the
-- time source of the earliest close of that bucket. An observation-only bootstrap (first seen in
-- that state, no provider time) is counted apart and never as a merge or a close.
--
-- Run end to merge: for each counted first merge, re is the latest finished_at of the scope's
-- delivery runs on that PR (the same sr rows that define the PR set, so the same scope, repo,
-- harness and kind filters) that finished at or before the merge's event time. A merge with no
-- such run is counted as no_run_end. The run_end document member reports the measured and
-- unmeasured counts, the p50 and p90 of the seconds from run end to merge (each its own
-- percentile over the same values, null when nothing is measured) and the measured merges split
-- by the merge's time source. re reads the sr rows already materialized for the PR set, so the
-- runs table is still read once. The run end is a running maximum over the PR's run ends and its
-- merge, ordered by time with run ends before the merge on a tie, so there is no join to sr that a
-- generic plan could turn into a per-merge rescan; the merge filter is applied after the maximum,
-- so a merge without an eligible run end stays no_run_end.
--
-- with_run_end: only Quality and Flow read run_end. Spend passes false, which gates both branches
-- of re (the run rows and the merges), so the window sort over every delivery run with a PR never
-- runs and the run_end document member is the empty aggregate (measured 0, no_run_end 0, both
-- percentiles null), which the caller does not read. The buckets, history_start and merge_days do
-- not depend on it.
--
-- Window prefilter: it lives only inside ev, never on hd (hd also carries the PRs whose heads are
-- older than the window, so the first observation time stays the minimum over the whole scope).
-- An event is counted at its event time, which is at or before its own observation time (the
-- table CHECK on provider_at), and an event is never observed after its head's watermark (the
-- writer stamps the head with the newest observation). So an event inside the window implies its
-- observation time and its head's watermark are both at or after the window start, and probing
-- only those heads, with only those events, drops nothing that would be counted.
WITH
bk AS (
    SELECT t.ord::int AS idx, t.s AS b_start, t.e AS b_end
    FROM ROWS FROM (unnest(@bucket_starts::timestamptz[]), unnest(@bucket_ends::timestamptz[])) WITH ORDINALITY AS t(s, e, ord)
),
sr AS MATERIALIZED (
    SELECT r.repo_id, r.mr_iid, r.finished_at
    FROM runs r
    JOIN repos rp ON rp.id = r.repo_id
    JOIN forge_connections fc ON fc.id = rp.connection_id AND fc.user_id = @user_id::uuid  -- owner-only
    WHERE r.mr_iid IS NOT NULL
      AND r.user_id = @user_id::uuid  -- owner-only
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[]) AND r.kind = ANY(@delivery_kinds::text[])
),
prs AS MATERIALIZED (
    SELECT DISTINCT s.repo_id, s.mr_iid FROM sr s
),
hd AS MATERIALIZED (
    SELECT p.repo_id, p.mr_iid, h.created_at, h.observed_at
    FROM prs p JOIN pr_history_heads h USING (repo_id, mr_iid)
),
ev AS MATERIALIZED (
    SELECT w.repo_id, w.mr_iid, w.id, w.first_merge, w.to_state, w.time_source, w.ev_at, w.obs_bootstrap,
           CASE WHEN w.wb >= 1 AND w.ev_at < (@bucket_ends::timestamptz[])[w.wb] THEN w.wb END AS bidx
    FROM (
        SELECT q.repo_id, q.mr_iid, q.id, q.first_merge, q.to_state, q.time_source, q.ev_at, q.obs_bootstrap,
               width_bucket(q.ev_at, @bucket_starts::timestamptz[]) AS wb
        FROM (
            SELECT p.repo_id, p.mr_iid, e.id, e.first_merge, e.to_state, e.time_source,
                   CASE WHEN e.time_source = 'provider' THEN e.provider_at ELSE e.observed_at END AS ev_at,
                   (e.bootstrap AND e.time_source = 'observation_fallback') AS obs_bootstrap
            FROM hd p
            JOIN LATERAL (
                SELECT x.id, x.first_merge, x.to_state, x.time_source, x.provider_at, x.observed_at, x.bootstrap
                FROM pr_history_events x
                WHERE x.repo_id = p.repo_id AND x.mr_iid = p.mr_iid
                  AND x.observed_at >= sqlc.arg('from')::timestamptz
                  AND (x.first_merge OR x.to_state = 'closed')
                OFFSET 0
            ) e ON true
            WHERE p.observed_at >= sqlc.arg('from')::timestamptz
        ) q
    ) w
),
mg AS MATERIALIZED (
    SELECT v.repo_id, v.mr_iid, v.ev_at, v.time_source, v.bidx
    FROM ev v
    WHERE v.first_merge AND NOT v.obs_bootstrap AND v.bidx IS NOT NULL
),
re AS MATERIALIZED (
    SELECT u.repo_id, u.mr_iid, u.ev_at, u.time_source, u.run_end
    FROM (
        SELECT x.repo_id, x.mr_iid, x.t AS ev_at, x.time_source, x.is_merge,
               max(x.finished_at) OVER (PARTITION BY x.repo_id, x.mr_iid ORDER BY x.t, x.ord
                                        ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS run_end
        FROM (
            SELECT s.repo_id, s.mr_iid, s.finished_at AS t, s.finished_at, NULL::text AS time_source, false AS is_merge, 0 AS ord
            FROM sr s WHERE s.finished_at IS NOT NULL AND @with_run_end::boolean
            UNION ALL
            SELECT m.repo_id, m.mr_iid, m.ev_at, NULL::timestamptz, m.time_source, true, 1
            FROM mg m WHERE @with_run_end::boolean
        ) x
    ) u
    WHERE u.is_merge
),
cl AS MATERIALIZED (
    SELECT DISTINCT ON (v.repo_id, v.mr_iid, v.bidx) v.repo_id, v.mr_iid, v.bidx, v.ev_at, v.time_source
    FROM ev v
    WHERE v.to_state = 'closed' AND NOT v.obs_bootstrap AND v.bidx IS NOT NULL
    ORDER BY v.repo_id, v.mr_iid, v.bidx, v.ev_at, v.id
),
cnt AS MATERIALIZED (
    SELECT u.bidx,
           count(*) FILTER (WHERE u.k = 'merged') AS merged,
           count(*) FILTER (WHERE u.k = 'merged' AND u.ts = 'provider') AS merged_provider,
           count(*) FILTER (WHERE u.k = 'merged' AND u.ts = 'observation_fallback') AS merged_fallback,
           count(*) FILTER (WHERE u.k = 'closed') AS closed,
           count(*) FILTER (WHERE u.k = 'closed' AND u.ts = 'provider') AS closed_provider,
           count(*) FILTER (WHERE u.k = 'closed' AND u.ts = 'observation_fallback') AS closed_fallback,
           count(*) FILTER (WHERE u.k = 'bootstrap_merged') AS bootstrap_merged,
           count(*) FILTER (WHERE u.k = 'bootstrap_closed') AS bootstrap_closed
    FROM (
        SELECT m.bidx, 'merged'::text AS k, m.time_source AS ts FROM mg m
        UNION ALL
        SELECT c.bidx, 'closed'::text, c.time_source FROM cl c
        UNION ALL
        SELECT v.bidx, CASE WHEN v.first_merge THEN 'bootstrap_merged' ELSE 'bootstrap_closed' END::text, v.time_source
        FROM ev v WHERE v.obs_bootstrap AND v.bidx IS NOT NULL
    ) u
    GROUP BY u.bidx
)
SELECT jsonb_build_object(
    'history_start', (SELECT to_char(min(h.created_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM hd h),
    'buckets', COALESCE((SELECT jsonb_agg(jsonb_build_object(
            'index', bk.idx - 1,
            'merged', COALESCE(c.merged, 0),
            'merged_provider', COALESCE(c.merged_provider, 0),
            'merged_fallback', COALESCE(c.merged_fallback, 0),
            'closed', COALESCE(c.closed, 0),
            'closed_provider', COALESCE(c.closed_provider, 0),
            'closed_fallback', COALESCE(c.closed_fallback, 0),
            'bootstrap_merged', COALESCE(c.bootstrap_merged, 0),
            'bootstrap_closed', COALESCE(c.bootstrap_closed, 0)) ORDER BY bk.idx)
        FROM bk LEFT JOIN cnt c ON c.bidx = bk.idx), '[]'::jsonb),
    'merge_days', (SELECT count(DISTINCT width_bucket(m.ev_at, @day_starts::timestamptz[])) FROM mg m),
    'run_end', (SELECT jsonb_build_object(
            'measured', count(r.run_end),
            'no_run_end', count(*) FILTER (WHERE r.run_end IS NULL),
            'p50', percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM (r.ev_at - r.run_end))::float8),
            'p90', percentile_cont(0.9) WITHIN GROUP (ORDER BY extract(epoch FROM (r.ev_at - r.run_end))::float8),
            'provider', count(r.run_end) FILTER (WHERE r.time_source = 'provider'),
            'observation_fallback', count(r.run_end) FILTER (WHERE r.time_source = 'observation_fallback'))
        FROM re r)
)::jsonb;

-- name: AnalyticsAllPROutcomes :one
-- Issue #4892: PR merge and close history for the Spend, Quality and Flow documents, one jsonb value
-- read from pr_history_heads and pr_history_events (PRD #4691): per bucket, the first merges and
-- the closes with their time sources, the observation-only bootstraps that are excluded, the
-- first observation time and the number of days with at least one merge. The owner and all-scope
-- statements are kept textually identical except the scope lines, each tagged with a trailing
-- marker comment (a Go test drops them and fails on any other drift). Every range comes from the
-- parameters (half-open: start <= ts < end); there is no calendar arithmetic and no clock read
-- here, and the only zone conversion is the UTC rendering of the history start.
--
-- Population: a PR is (repo_id, mr_iid). It is in scope when a run of the scope that passes the
-- repo, harness and kind filters references it; the owner statement also needs the PR's repo
-- connection to belong to the scoped user (4691 records connection-owner observations only). PRs
-- are deduplicated before any event is read; the window filters events, not runs.
--
-- Event time: the provider time when the source is provider, else the observation time. A first
-- merge counts once, ever (unique index). A close counts at most once per PR per bucket, with the
-- time source of the earliest close of that bucket. An observation-only bootstrap (first seen in
-- that state, no provider time) is counted apart and never as a merge or a close.
--
-- Run end to merge: for each counted first merge, re is the latest finished_at of the scope's
-- delivery runs on that PR (the same sr rows that define the PR set, so the same scope, repo,
-- harness and kind filters) that finished at or before the merge's event time. A merge with no
-- such run is counted as no_run_end. The run_end document member reports the measured and
-- unmeasured counts, the p50 and p90 of the seconds from run end to merge (each its own
-- percentile over the same values, null when nothing is measured) and the measured merges split
-- by the merge's time source. re reads the sr rows already materialized for the PR set, so the
-- runs table is still read once. The run end is a running maximum over the PR's run ends and its
-- merge, ordered by time with run ends before the merge on a tie, so there is no join to sr that a
-- generic plan could turn into a per-merge rescan; the merge filter is applied after the maximum,
-- so a merge without an eligible run end stays no_run_end.
--
-- with_run_end: only Quality and Flow read run_end. Spend passes false, which gates both branches
-- of re (the run rows and the merges), so the window sort over every delivery run with a PR never
-- runs and the run_end document member is the empty aggregate (measured 0, no_run_end 0, both
-- percentiles null), which the caller does not read. The buckets, history_start and merge_days do
-- not depend on it.
--
-- Window prefilter: it lives only inside ev, never on hd (hd also carries the PRs whose heads are
-- older than the window, so the first observation time stays the minimum over the whole scope).
-- An event is counted at its event time, which is at or before its own observation time (the
-- table CHECK on provider_at), and an event is never observed after its head's watermark (the
-- writer stamps the head with the newest observation). So an event inside the window implies its
-- observation time and its head's watermark are both at or after the window start, and probing
-- only those heads, with only those events, drops nothing that would be counted.
WITH
bk AS (
    SELECT t.ord::int AS idx, t.s AS b_start, t.e AS b_end
    FROM ROWS FROM (unnest(@bucket_starts::timestamptz[]), unnest(@bucket_ends::timestamptz[])) WITH ORDINALITY AS t(s, e, ord)
),
sr AS MATERIALIZED (
    SELECT r.repo_id, r.mr_iid, r.finished_at
    FROM runs r
    JOIN repos rp ON rp.id = r.repo_id
    WHERE r.mr_iid IS NOT NULL
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[]) AND r.kind = ANY(@delivery_kinds::text[])
),
prs AS MATERIALIZED (
    SELECT DISTINCT s.repo_id, s.mr_iid FROM sr s
),
hd AS MATERIALIZED (
    SELECT p.repo_id, p.mr_iid, h.created_at, h.observed_at
    FROM prs p JOIN pr_history_heads h USING (repo_id, mr_iid)
),
ev AS MATERIALIZED (
    SELECT w.repo_id, w.mr_iid, w.id, w.first_merge, w.to_state, w.time_source, w.ev_at, w.obs_bootstrap,
           CASE WHEN w.wb >= 1 AND w.ev_at < (@bucket_ends::timestamptz[])[w.wb] THEN w.wb END AS bidx
    FROM (
        SELECT q.repo_id, q.mr_iid, q.id, q.first_merge, q.to_state, q.time_source, q.ev_at, q.obs_bootstrap,
               width_bucket(q.ev_at, @bucket_starts::timestamptz[]) AS wb
        FROM (
            SELECT p.repo_id, p.mr_iid, e.id, e.first_merge, e.to_state, e.time_source,
                   CASE WHEN e.time_source = 'provider' THEN e.provider_at ELSE e.observed_at END AS ev_at,
                   (e.bootstrap AND e.time_source = 'observation_fallback') AS obs_bootstrap
            FROM hd p
            JOIN LATERAL (
                SELECT x.id, x.first_merge, x.to_state, x.time_source, x.provider_at, x.observed_at, x.bootstrap
                FROM pr_history_events x
                WHERE x.repo_id = p.repo_id AND x.mr_iid = p.mr_iid
                  AND x.observed_at >= sqlc.arg('from')::timestamptz
                  AND (x.first_merge OR x.to_state = 'closed')
                OFFSET 0
            ) e ON true
            WHERE p.observed_at >= sqlc.arg('from')::timestamptz
        ) q
    ) w
),
mg AS MATERIALIZED (
    SELECT v.repo_id, v.mr_iid, v.ev_at, v.time_source, v.bidx
    FROM ev v
    WHERE v.first_merge AND NOT v.obs_bootstrap AND v.bidx IS NOT NULL
),
re AS MATERIALIZED (
    SELECT u.repo_id, u.mr_iid, u.ev_at, u.time_source, u.run_end
    FROM (
        SELECT x.repo_id, x.mr_iid, x.t AS ev_at, x.time_source, x.is_merge,
               max(x.finished_at) OVER (PARTITION BY x.repo_id, x.mr_iid ORDER BY x.t, x.ord
                                        ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS run_end
        FROM (
            SELECT s.repo_id, s.mr_iid, s.finished_at AS t, s.finished_at, NULL::text AS time_source, false AS is_merge, 0 AS ord
            FROM sr s WHERE s.finished_at IS NOT NULL AND @with_run_end::boolean
            UNION ALL
            SELECT m.repo_id, m.mr_iid, m.ev_at, NULL::timestamptz, m.time_source, true, 1
            FROM mg m WHERE @with_run_end::boolean
        ) x
    ) u
    WHERE u.is_merge
),
cl AS MATERIALIZED (
    SELECT DISTINCT ON (v.repo_id, v.mr_iid, v.bidx) v.repo_id, v.mr_iid, v.bidx, v.ev_at, v.time_source
    FROM ev v
    WHERE v.to_state = 'closed' AND NOT v.obs_bootstrap AND v.bidx IS NOT NULL
    ORDER BY v.repo_id, v.mr_iid, v.bidx, v.ev_at, v.id
),
cnt AS MATERIALIZED (
    SELECT u.bidx,
           count(*) FILTER (WHERE u.k = 'merged') AS merged,
           count(*) FILTER (WHERE u.k = 'merged' AND u.ts = 'provider') AS merged_provider,
           count(*) FILTER (WHERE u.k = 'merged' AND u.ts = 'observation_fallback') AS merged_fallback,
           count(*) FILTER (WHERE u.k = 'closed') AS closed,
           count(*) FILTER (WHERE u.k = 'closed' AND u.ts = 'provider') AS closed_provider,
           count(*) FILTER (WHERE u.k = 'closed' AND u.ts = 'observation_fallback') AS closed_fallback,
           count(*) FILTER (WHERE u.k = 'bootstrap_merged') AS bootstrap_merged,
           count(*) FILTER (WHERE u.k = 'bootstrap_closed') AS bootstrap_closed
    FROM (
        SELECT m.bidx, 'merged'::text AS k, m.time_source AS ts FROM mg m
        UNION ALL
        SELECT c.bidx, 'closed'::text, c.time_source FROM cl c
        UNION ALL
        SELECT v.bidx, CASE WHEN v.first_merge THEN 'bootstrap_merged' ELSE 'bootstrap_closed' END::text, v.time_source
        FROM ev v WHERE v.obs_bootstrap AND v.bidx IS NOT NULL
    ) u
    GROUP BY u.bidx
)
SELECT jsonb_build_object(
    'history_start', (SELECT to_char(min(h.created_at) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM hd h),
    'buckets', COALESCE((SELECT jsonb_agg(jsonb_build_object(
            'index', bk.idx - 1,
            'merged', COALESCE(c.merged, 0),
            'merged_provider', COALESCE(c.merged_provider, 0),
            'merged_fallback', COALESCE(c.merged_fallback, 0),
            'closed', COALESCE(c.closed, 0),
            'closed_provider', COALESCE(c.closed_provider, 0),
            'closed_fallback', COALESCE(c.closed_fallback, 0),
            'bootstrap_merged', COALESCE(c.bootstrap_merged, 0),
            'bootstrap_closed', COALESCE(c.bootstrap_closed, 0)) ORDER BY bk.idx)
        FROM bk LEFT JOIN cnt c ON c.bidx = bk.idx), '[]'::jsonb),
    'merge_days', (SELECT count(DISTINCT width_bucket(m.ev_at, @day_starts::timestamptz[])) FROM mg m),
    'run_end', (SELECT jsonb_build_object(
            'measured', count(r.run_end),
            'no_run_end', count(*) FILTER (WHERE r.run_end IS NULL),
            'p50', percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM (r.ev_at - r.run_end))::float8),
            'p90', percentile_cont(0.9) WITHIN GROUP (ORDER BY extract(epoch FROM (r.ev_at - r.run_end))::float8),
            'provider', count(r.run_end) FILTER (WHERE r.time_source = 'provider'),
            'observation_fallback', count(r.run_end) FILTER (WHERE r.time_source = 'observation_fallback'))
        FROM re r)
)::jsonb;
