-- Issue #4731: scoped run diagnostics API, Capacity. Historical occupancy statements and the
-- current provider gauge statements.
--
-- ADR-1184 D1: each statement is separate and an owner-shaped statement carries an
-- unconditional user predicate; never merge an owner and an all-scope statement behind a flag.
-- The two Capacity documents are kept textually identical except the lines tagged owner-only
-- (a Go test drops them and fails on any other drift).
--
-- NO statement here may reference the workers table: historical capacity never consults
-- current worker slots. Every instant comes from the parameters (no clock reads, no calendar
-- arithmetic); timestamps leave as UTC strings so the session TimeZone is irrelevant.

-- name: AnalyticsOwnerCapacity :one
-- Issue #4731: the Capacity document, one jsonb value. Occupancy is the average number of
-- concurrent ordinary runs: one retained interval per applicable run from first_started_at to
-- its retained end (finished_at, else status_since, for a terminal run; the captured now
-- for a nonterminal one), clipped to [from, now) and integrated by ONE sort-based sweep over
-- the interval endpoints and the bucket edges (no interval self-join, no per-bucket rescan).
-- The status lists are literal so the partial indexes on runs match each branch.
WITH
prm AS (SELECT @now::timestamptz AS now_ts, sqlc.arg('from')::timestamptz AS from_ts),
pop AS MATERIALIZED (
    SELECT r.kind, r.first_started_at AS s, COALESCE(r.finished_at, r.status_since) AS e,
           (r.finished_at IS NULL) AS end_from_status_since, false AS ongoing
    FROM runs r
    WHERE r.status IN ('completed', 'failed', 'cancelled')
      AND COALESCE(r.finished_at, r.status_since) > sqlc.arg('from')::timestamptz
      AND r.created_at < @now::timestamptz
      AND r.user_id = @user_id::uuid  -- owner-only
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[])
      AND r.kind <> 'chat' AND NOT r.cross_check_lane
    UNION ALL
    SELECT r.kind, r.first_started_at AS s, @now::timestamptz AS e,
           false AS end_from_status_since, true AS ongoing
    FROM runs r
    WHERE r.status NOT IN ('completed', 'failed', 'cancelled')
      AND r.created_at < @now::timestamptz
      AND r.user_id = @user_id::uuid  -- owner-only
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[])
      AND r.kind <> 'chat' AND NOT r.cross_check_lane
),
pop_counts AS (
    SELECT count(*) AS candidates,
           count(*) FILTER (WHERE p.s IS NOT NULL AND p.s < m.now_ts AND p.e >= p.s) AS with_interval,
           count(*) FILTER (WHERE p.s IS NULL) AS without_start,
           count(*) FILTER (WHERE p.s IS NOT NULL AND (p.e < p.s OR p.s >= m.now_ts)) AS invalid_interval,
           count(*) FILTER (WHERE p.end_from_status_since) AS end_from_status_since,
           count(*) FILTER (WHERE p.ongoing) AS ongoing,
           count(*) FILTER (WHERE p.kind = 'cross_check') AS cross_check_kind_included
    FROM pop p CROSS JOIN prm m
),
bk AS (
    SELECT t.ord::int AS idx, t.s AS b_start, t.e AS b_end
    FROM ROWS FROM (unnest(@bucket_starts::timestamptz[]), unnest(@bucket_ends::timestamptz[])) WITH ORDINALITY AS t(s, e, ord)
),
iv AS (
    SELECT GREATEST(p.s, m.from_ts) AS cs, LEAST(p.e, m.now_ts) AS ce
    FROM pop p CROSS JOIN prm m
    WHERE p.s IS NOT NULL AND p.s < m.now_ts AND p.e >= p.s
      AND GREATEST(p.s, m.from_ts) < LEAST(p.e, m.now_ts)
),
ev AS (
    SELECT i.cs AS t, 1 AS d FROM iv i
    UNION ALL
    SELECT i.ce, -1 FROM iv i
    UNION ALL
    SELECT b.b_start, 0 FROM bk b
    UNION ALL
    SELECT b.b_end, 0 FROM bk b
),
pts AS (
    SELECT e.t, sum(e.d) AS d FROM ev e GROUP BY e.t
),
run AS (
    SELECT p.t, sum(p.d) OVER (ORDER BY p.t ROWS UNBOUNDED PRECEDING) AS occ, lead(p.t) OVER (ORDER BY p.t) AS nt
    FROM pts p
),
seg AS (
    SELECT width_bucket(x.t, @bucket_starts::timestamptz[]) AS idx,
           x.occ * extract(epoch FROM x.nt - x.t) AS run_seconds
    FROM run x CROSS JOIN prm m
    WHERE x.nt IS NOT NULL AND x.t >= m.from_ts AND x.nt <= m.now_ts
),
occ_cells AS (
    SELECT b.idx,
           COALESCE(sum(g.run_seconds), 0) AS run_seconds,
           extract(epoch FROM b.b_end - b.b_start) AS duration_seconds
    FROM bk b
    LEFT JOIN seg g ON g.idx = b.idx
    GROUP BY b.idx, b.b_start, b.b_end
),
occ_total AS (
    SELECT COALESCE((SELECT sum(g.run_seconds) FROM seg g), 0) AS run_seconds,
           extract(epoch FROM m.now_ts - m.from_ts) AS duration_seconds
    FROM prm m
),
uw AS MATERIALIZED (
    SELECT width_bucket(r.created_at, @bucket_starts::timestamptz[]) AS wb, r.limit_wait_count
    FROM runs r
    WHERE r.created_at >= sqlc.arg('from')::timestamptz AND r.created_at < @now::timestamptz
      AND r.user_id = @user_id::uuid  -- owner-only
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[])
      AND r.kind <> 'chat' AND NOT r.cross_check_lane
),
uw_total AS (
    SELECT count(*) FILTER (WHERE w.limit_wait_count > 0) AS waited, count(*) AS n FROM uw w
),
uw_cells AS (
    SELECT b.idx,
           count(w.wb) FILTER (WHERE w.limit_wait_count > 0) AS waited,
           count(w.wb) AS n
    FROM bk b
    LEFT JOIN uw w ON w.wb = b.idx
    GROUP BY b.idx
)
SELECT jsonb_build_object(
    'generated_at', to_char((SELECT m.now_ts FROM prm m) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    'population', (SELECT jsonb_build_object(
        'candidates', c.candidates,
        'with_interval', c.with_interval,
        'without_start', c.without_start,
        'invalid_interval', c.invalid_interval,
        'end_from_status_since', c.end_from_status_since,
        'ongoing', c.ongoing,
        'cross_check_kind_included', c.cross_check_kind_included) FROM pop_counts c),
    'occupancy', jsonb_build_object(
        'window', (SELECT jsonb_build_object(
            'run_seconds', t.run_seconds,
            'duration_seconds', t.duration_seconds,
            'average_concurrent_runs', CASE WHEN t.duration_seconds = 0 THEN NULL ELSE round(t.run_seconds / t.duration_seconds, 6) END,
            'reason', CASE WHEN t.duration_seconds = 0 THEN 'zero_duration_range' END) FROM occ_total t),
        'buckets', COALESCE((SELECT jsonb_agg(jsonb_build_object(
            'index', c.idx - 1,
            'run_seconds', c.run_seconds,
            'duration_seconds', c.duration_seconds,
            'average_concurrent_runs', CASE WHEN c.duration_seconds = 0 THEN NULL ELSE round(c.run_seconds / c.duration_seconds, 6) END,
            'reason', CASE WHEN c.duration_seconds = 0 THEN 'zero_duration_bucket' END) ORDER BY c.idx) FROM occ_cells c), '[]'::jsonb)),
    'usage_wait', jsonb_build_object(
        'window', (SELECT jsonb_build_object(
            'count', t.waited,
            'n', t.n,
            'share', CASE WHEN t.n = 0 THEN NULL ELSE round(t.waited::numeric / t.n::numeric, 6) END,
            'reason', CASE WHEN t.n = 0 THEN 'no_applicable_runs' END) FROM uw_total t),
        'buckets', COALESCE((SELECT jsonb_agg(jsonb_build_object(
            'index', c.idx - 1,
            'count', c.waited,
            'n', c.n,
            'share', CASE WHEN c.n = 0 THEN NULL ELSE round(c.waited::numeric / c.n::numeric, 6) END,
            'reason', CASE WHEN c.n = 0 THEN 'no_applicable_runs' END) ORDER BY c.idx) FROM uw_cells c), '[]'::jsonb))
)::jsonb AS doc;

-- name: AnalyticsAllCapacity :one
-- Issue #4731: the Capacity document, one jsonb value. Occupancy is the average number of
-- concurrent ordinary runs: one retained interval per applicable run from first_started_at to
-- its retained end (finished_at, else status_since, for a terminal run; the captured now
-- for a nonterminal one), clipped to [from, now) and integrated by ONE sort-based sweep over
-- the interval endpoints and the bucket edges (no interval self-join, no per-bucket rescan).
-- The status lists are literal so the partial indexes on runs match each branch.
WITH
prm AS (SELECT @now::timestamptz AS now_ts, sqlc.arg('from')::timestamptz AS from_ts),
pop AS MATERIALIZED (
    SELECT r.kind, r.first_started_at AS s, COALESCE(r.finished_at, r.status_since) AS e,
           (r.finished_at IS NULL) AS end_from_status_since, false AS ongoing
    FROM runs r
    WHERE r.status IN ('completed', 'failed', 'cancelled')
      AND COALESCE(r.finished_at, r.status_since) > sqlc.arg('from')::timestamptz
      AND r.created_at < @now::timestamptz
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[])
      AND r.kind <> 'chat' AND NOT r.cross_check_lane
    UNION ALL
    SELECT r.kind, r.first_started_at AS s, @now::timestamptz AS e,
           false AS end_from_status_since, true AS ongoing
    FROM runs r
    WHERE r.status NOT IN ('completed', 'failed', 'cancelled')
      AND r.created_at < @now::timestamptz
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[])
      AND r.kind <> 'chat' AND NOT r.cross_check_lane
),
pop_counts AS (
    SELECT count(*) AS candidates,
           count(*) FILTER (WHERE p.s IS NOT NULL AND p.s < m.now_ts AND p.e >= p.s) AS with_interval,
           count(*) FILTER (WHERE p.s IS NULL) AS without_start,
           count(*) FILTER (WHERE p.s IS NOT NULL AND (p.e < p.s OR p.s >= m.now_ts)) AS invalid_interval,
           count(*) FILTER (WHERE p.end_from_status_since) AS end_from_status_since,
           count(*) FILTER (WHERE p.ongoing) AS ongoing,
           count(*) FILTER (WHERE p.kind = 'cross_check') AS cross_check_kind_included
    FROM pop p CROSS JOIN prm m
),
bk AS (
    SELECT t.ord::int AS idx, t.s AS b_start, t.e AS b_end
    FROM ROWS FROM (unnest(@bucket_starts::timestamptz[]), unnest(@bucket_ends::timestamptz[])) WITH ORDINALITY AS t(s, e, ord)
),
iv AS (
    SELECT GREATEST(p.s, m.from_ts) AS cs, LEAST(p.e, m.now_ts) AS ce
    FROM pop p CROSS JOIN prm m
    WHERE p.s IS NOT NULL AND p.s < m.now_ts AND p.e >= p.s
      AND GREATEST(p.s, m.from_ts) < LEAST(p.e, m.now_ts)
),
ev AS (
    SELECT i.cs AS t, 1 AS d FROM iv i
    UNION ALL
    SELECT i.ce, -1 FROM iv i
    UNION ALL
    SELECT b.b_start, 0 FROM bk b
    UNION ALL
    SELECT b.b_end, 0 FROM bk b
),
pts AS (
    SELECT e.t, sum(e.d) AS d FROM ev e GROUP BY e.t
),
run AS (
    SELECT p.t, sum(p.d) OVER (ORDER BY p.t ROWS UNBOUNDED PRECEDING) AS occ, lead(p.t) OVER (ORDER BY p.t) AS nt
    FROM pts p
),
seg AS (
    SELECT width_bucket(x.t, @bucket_starts::timestamptz[]) AS idx,
           x.occ * extract(epoch FROM x.nt - x.t) AS run_seconds
    FROM run x CROSS JOIN prm m
    WHERE x.nt IS NOT NULL AND x.t >= m.from_ts AND x.nt <= m.now_ts
),
occ_cells AS (
    SELECT b.idx,
           COALESCE(sum(g.run_seconds), 0) AS run_seconds,
           extract(epoch FROM b.b_end - b.b_start) AS duration_seconds
    FROM bk b
    LEFT JOIN seg g ON g.idx = b.idx
    GROUP BY b.idx, b.b_start, b.b_end
),
occ_total AS (
    SELECT COALESCE((SELECT sum(g.run_seconds) FROM seg g), 0) AS run_seconds,
           extract(epoch FROM m.now_ts - m.from_ts) AS duration_seconds
    FROM prm m
),
uw AS MATERIALIZED (
    SELECT width_bucket(r.created_at, @bucket_starts::timestamptz[]) AS wb, r.limit_wait_count
    FROM runs r
    WHERE r.created_at >= sqlc.arg('from')::timestamptz AND r.created_at < @now::timestamptz
      AND (sqlc.narg('repo_id')::uuid IS NULL OR r.repo_id = sqlc.narg('repo_id')::uuid)
      AND (sqlc.narg('harness')::text IS NULL OR r.harness = sqlc.narg('harness')::text)
      AND r.kind = ANY(@kinds::text[])
      AND r.kind <> 'chat' AND NOT r.cross_check_lane
),
uw_total AS (
    SELECT count(*) FILTER (WHERE w.limit_wait_count > 0) AS waited, count(*) AS n FROM uw w
),
uw_cells AS (
    SELECT b.idx,
           count(w.wb) FILTER (WHERE w.limit_wait_count > 0) AS waited,
           count(w.wb) AS n
    FROM bk b
    LEFT JOIN uw w ON w.wb = b.idx
    GROUP BY b.idx
)
SELECT jsonb_build_object(
    'generated_at', to_char((SELECT m.now_ts FROM prm m) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    'population', (SELECT jsonb_build_object(
        'candidates', c.candidates,
        'with_interval', c.with_interval,
        'without_start', c.without_start,
        'invalid_interval', c.invalid_interval,
        'end_from_status_since', c.end_from_status_since,
        'ongoing', c.ongoing,
        'cross_check_kind_included', c.cross_check_kind_included) FROM pop_counts c),
    'occupancy', jsonb_build_object(
        'window', (SELECT jsonb_build_object(
            'run_seconds', t.run_seconds,
            'duration_seconds', t.duration_seconds,
            'average_concurrent_runs', CASE WHEN t.duration_seconds = 0 THEN NULL ELSE round(t.run_seconds / t.duration_seconds, 6) END,
            'reason', CASE WHEN t.duration_seconds = 0 THEN 'zero_duration_range' END) FROM occ_total t),
        'buckets', COALESCE((SELECT jsonb_agg(jsonb_build_object(
            'index', c.idx - 1,
            'run_seconds', c.run_seconds,
            'duration_seconds', c.duration_seconds,
            'average_concurrent_runs', CASE WHEN c.duration_seconds = 0 THEN NULL ELSE round(c.run_seconds / c.duration_seconds, 6) END,
            'reason', CASE WHEN c.duration_seconds = 0 THEN 'zero_duration_bucket' END) ORDER BY c.idx) FROM occ_cells c), '[]'::jsonb)),
    'usage_wait', jsonb_build_object(
        'window', (SELECT jsonb_build_object(
            'count', t.waited,
            'n', t.n,
            'share', CASE WHEN t.n = 0 THEN NULL ELSE round(t.waited::numeric / t.n::numeric, 6) END,
            'reason', CASE WHEN t.n = 0 THEN 'no_applicable_runs' END) FROM uw_total t),
        'buckets', COALESCE((SELECT jsonb_agg(jsonb_build_object(
            'index', c.idx - 1,
            'count', c.waited,
            'n', c.n,
            'share', CASE WHEN c.n = 0 THEN NULL ELSE round(c.waited::numeric / c.n::numeric, 6) END,
            'reason', CASE WHEN c.n = 0 THEN 'no_applicable_runs' END) ORDER BY c.idx) FROM uw_cells c), '[]'::jsonb))
)::jsonb AS doc;

-- name: AnalyticsOwnerAnthropicGauges :many
-- Issue #4731: the OWNER's enabled Anthropic tokens with their current-revision reading, for the
-- Capacity gauges. The identity CTE is ordered by a unique key and capped at 201 BEFORE the
-- reading join, so a caller serves 200 and flags truncation; the outer query repeats the order.
-- The reading join and the enabled-token predicate are copied from ListRateLimitsForUser.
WITH ident AS (
    SELECT s.id, s.label, s.is_default, s.enablement_rev
    FROM user_secrets s
    WHERE s.user_id = @user_id::uuid AND s.kind = 'anthropic_token' AND s.disabled_at IS NULL
    ORDER BY s.is_default DESC, lower(s.label) ASC, s.id ASC
    LIMIT 201
)
SELECT s.id AS user_secret_id,
       s.label,
       s.is_default,
       rl.five_hour_pct,
       rl.five_hour_resets_at,
       rl.seven_day_pct,
       rl.seven_day_resets_at,
       rl.source,
       rl.synced_at
FROM ident s
LEFT JOIN anthropic_rate_limits rl
       ON rl.user_secret_id = s.id AND rl.enablement_rev = s.enablement_rev
ORDER BY s.is_default DESC, lower(s.label) ASC, s.id ASC;

-- name: AnalyticsAllAnthropicGauges :many
-- Issue #4731: every user's enabled Anthropic tokens with their current-revision reading, for the
-- admin Capacity gauges. Same shape and caps as the owner statement, ordered by user first.
-- vault_mode is the stored metadata mode (the handler's fallback when no live vault is wired).
WITH ident AS (
    SELECT s.id, s.label, s.is_default, s.enablement_rev, u.id AS user_id, u.email, u.vault_mode
    FROM user_secrets s
    JOIN users u ON u.id = s.user_id
    WHERE s.kind = 'anthropic_token' AND s.disabled_at IS NULL
    ORDER BY u.email ASC, u.id ASC, s.is_default DESC, lower(s.label) ASC, s.id ASC
    LIMIT 201
)
SELECT s.id AS user_secret_id,
       s.label,
       s.is_default,
       s.user_id,
       s.email,
       s.vault_mode,
       rl.five_hour_pct,
       rl.five_hour_resets_at,
       rl.seven_day_pct,
       rl.seven_day_resets_at,
       rl.source,
       rl.synced_at
FROM ident s
LEFT JOIN anthropic_rate_limits rl
       ON rl.user_secret_id = s.id AND rl.enablement_rev = s.enablement_rev
ORDER BY s.email ASC, s.user_id ASC, s.is_default DESC, lower(s.label) ASC, s.id ASC;

-- name: AnalyticsOwnerCodexGauges :many
-- Issue #4731: the OWNER's canonical linked Codex accounts (enabled-alias EXISTS) with their
-- current reading, for the Capacity gauges. The identity CTE is capped at 201 accounts ordered by
-- the unique key BEFORE the reading join and alias roll-up, so aliases never multiply rows and a
-- caller serves 200 and flags truncation. The reading join (with its enablement_sig fence) and
-- the alias lateral are copied verbatim from GetCodexAccountRateLimitsForUser. attempt_error is
-- deliberately not selected.
WITH ident AS (
    SELECT a.id, a.user_id, a.reauth_required, a.reauth_reason
    FROM codex_provider_account a
    WHERE a.user_id = @user_id
        AND EXISTS (
            SELECT 1 FROM codex_credential_state s
            JOIN user_secrets us ON us.id = s.user_secret_id AND us.user_id = s.user_id
            WHERE s.user_id = a.user_id AND s.provider_account_id = a.id AND s.status = 'linked'
                AND us.disabled_at IS NULL
        )
    ORDER BY a.id
    LIMIT 201
)
SELECT
    a.id                         AS provider_account_id,
    COALESCE(al.labels, '{}')::text[] AS aliases,
    COALESCE(al.is_default, false)    AS is_default,
    a.reauth_required,
    a.reauth_reason,
    rl.buckets,
    rl.observed_generation,
    rl.observed_credential_revision,
    rl.last_success_at,
    rl.last_attempt_at,
    rl.attempt_status
FROM ident a
LEFT JOIN codex_account_rate_limits rl
    ON rl.user_id = a.user_id AND rl.provider_account_id = a.id
    -- Current readings only (PRD #1732 D13, M4): every ENABLED linked alias must appear in
    -- the reading's enablement_sig at its current revision (NULL = a pre-column row, which
    -- covers exactly the revision-0 aliases). A reading from before a disable and re-enable
    -- therefore reads as no reading (pending) until the re-enable's own poll lands one. A
    -- sibling DISABLED while the account stayed live does not hide it (disabled aliases are
    -- not checked), but a NEWLY LINKED enabled alias, or a sibling's re-enable, does: its
    -- (id, rev) is not in the stamp, so the reading is not current until the next
    -- successful poll re-stamps it, and a failed poll in that window drops it
    -- (RecordCodexAccountPollFailure). Conservative by design.
    AND NOT EXISTS (
        SELECT 1 FROM codex_credential_state cs
        JOIN user_secrets us ON us.id = cs.user_secret_id AND us.user_id = cs.user_id
        WHERE cs.user_id = a.user_id AND cs.provider_account_id = a.id AND cs.status = 'linked'
            AND us.disabled_at IS NULL
            AND NOT CASE
                WHEN rl.enablement_sig IS NULL THEN us.enablement_rev = 0
                ELSE (us.id::text || ':' || us.enablement_rev::text)
                     = ANY (string_to_array(rl.enablement_sig, ','))
            END
    )
LEFT JOIN LATERAL (
    SELECT array_agg(us.label ORDER BY us.is_default DESC, lower(us.label)) AS labels,
           bool_or(us.is_default)                                           AS is_default
    FROM codex_credential_state s
    JOIN user_secrets us ON us.id = s.user_secret_id AND us.user_id = s.user_id
    WHERE s.user_id = a.user_id AND s.provider_account_id = a.id AND s.status = 'linked'
        AND us.disabled_at IS NULL
) al ON true
ORDER BY a.id;

-- name: AnalyticsAllCodexGauges :many
-- Issue #4731: every user's canonical linked Codex accounts with their current reading, for the
-- admin Capacity gauges. Same shape and caps as the owner statement, ordered by user first. The
-- reading join and alias lateral are copied verbatim from ListCodexAccountRateLimits.
-- vault_mode is the stored metadata mode (the handler's fallback when no live vault is wired).
WITH ident AS (
    SELECT a.id, a.user_id, a.reauth_required, a.reauth_reason, u.email, u.vault_mode
    FROM codex_provider_account a
    JOIN users u ON u.id = a.user_id
    WHERE EXISTS (
        SELECT 1 FROM codex_credential_state s
        JOIN user_secrets us ON us.id = s.user_secret_id AND us.user_id = s.user_id
        WHERE s.user_id = a.user_id AND s.provider_account_id = a.id AND s.status = 'linked'
            AND us.disabled_at IS NULL
    )
    ORDER BY u.email ASC, u.id ASC, a.id ASC
    LIMIT 201
)
SELECT
    a.user_id                    AS user_id,
    a.email                      AS email,
    a.vault_mode,
    a.id                         AS provider_account_id,
    COALESCE(al.labels, '{}')::text[] AS aliases,
    COALESCE(al.is_default, false)    AS is_default,
    a.reauth_required,
    a.reauth_reason,
    rl.buckets,
    rl.observed_generation,
    rl.observed_credential_revision,
    rl.last_success_at,
    rl.last_attempt_at,
    rl.attempt_status
FROM ident a
LEFT JOIN codex_account_rate_limits rl
    ON rl.user_id = a.user_id AND rl.provider_account_id = a.id
    -- Current readings only (PRD #1732 D13, M4): every ENABLED linked alias must appear in
    -- the reading's enablement_sig at its current revision (NULL = a pre-column row, which
    -- covers exactly the revision-0 aliases). A reading from before a disable and re-enable
    -- therefore reads as no reading (pending) until the re-enable's own poll lands one. A
    -- sibling DISABLED while the account stayed live does not hide it (disabled aliases are
    -- not checked), but a NEWLY LINKED enabled alias, or a sibling's re-enable, does: its
    -- (id, rev) is not in the stamp, so the reading is not current until the next
    -- successful poll re-stamps it, and a failed poll in that window drops it
    -- (RecordCodexAccountPollFailure). Conservative by design.
    AND NOT EXISTS (
        SELECT 1 FROM codex_credential_state cs
        JOIN user_secrets us ON us.id = cs.user_secret_id AND us.user_id = cs.user_id
        WHERE cs.user_id = a.user_id AND cs.provider_account_id = a.id AND cs.status = 'linked'
            AND us.disabled_at IS NULL
            AND NOT CASE
                WHEN rl.enablement_sig IS NULL THEN us.enablement_rev = 0
                ELSE (us.id::text || ':' || us.enablement_rev::text)
                     = ANY (string_to_array(rl.enablement_sig, ','))
            END
    )
LEFT JOIN LATERAL (
    SELECT array_agg(us.label ORDER BY us.is_default DESC, lower(us.label)) AS labels,
           bool_or(us.is_default)                                           AS is_default
    FROM codex_credential_state s
    JOIN user_secrets us ON us.id = s.user_secret_id AND us.user_id = s.user_id
    WHERE s.user_id = a.user_id AND s.provider_account_id = a.id AND s.status = 'linked'
        AND us.disabled_at IS NULL
) al ON true
ORDER BY a.email ASC, a.user_id ASC, a.id ASC;

-- name: AnalyticsOwnerCapacitySlots :many
-- Issue #4893: the sampled slot series of the Capacity route, one row per route bucket (one
-- zero-bucket row when the calendar is empty, so the scope columns still travel). Reads the
-- five-minute worker_capacity_samples. A grid point g belongs to route bucket b when
-- b_start <= g < min(b_end, now), and a sample at or after the captured now is never read.
-- Capacity sample: online with a known cap. Use sample: a capacity sample whose attribution is
-- owner, so its occupancy counts are known. A grid point with an online unknown-cap sample cannot
-- establish its capacity (and so not its use); a point with an online unattributed sample cannot
-- establish its use. The use sums share one FILTER with use_slots so numerator, denominator and
-- the occupancy mean always cover the same grid points. history_start and the outside count are
-- separate scalar subqueries (history_start is an ORDER BY .. LIMIT 1 read, which stops at the
-- first qualifying index entry). Both subqueries keep the plain s.bucket_start < now line. The
-- owner statement writes the rest so the planner is not handed bucket_start_idx a second plain
-- bound: the outside count carries user_id = u and (user_id, bucket_start) < (u, outside_before),
-- and the plain bucket_start < outside_before line exists only in the all-scope statement (with it
-- the planner read worker_capacity_samples_bucket_start_idx and filtered by owner when
-- outside_before sat mid-table; DBA note: on PG 18.7 the row comparison filters but does not stop
-- the user_idx scan at outside_before, so the count costs the owner's own index entries up to now,
-- not the entries below outside_before). history_start's old plan came from min(bucket_start), an
-- order by bucket_start, under a plain user_id equality: the planner read bucket_start_idx and
-- filtered by owner, walking the fleet history before a late owner's first row. It is now the
-- row-comparison range on (user_id, bucket_start) with ORDER BY user_id, bucket_start. The plan
-- guard (analytics_capacity_slots_plan_livedb_test.go) asserts the owner's two reads on
-- worker_capacity_samples_user_idx (history_start without a Sort) on its seeds. The all-scope
-- statement reads the bucket_start index.
-- Every instant comes from the parameters.
WITH
bk AS (
    SELECT t.ord::int AS ord, t.s AS b_start, LEAST(t.e, @now::timestamptz) AS b_end
    FROM ROWS FROM (unnest(@bucket_starts::timestamptz[]), unnest(@bucket_ends::timestamptz[])) WITH ORDINALITY AS t(s, e, ord)
),
pt AS (
    SELECT s.bucket_start AS g,
           count(*) AS samples,
           count(*) FILTER (WHERE s.freshness <> 'online') AS stale_or_offline,
           count(*) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NULL) AS unknown_cap,
           count(*) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'unavailable') AS unattributed,
           count(*) FILTER (WHERE s.ephemeral) AS ephemeral,
           count(*) FILTER (WHERE s.isolated_lane) AS isolated_lane,
           COALESCE(sum(s.max_concurrent_runs) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL), 0) AS cap_sum,
           COALESCE(sum(s.max_concurrent_runs) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS point_use_cap_sum,
           COALESCE(sum(s.ordinary_active) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS ordinary_sum,
           COALESCE(sum(s.cross_check_lane_active) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS cross_check_sum,
           COALESCE(sum(s.chat_active) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS chat_sum
    FROM worker_capacity_samples s
    WHERE s.bucket_start >= sqlc.arg('from')::timestamptz AND s.bucket_start < @now::timestamptz
      AND s.user_id = @user_id::uuid  -- owner-only
    GROUP BY s.bucket_start
),
gp AS (
    SELECT bk.ord AS ord, pt.samples, pt.stale_or_offline, pt.unknown_cap, pt.unattributed, pt.ephemeral, pt.isolated_lane,
           pt.cap_sum, pt.point_use_cap_sum, pt.ordinary_sum, pt.cross_check_sum, pt.chat_sum
    FROM pt
    INNER JOIN bk ON width_bucket(pt.g, @bucket_starts::timestamptz[]) = bk.ord AND pt.g < bk.b_end
),
per AS (
    SELECT gp.ord,
           count(*) AS sampled_slots,
           count(*) FILTER (WHERE gp.unknown_cap = 0) AS capacity_slots,
           sum(gp.cap_sum) FILTER (WHERE gp.unknown_cap = 0) AS capacity_cap_sum,
           count(*) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_slots,
           sum(gp.point_use_cap_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_cap_sum,
           sum(gp.ordinary_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_ordinary_sum,
           sum(gp.cross_check_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_cross_check_sum,
           sum(gp.chat_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_chat_sum,
           sum(gp.samples) AS samples,
           sum(gp.stale_or_offline) AS stale_or_offline,
           sum(gp.unknown_cap) AS unknown_cap,
           sum(gp.unattributed) AS unattributed,
           sum(gp.ephemeral) AS ephemeral,
           sum(gp.isolated_lane) AS isolated_lane
    FROM gp
    GROUP BY gp.ord
),
scope AS (
    SELECT (SELECT s.bucket_start
            FROM worker_capacity_samples s
            WHERE s.bucket_start < @now::timestamptz
              AND (s.user_id, s.bucket_start) >= (@user_id::uuid, '-infinity'::timestamptz)  -- owner-only
              AND (s.user_id, s.bucket_start) < (@user_id::uuid, @now::timestamptz)  -- owner-only
            ORDER BY s.user_id, s.bucket_start  -- owner-only
            LIMIT 1)::timestamptz AS history_start,
           (SELECT count(*)
            FROM worker_capacity_samples s
            WHERE s.bucket_start < @now::timestamptz
              AND s.user_id = @user_id::uuid  -- owner-only
              AND (s.user_id, s.bucket_start) < (@user_id::uuid, @outside_before::timestamptz)  -- owner-only
           )::bigint AS outside_calendar_samples
)
SELECT COALESCE(bk.ord, 0)::int AS idx,
       COALESCE(per.sampled_slots, 0)::bigint AS sampled_slots,
       COALESCE(per.capacity_slots, 0)::bigint AS capacity_slots,
       COALESCE(per.capacity_cap_sum, 0)::bigint AS capacity_cap_sum,
       COALESCE(per.use_slots, 0)::bigint AS use_slots,
       COALESCE(per.use_cap_sum, 0)::bigint AS use_cap_sum,
       COALESCE(per.use_ordinary_sum, 0)::bigint AS use_ordinary_sum,
       COALESCE(per.use_cross_check_sum, 0)::bigint AS use_cross_check_sum,
       COALESCE(per.use_chat_sum, 0)::bigint AS use_chat_sum,
       COALESCE(per.samples, 0)::bigint AS samples,
       COALESCE(per.stale_or_offline, 0)::bigint AS stale_or_offline,
       COALESCE(per.unknown_cap, 0)::bigint AS unknown_cap,
       COALESCE(per.unattributed, 0)::bigint AS unattributed,
       COALESCE(per.ephemeral, 0)::bigint AS ephemeral_samples,
       COALESCE(per.isolated_lane, 0)::bigint AS isolated_lane_samples,
       sc.history_start,
       sc.outside_calendar_samples
FROM scope sc
LEFT JOIN (bk LEFT JOIN per ON per.ord = bk.ord) ON true
ORDER BY idx;

-- name: AnalyticsAllCapacitySlots :many
-- Issue #4893: the sampled slot series of the Capacity route, one row per route bucket (one
-- zero-bucket row when the calendar is empty, so the scope columns still travel). Reads the
-- five-minute worker_capacity_samples. A grid point g belongs to route bucket b when
-- b_start <= g < min(b_end, now), and a sample at or after the captured now is never read.
-- Capacity sample: online with a known cap. Use sample: a capacity sample whose attribution is
-- owner, so its occupancy counts are known. A grid point with an online unknown-cap sample cannot
-- establish its capacity (and so not its use); a point with an online unattributed sample cannot
-- establish its use. The use sums share one FILTER with use_slots so numerator, denominator and
-- the occupancy mean always cover the same grid points. history_start and the outside count are
-- separate scalar subqueries (history_start is an ORDER BY .. LIMIT 1 read, which stops at the
-- first qualifying index entry). Both subqueries keep the plain s.bucket_start < now line. The
-- owner statement writes the rest so the planner is not handed bucket_start_idx a second plain
-- bound: the outside count carries user_id = u and (user_id, bucket_start) < (u, outside_before),
-- and the plain bucket_start < outside_before line exists only in the all-scope statement (with it
-- the planner read worker_capacity_samples_bucket_start_idx and filtered by owner when
-- outside_before sat mid-table; DBA note: on PG 18.7 the row comparison filters but does not stop
-- the user_idx scan at outside_before, so the count costs the owner's own index entries up to now,
-- not the entries below outside_before). history_start's old plan came from min(bucket_start), an
-- order by bucket_start, under a plain user_id equality: the planner read bucket_start_idx and
-- filtered by owner, walking the fleet history before a late owner's first row. It is now the
-- row-comparison range on (user_id, bucket_start) with ORDER BY user_id, bucket_start. The plan
-- guard (analytics_capacity_slots_plan_livedb_test.go) asserts the owner's two reads on
-- worker_capacity_samples_user_idx (history_start without a Sort) on its seeds. The all-scope
-- statement reads the bucket_start index.
-- Every instant comes from the parameters.
WITH
bk AS (
    SELECT t.ord::int AS ord, t.s AS b_start, LEAST(t.e, @now::timestamptz) AS b_end
    FROM ROWS FROM (unnest(@bucket_starts::timestamptz[]), unnest(@bucket_ends::timestamptz[])) WITH ORDINALITY AS t(s, e, ord)
),
pt AS (
    SELECT s.bucket_start AS g,
           count(*) AS samples,
           count(*) FILTER (WHERE s.freshness <> 'online') AS stale_or_offline,
           count(*) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NULL) AS unknown_cap,
           count(*) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'unavailable') AS unattributed,
           count(*) FILTER (WHERE s.ephemeral) AS ephemeral,
           count(*) FILTER (WHERE s.isolated_lane) AS isolated_lane,
           COALESCE(sum(s.max_concurrent_runs) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL), 0) AS cap_sum,
           COALESCE(sum(s.max_concurrent_runs) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS point_use_cap_sum,
           COALESCE(sum(s.ordinary_active) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS ordinary_sum,
           COALESCE(sum(s.cross_check_lane_active) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS cross_check_sum,
           COALESCE(sum(s.chat_active) FILTER (WHERE s.freshness = 'online' AND s.max_concurrent_runs IS NOT NULL AND s.attribution = 'owner'), 0) AS chat_sum
    FROM worker_capacity_samples s
    WHERE s.bucket_start >= sqlc.arg('from')::timestamptz AND s.bucket_start < @now::timestamptz
    GROUP BY s.bucket_start
),
gp AS (
    SELECT bk.ord AS ord, pt.samples, pt.stale_or_offline, pt.unknown_cap, pt.unattributed, pt.ephemeral, pt.isolated_lane,
           pt.cap_sum, pt.point_use_cap_sum, pt.ordinary_sum, pt.cross_check_sum, pt.chat_sum
    FROM pt
    INNER JOIN bk ON width_bucket(pt.g, @bucket_starts::timestamptz[]) = bk.ord AND pt.g < bk.b_end
),
per AS (
    SELECT gp.ord,
           count(*) AS sampled_slots,
           count(*) FILTER (WHERE gp.unknown_cap = 0) AS capacity_slots,
           sum(gp.cap_sum) FILTER (WHERE gp.unknown_cap = 0) AS capacity_cap_sum,
           count(*) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_slots,
           sum(gp.point_use_cap_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_cap_sum,
           sum(gp.ordinary_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_ordinary_sum,
           sum(gp.cross_check_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_cross_check_sum,
           sum(gp.chat_sum) FILTER (WHERE gp.unknown_cap = 0 AND gp.unattributed = 0) AS use_chat_sum,
           sum(gp.samples) AS samples,
           sum(gp.stale_or_offline) AS stale_or_offline,
           sum(gp.unknown_cap) AS unknown_cap,
           sum(gp.unattributed) AS unattributed,
           sum(gp.ephemeral) AS ephemeral,
           sum(gp.isolated_lane) AS isolated_lane
    FROM gp
    GROUP BY gp.ord
),
scope AS (
    SELECT (SELECT s.bucket_start
            FROM worker_capacity_samples s
            WHERE s.bucket_start < @now::timestamptz
            ORDER BY s.bucket_start  -- all-only
            LIMIT 1)::timestamptz AS history_start,
           (SELECT count(*)
            FROM worker_capacity_samples s
            WHERE s.bucket_start < @now::timestamptz
              AND s.bucket_start < @outside_before::timestamptz  -- all-only
           )::bigint AS outside_calendar_samples
)
SELECT COALESCE(bk.ord, 0)::int AS idx,
       COALESCE(per.sampled_slots, 0)::bigint AS sampled_slots,
       COALESCE(per.capacity_slots, 0)::bigint AS capacity_slots,
       COALESCE(per.capacity_cap_sum, 0)::bigint AS capacity_cap_sum,
       COALESCE(per.use_slots, 0)::bigint AS use_slots,
       COALESCE(per.use_cap_sum, 0)::bigint AS use_cap_sum,
       COALESCE(per.use_ordinary_sum, 0)::bigint AS use_ordinary_sum,
       COALESCE(per.use_cross_check_sum, 0)::bigint AS use_cross_check_sum,
       COALESCE(per.use_chat_sum, 0)::bigint AS use_chat_sum,
       COALESCE(per.samples, 0)::bigint AS samples,
       COALESCE(per.stale_or_offline, 0)::bigint AS stale_or_offline,
       COALESCE(per.unknown_cap, 0)::bigint AS unknown_cap,
       COALESCE(per.unattributed, 0)::bigint AS unattributed,
       COALESCE(per.ephemeral, 0)::bigint AS ephemeral_samples,
       COALESCE(per.isolated_lane, 0)::bigint AS isolated_lane_samples,
       sc.history_start,
       sc.outside_calendar_samples
FROM scope sc
LEFT JOIN (bk LEFT JOIN per ON per.ord = bk.ord) ON true
ORDER BY idx;

-- name: AnalyticsOwnerAnthropicHeadroom :many
-- Issue #4894: the recorded Claude usage-limit history of the Capacity route, one row per
-- credential identity (user_id, user_secret_id) that has a sample in [from, now), with parallel
-- per-bucket arrays (ords is the 1-based route bucket index, the arrays are ordered by it). A
-- bucket without a sample has no array element. One scope-only row (NULL identity) carries
-- history_start, outside_calendar_samples and truncated when no identity qualifies, and every row
-- repeats them. A sample belongs to route bucket b when b_start <= sample < min(b_end, now): the
-- bucket is found with width_bucket over the sorted starts and the end is checked by array
-- subscript. A sample at or after the captured now is never read.
-- The sample table has no foreign key on the identity, and its primary key (user_id, identity,
-- bucket_start) is the only index every read here uses. Identities are enumerated by a recursive
-- loose scan of the primary key (each step is one LIMIT 1 probe past the previous pair, so an empty
-- step ends it), then each pair gets three primary-key probes: its first sample before now, whether
-- a sample lies in [from, now), and its count below min(outside_before, now). history_start is the
-- minimum first sample and the outside count the sum over EVERY pair, not only the kept ones.
-- Qualifying pairs are numbered by (user_id, identity); rn 201 is only the truncated sentinel and
-- every aggregate and output row uses rn <= 200. Every probe and join matches (user_id, identity),
-- never the identity alone: one identity uuid can sit under two owners. The sample reads are
-- LATERAL on the kept pair so the plan walks that pair's primary-key range, not a fleet index.
-- Labels are read regardless of disabled_at: a disabled token keeps its label (disabled), and only
-- a hard-deleted user_secrets row gives deleted with a NULL label. five_hour_pct is nullable (its
-- non-null count decides not_reported in the handler); the maxima are 0 when the count is 0.
-- Every instant comes from the parameters.
WITH RECURSIVE
pairs AS (
    (SELECT s.user_id, s.user_secret_id AS ident
     FROM anthropic_usage_samples s
     WHERE s.user_id = @user_id::uuid  -- owner-only
     ORDER BY s.user_id, s.user_secret_id
     LIMIT 1)
    UNION ALL
    SELECT n.user_id, n.ident
    FROM pairs p
    CROSS JOIN LATERAL (
        SELECT s.user_id, s.user_secret_id AS ident
        FROM anthropic_usage_samples s
        WHERE (s.user_id, s.user_secret_id) > (p.user_id, p.ident)
          AND s.user_id = @user_id::uuid  -- owner-only
        ORDER BY s.user_id, s.user_secret_id
        LIMIT 1
    ) n
),
pf AS (
    SELECT p.user_id, p.ident,
           (SELECT s.bucket_start
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start < @now::timestamptz
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start >= sqlc.arg('from')::timestamptz
              AND s.bucket_start < @now::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start < LEAST(@outside_before::timestamptz, @now::timestamptz)) AS outside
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
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, @bucket_starts::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident
          AND s.bucket_start >= sqlc.arg('from')::timestamptz
          AND s.bucket_start < @now::timestamptz
          AND s.bucket_start < (@bucket_ends::timestamptz[])[w.ord]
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
ORDER BY i.user_id, i.ident;

-- name: AnalyticsAllAnthropicHeadroom :many
-- Issue #4894: the recorded Claude usage-limit history of the Capacity route, one row per
-- credential identity (user_id, user_secret_id) that has a sample in [from, now), with parallel
-- per-bucket arrays (ords is the 1-based route bucket index, the arrays are ordered by it). A
-- bucket without a sample has no array element. One scope-only row (NULL identity) carries
-- history_start, outside_calendar_samples and truncated when no identity qualifies, and every row
-- repeats them. A sample belongs to route bucket b when b_start <= sample < min(b_end, now): the
-- bucket is found with width_bucket over the sorted starts and the end is checked by array
-- subscript. A sample at or after the captured now is never read.
-- The sample table has no foreign key on the identity, and its primary key (user_id, identity,
-- bucket_start) is the only index every read here uses. Identities are enumerated by a recursive
-- loose scan of the primary key (each step is one LIMIT 1 probe past the previous pair, so an empty
-- step ends it), then each pair gets three primary-key probes: its first sample before now, whether
-- a sample lies in [from, now), and its count below min(outside_before, now). history_start is the
-- minimum first sample and the outside count the sum over EVERY pair, not only the kept ones.
-- Qualifying pairs are numbered by (user_id, identity); rn 201 is only the truncated sentinel and
-- every aggregate and output row uses rn <= 200. Every probe and join matches (user_id, identity),
-- never the identity alone: one identity uuid can sit under two owners. The sample reads are
-- LATERAL on the kept pair so the plan walks that pair's primary-key range, not a fleet index.
-- Labels are read regardless of disabled_at: a disabled token keeps its label (disabled), and only
-- a hard-deleted user_secrets row gives deleted with a NULL label. five_hour_pct is nullable (its
-- non-null count decides not_reported in the handler); the maxima are 0 when the count is 0.
-- Every instant comes from the parameters.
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
              AND s.bucket_start < @now::timestamptz
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start >= sqlc.arg('from')::timestamptz
              AND s.bucket_start < @now::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.user_secret_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM anthropic_usage_samples s
            WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident
              AND s.bucket_start < LEAST(@outside_before::timestamptz, @now::timestamptz)) AS outside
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
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, @bucket_starts::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident
          AND s.bucket_start >= sqlc.arg('from')::timestamptz
          AND s.bucket_start < @now::timestamptz
          AND s.bucket_start < (@bucket_ends::timestamptz[])[w.ord]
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
ORDER BY i.user_id, i.ident;

-- name: AnalyticsOwnerCodexHeadroom :many
-- Issue #4894: the recorded Codex usage-limit history of the Capacity route, one row per (credential
-- identity (user_id, provider_account_id) with a sample in [from, now), kept window), with parallel
-- per-bucket arrays (ords is the 1-based route bucket index, the arrays are ordered by it). An
-- identity without any window (every sample is [] or carries only null windows) is one row with a
-- NULL window key and empty arrays. One scope-only row (NULL identity) carries history_start,
-- outside_calendar_samples and truncated when no identity qualifies, and every row repeats them.
-- Bucket membership, the loose primary-key scan of the identities, the three per-pair probes, the
-- rn <= 201 sentinel / rn <= 200 rule, the (user_id, identity) join key and the LATERAL per-pair
-- reads are those of AnalyticsOwnerAnthropicHeadroom (see there). A window is keyed by (bucket id,
-- slot, window seconds), slot primary for s1 and secondary for s2 of the stored projection; only
-- object windows count, and a NULL window length is a key value of its own: every grouping,
-- partition and join below treats NULL as equal to NULL. Per (identity, key, bucket): samples carrying
-- the window, the count of non-null used percent (reported, which decides not_reported in the
-- handler), the maximum used percent (0 when none is reported) and whether any reset is approximate.
-- Windows rank per identity by total samples descending, then bucket id (C collation), slot and window
-- seconds (NULL last); at most 8 are kept and window_total is the identity's distinct window count.
-- Aliases are the labels of the linked credentials of the account regardless of disabled_at,
-- default first, each with its disabled flag; deleted means no codex_provider_account row.
-- Every instant comes from the parameters.
WITH RECURSIVE
pairs AS (
    (SELECT s.user_id, s.provider_account_id AS ident
     FROM codex_usage_samples s
     WHERE s.user_id = @user_id::uuid  -- owner-only
     ORDER BY s.user_id, s.provider_account_id
     LIMIT 1)
    UNION ALL
    SELECT n.user_id, n.ident
    FROM pairs p
    CROSS JOIN LATERAL (
        SELECT s.user_id, s.provider_account_id AS ident
        FROM codex_usage_samples s
        WHERE (s.user_id, s.provider_account_id) > (p.user_id, p.ident)
          AND s.user_id = @user_id::uuid  -- owner-only
        ORDER BY s.user_id, s.provider_account_id
        LIMIT 1
    ) n
),
pf AS (
    SELECT p.user_id, p.ident,
           (SELECT s.bucket_start
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start < @now::timestamptz
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start >= sqlc.arg('from')::timestamptz
              AND s.bucket_start < @now::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start < LEAST(@outside_before::timestamptz, @now::timestamptz)) AS outside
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
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, @bucket_starts::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident
          AND s.bucket_start >= sqlc.arg('from')::timestamptz
          AND s.bucket_start < @now::timestamptz
          AND s.bucket_start < (@bucket_ends::timestamptz[])[w.ord]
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
    SELECT o.*,
           (sum(o.samples) OVER (PARTITION BY o.user_id, o.ident, o.wid, o.slot, o.w))::bigint AS total
    FROM cwo o
),
cwr AS (
    SELECT t.*,
           dense_rank() OVER (PARTITION BY t.user_id, t.ident
                              ORDER BY t.total DESC, t.wid COLLATE "C", t.slot COLLATE "C", t.w NULLS LAST) AS rnk
    FROM cwt t
),
cwm AS (
    SELECT r.*,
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
ORDER BY i.user_id, i.ident, i.rnk NULLS LAST;

-- name: AnalyticsAllCodexHeadroom :many
-- Issue #4894: the recorded Codex usage-limit history of the Capacity route, one row per (credential
-- identity (user_id, provider_account_id) with a sample in [from, now), kept window), with parallel
-- per-bucket arrays (ords is the 1-based route bucket index, the arrays are ordered by it). An
-- identity without any window (every sample is [] or carries only null windows) is one row with a
-- NULL window key and empty arrays. One scope-only row (NULL identity) carries history_start,
-- outside_calendar_samples and truncated when no identity qualifies, and every row repeats them.
-- Bucket membership, the loose primary-key scan of the identities, the three per-pair probes, the
-- rn <= 201 sentinel / rn <= 200 rule, the (user_id, identity) join key and the LATERAL per-pair
-- reads are those of AnalyticsOwnerAnthropicHeadroom (see there). A window is keyed by (bucket id,
-- slot, window seconds), slot primary for s1 and secondary for s2 of the stored projection; only
-- object windows count, and a NULL window length is a key value of its own: every grouping,
-- partition and join below treats NULL as equal to NULL. Per (identity, key, bucket): samples carrying
-- the window, the count of non-null used percent (reported, which decides not_reported in the
-- handler), the maximum used percent (0 when none is reported) and whether any reset is approximate.
-- Windows rank per identity by total samples descending, then bucket id (C collation), slot and window
-- seconds (NULL last); at most 8 are kept and window_total is the identity's distinct window count.
-- Aliases are the labels of the linked credentials of the account regardless of disabled_at,
-- default first, each with its disabled flag; deleted means no codex_provider_account row.
-- Every instant comes from the parameters.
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
              AND s.bucket_start < @now::timestamptz
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) AS first_sample,
           (SELECT s.bucket_start
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start >= sqlc.arg('from')::timestamptz
              AND s.bucket_start < @now::timestamptz
            -- Deliberate pull-up/hash fence, not redundant: the ORDER BY .. LIMIT 1 keeps this a per-pair
            -- probe of the primary key that stops at the first sample in the window, and keeps owner
            -- reads on that key (plan guard analytics_capacity_headroom_plan_livedb_test.go).
            ORDER BY s.user_id, s.provider_account_id, s.bucket_start
            LIMIT 1) IS NOT NULL AS in_window,
           (SELECT count(*)
            FROM codex_usage_samples s
            WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident
              AND s.bucket_start < LEAST(@outside_before::timestamptz, @now::timestamptz)) AS outside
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
        CROSS JOIN LATERAL (SELECT width_bucket(s.bucket_start, @bucket_starts::timestamptz[]) AS ord) w
        WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident
          AND s.bucket_start >= sqlc.arg('from')::timestamptz
          AND s.bucket_start < @now::timestamptz
          AND s.bucket_start < (@bucket_ends::timestamptz[])[w.ord]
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
    SELECT o.*,
           (sum(o.samples) OVER (PARTITION BY o.user_id, o.ident, o.wid, o.slot, o.w))::bigint AS total
    FROM cwo o
),
cwr AS (
    SELECT t.*,
           dense_rank() OVER (PARTITION BY t.user_id, t.ident
                              ORDER BY t.total DESC, t.wid COLLATE "C", t.slot COLLATE "C", t.w NULLS LAST) AS rnk
    FROM cwt t
),
cwm AS (
    SELECT r.*,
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
ORDER BY i.user_id, i.ident, i.rnk NULLS LAST;
