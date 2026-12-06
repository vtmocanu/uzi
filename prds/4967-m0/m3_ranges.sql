SET TimeZone = 'UTC';
WITH z(zone) AS (VALUES ('UTC'), ('Asia/Kolkata'), ('Asia/Kathmandu')),
 t(name, tiers) AS (VALUES ('6HQ', ARRAY[21600,3600,900]), ('6H30', ARRAY[21600,3600,1800]), ('6H30Q', ARRAY[21600,3600,1800,900])),
 b AS (SELECT z.zone, t.name, t.tiers, m0.case_bounds(TIMESTAMPTZ '2026-11-20 12:00:00+00', z.zone, '90d', NULL) AS bb FROM z, t)
SELECT zone, name,
       cardinality((m2.seg_arrays((bb).from_ts, (bb).now_ts, (bb).bucket_starts, (bb).bucket_ends, tiers, 'ranges')).a1s) AS r_6h,
       cardinality((m2.seg_arrays((bb).from_ts, (bb).now_ts, (bb).bucket_starts, (bb).bucket_ends, tiers, 'ranges')).a2s) AS r_1h,
       cardinality((m2.seg_arrays((bb).from_ts, (bb).now_ts, (bb).bucket_starts, (bb).bucket_ends, tiers, 'ranges')).a3s) AS r_3rd,
       cardinality((m2.seg_arrays((bb).from_ts, (bb).now_ts, (bb).bucket_starts, (bb).bucket_ends, tiers, 'ranges')).a4s) AS r_4th,
       cardinality((m2.seg_arrays((bb).from_ts, (bb).now_ts, (bb).bucket_starts, (bb).bucket_ends, tiers, 'ranges')).a0s) AS r_raw
FROM b ORDER BY zone, name;
