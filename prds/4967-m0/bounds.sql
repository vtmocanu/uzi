-- Issue #4967 M1 prototype: the Capacity route calendar for one case, in SQL, so the compared statements can
-- be driven without the Go handler. Non-normative prototype artifact.
--
-- Replicates api/internal/analytics/calendar.go ComputeBounds (base SHA 6029060da) for the four windows:
--   * day windows 7d, 30d, 90d: n local-day buckets ending at today (the local date of now), bucket i
--     [local midnight of day i, local midnight of day i+1), the last one ends at now; from is the first
--     bucket's start; outside_before is -infinity (hevOutsideBefore);
--   * window=all: weekly buckets that start on the Monday of the history start date, width doubling in
--     weeks while span/(7*width)+1 exceeds maxBuckets (104), the last bucket ends at now; from is the
--     history start; outside_before is `from` (hevOutsideBefore).
--
-- LIMITATION: non-DST zones only. UTC, Asia/Kolkata (+05:30) and Asia/Kathmandu (+05:45) are the only zones M1 uses; with a DST zone a local
-- midnight can be skipped or repeated, which ComputeBounds handles (dayStart fallbacks) and this does not.
--
-- history_start for window=all: the prototype database has no runs, and the real route anchors the calendar on
-- the earliest run of the scope. The stand-in is the earliest sample of the scope across BOTH provider tables
-- (m0.scope_earliest); case_bounds then takes the Monday of its local date, like ComputeBounds does for an
-- earliest run. Admin scope = every user; owner scope = one user. An empty scope gives no buckets and
-- from = now (ComputeBounds's empty all-window).
CREATE SCHEMA IF NOT EXISTS m0;

DROP TYPE IF EXISTS m0.bounds_t CASCADE;
CREATE TYPE m0.bounds_t AS (
    from_ts        timestamptz,
    now_ts         timestamptz,
    outside_before timestamptz,
    bucket_starts  timestamptz[],
    bucket_ends    timestamptz[]
);

-- p_earliest is only read for window all (the history-start stand-in, any instant of the earliest local date).
CREATE OR REPLACE FUNCTION m0.case_bounds(p_now timestamptz, p_tz text, p_window text, p_earliest timestamptz DEFAULT NULL)
RETURNS m0.bounds_t LANGUAGE plpgsql STABLE AS $$
DECLARE
    v_today date := (p_now AT TIME ZONE p_tz)::date;
    v_n int;
    v_from_date date;
    v_hist date;
    v_ed date;
    v_span int;
    v_w int := 1;
    v_max constant int := 104;
    r m0.bounds_t;
BEGIN
    r.now_ts := p_now;
    IF p_window IN ('7d', '30d', '90d') THEN
        v_n := CASE p_window WHEN '7d' THEN 7 WHEN '30d' THEN 30 ELSE 90 END;
        v_from_date := v_today - (v_n - 1);
        r.bucket_starts := ARRAY(SELECT ((v_from_date + g)::timestamp AT TIME ZONE p_tz)
                                 FROM generate_series(0, v_n - 1) g ORDER BY g);
        r.bucket_ends := ARRAY(SELECT CASE WHEN g = v_n - 1 THEN p_now
                                           ELSE ((v_from_date + g + 1)::timestamp AT TIME ZONE p_tz) END
                               FROM generate_series(0, v_n - 1) g ORDER BY g);
        r.from_ts := r.bucket_starts[1];
        r.outside_before := '-infinity';
    ELSIF p_window = 'all' THEN
        IF p_earliest IS NULL THEN
            r.from_ts := p_now;
            r.bucket_starts := '{}';
            r.bucket_ends := '{}';
        ELSE
            v_ed := least((p_earliest AT TIME ZONE p_tz)::date, v_today);   -- clock skew clamp, as in Go
            v_hist := date_trunc('week', v_ed::timestamp)::date;            -- ISO Monday of that date
            v_span := v_today - v_hist;
            WHILE v_span / (7 * v_w) + 1 > v_max LOOP
                v_w := v_w * 2;
            END LOOP;
            v_n := v_span / (7 * v_w) + 1;
            r.bucket_starts := ARRAY(SELECT ((v_hist + g * v_w * 7)::timestamp AT TIME ZONE p_tz)
                                     FROM generate_series(0, v_n - 1) g ORDER BY g);
            r.bucket_ends := ARRAY(SELECT CASE WHEN g = v_n - 1 THEN p_now
                                               ELSE ((v_hist + (g + 1) * v_w * 7)::timestamp AT TIME ZONE p_tz) END
                                   FROM generate_series(0, v_n - 1) g ORDER BY g);
            r.from_ts := r.bucket_starts[1];
        END IF;
        r.outside_before := r.from_ts;
    ELSE
        RAISE EXCEPTION 'unknown window %', p_window;
    END IF;
    RETURN r;
END
$$;

-- The history-start stand-in: the earliest bucket_start of the scope across both provider tables.
CREATE OR REPLACE FUNCTION m0.scope_earliest(p_admin boolean, p_user uuid) RETURNS timestamptz
LANGUAGE sql STABLE AS $$
SELECT least((SELECT min(s.bucket_start) FROM anthropic_usage_samples s WHERE p_admin OR s.user_id = p_user),
             (SELECT min(s.bucket_start) FROM codex_usage_samples s WHERE p_admin OR s.user_id = p_user))
$$;

-- Structural invariants of a calendar: contiguous half-open buckets, the first starts at from, the last ends
-- at now, at most 104 buckets. Returns the number of buckets; raises on a violation.
CREATE OR REPLACE FUNCTION m0.check_bounds(b m0.bounds_t) RETURNS int LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
    n int := coalesce(cardinality(b.bucket_starts), 0);
    i int;
BEGIN
    IF n <> coalesce(cardinality(b.bucket_ends), 0) THEN RAISE EXCEPTION 'starts and ends differ in length'; END IF;
    IF n = 0 THEN RETURN 0; END IF;
    IF n > 104 THEN RAISE EXCEPTION 'more than 104 buckets: %', n; END IF;
    IF b.bucket_starts[1] <> b.from_ts THEN RAISE EXCEPTION 'first bucket does not start at from'; END IF;
    IF b.bucket_ends[n] <> b.now_ts THEN RAISE EXCEPTION 'last bucket does not end at now'; END IF;
    FOR i IN 1..n LOOP
        IF NOT (b.bucket_starts[i] < b.bucket_ends[i]) THEN RAISE EXCEPTION 'empty bucket %', i; END IF;
        IF i < n AND b.bucket_ends[i] <> b.bucket_starts[i + 1] THEN RAISE EXCEPTION 'gap after bucket %', i; END IF;
    END LOOP;
    RETURN n;
END
$$;
