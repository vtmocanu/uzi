-- Issue #4967 M1 prototype (part D1b): the segmenter tiling test. Non-normative prototype artifact.
--
--   cat bounds.sql templates.sql segtest.sql | proto.sh psql -d proto -f -
--
-- For every scenario and every tier set (H = 3600; HQ = 3600,900; 6HQ = 21600,3600,900; round 3: 6H30 = 21600,3600,1800; 6H30Q = 21600,3600,1800,900) m0.segments_check asserts
-- that the segments tile every route bucket with no gap and no overlap, that tier segments sit on their grid, and
-- that every probe instant (segment edges +-1 microsecond, every distinct sample bucket_start of both tables) is
-- covered by exactly one segment when the oracle's predicate admits it and by none otherwise. Scenarios: the
-- 4 windows x 3 zones (UTC, Asia/Kolkata, Asia/Kathmandu) of compare.sql at several clocks (aligned, off-grid with
-- and without microseconds, the instant before a grid point, Kolkata midnight, and compare.sql's own clocks 11:52:30,
-- 09:37:30 and 18:29:59), and 40 pseudo-random contiguous bucket chains with second-precision
-- edges. It does not need the rollup tables.
\set ON_ERROR_STOP on
SET TimeZone = 'America/Los_Angeles';
DO $t$
DECLARE
    v_sets int[][] := ARRAY[ARRAY[3600, 0, 0, 0], ARRAY[3600, 900, 0, 0], ARRAY[21600, 3600, 900, 0], ARRAY[21600, 3600, 1800, 0], ARRAY[21600, 3600, 1800, 900]];
    v_set int[];
    v_nows timestamptz[] := ARRAY['2026-11-20 12:00:00+00', '2026-11-20 12:37:12+00', '2026-11-20 12:37:12.345678+00',
                                  '2026-11-20 13:00:00+00', '2026-11-20 12:14:59.999999+00', '2026-11-20 00:00:01+00',
                                  '2026-11-20 18:30:01+00', '2026-11-20 18:45:01+00', '2026-11-20 11:52:30+00',
                                  '2026-11-20 09:37:30+00', '2026-11-20 18:29:59+00']::timestamptz[];
    v_now timestamptz;
    v_tz text; v_win text;
    b m0.bounds_t;
    v_earliest timestamptz := m0.scope_earliest(true, NULL);
    v_total int := 0; v_n int := 0; v_segs int;
    v_tiers int[];
    v_starts timestamptz[]; v_ends timestamptz[]; v_pos timestamptz; v_len int; i int; j int;
BEGIN
    FOR j IN 1..5 LOOP
        v_tiers := ARRAY(SELECT x FROM unnest(v_sets[j:j][1:4]) x WHERE x > 0);
        FOREACH v_now IN ARRAY v_nows LOOP
            FOREACH v_tz IN ARRAY ARRAY['UTC', 'Asia/Kolkata', 'Asia/Kathmandu'] LOOP
                FOREACH v_win IN ARRAY ARRAY['7d', '30d', '90d', 'all'] LOOP
                    b := m0.case_bounds(v_now, v_tz, v_win, v_earliest);
                    PERFORM m0.check_bounds(b);
                    v_segs := m0.segments_check(b.from_ts, b.now_ts, b.bucket_starts, b.bucket_ends, v_tiers);
                    v_total := v_total + v_segs; v_n := v_n + 1;
                END LOOP;
            END LOOP;
        END LOOP;
        -- pseudo-random contiguous chains, second-precision edges, a random now inside or before the last bucket
        FOR i IN 1..40 LOOP
            v_pos := TIMESTAMPTZ '2026-11-13 00:00:00+00' + (abs(hashtext('s' || i)) % 90000) * interval '1 second';
            v_starts := '{}'; v_ends := '{}';
            FOR v_len IN 1..(3 + abs(hashtext('n' || i)) % 14) LOOP
                v_starts := v_starts || v_pos;
                v_pos := v_pos + (60 + abs(hashtext('l' || i || ':' || v_len)) % 200000) * interval '1 second';
                v_ends := v_ends || v_pos;
            END LOOP;
            v_now := v_ends[cardinality(v_ends)] - (abs(hashtext('t' || i)) % 90000) * interval '1 second';
            v_segs := m0.segments_check(v_starts[1], v_now, v_starts, v_ends, v_tiers);
            v_total := v_total + v_segs; v_n := v_n + 1;
        END LOOP;
    END LOOP;
    RAISE NOTICE 'SEGMENTER PASS: % scenarios (5 tier sets), % segments checked, no gap, no overlap, every probe covered exactly once', v_n, v_total;
END
$t$;
RESET TimeZone;
