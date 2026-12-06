-- Issue #4967 M1 prototype (maintenance part): the tables of the copy runs, as markdown rows.
--   proto.sh psql -d proto_maint -At -v ON_ERROR_STOP=1 -v runs='^A_' -f - < maint_report.sql
-- runs is a regular expression over mb.res.run. Per (run, provider): attempts, inserting count and rows, p50 / p99 / max latency in
-- ms over the INSERTING copies only (percentile_cont, interpolated), the n = 0 copies split by cause (count, p99, max), the unknown
-- outcomes (settled by payload) and every error with its sqlstate. Then the self-check of the settlement method: every inserting
-- copy's row must match its own parameters (payload_match), and the designed n = 0 kinds must land in the expected class.
\set ON_ERROR_STOP on
\pset tuples_only on
\pset format unaligned
\echo '| run | provider | attempts | inserting | p50 ms | p99 ms | max ms | n=0 | unknown | errors |'
SELECT format('| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |', run, provider, count(*), count(*) FILTER (WHERE class = 'insert'),
       to_char(percentile_cont(0.5) WITHIN GROUP (ORDER BY lat_us) FILTER (WHERE class = 'insert') / 1000, 'FM990.000'),
       to_char(percentile_cont(0.99) WITHIN GROUP (ORDER BY lat_us) FILTER (WHERE class = 'insert') / 1000, 'FM990.000'),
       to_char(max(lat_us) FILTER (WHERE class = 'insert') / 1000.0, 'FM990.000'),
       count(*) FILTER (WHERE class LIKE 'n0%'), count(*) FILTER (WHERE class LIKE 'unknown%'),
       count(*) FILTER (WHERE class NOT IN ('insert', 'n0_conflict', 'n0_guard', 'unknown_committed', 'unknown_not_committed', 'unknown_unresolved')))
FROM mb.v_res WHERE run ~ :'runs' GROUP BY run, provider ORDER BY run, provider;
\echo 'n = 0 split (cause decided afterwards) and kind (designed or natural):'
SELECT format('| %s | %s | %s | %s | %s | %s | %s |', run, provider, class, kind, count(*),
       to_char(percentile_cont(0.99) WITHIN GROUP (ORDER BY lat_us) / 1000, 'FM990.000'), to_char(max(lat_us) / 1000.0, 'FM990.000'))
FROM mb.v_res WHERE run ~ :'runs' AND class LIKE 'n0%' GROUP BY run, provider, class, kind ORDER BY run, provider, class, kind;
\echo 'unknown outcomes and errors (class, outcome, sqlstate):'
SELECT format('| %s | %s | %s | %s | %s | %s | max %s ms |', run, provider, class, outcome, sqlstate, count(*), to_char(max(lat_us) / 1000.0, 'FM990.000'))
FROM mb.v_res WHERE run ~ :'runs' AND class NOT IN ('insert', 'n0_conflict', 'n0_guard') GROUP BY run, provider, class, outcome, sqlstate ORDER BY 1;
\echo 'self-check: inserting copies whose stored row does not match their own parameters (must be 0), designed kinds in an unexpected class, gauge writes that matched other than one row (expected only where the owner is deleted on purpose, S2):'
SELECT format('| %s | %s | insert rows without a payload match: %s | designed conflict not n0_conflict: %s | designed guard not n0_guard: %s | gauge write not matching one row: %s |', run, provider,
       count(*) FILTER (WHERE class = 'insert' AND NOT payload_match),
       count(*) FILTER (WHERE kind = 'conflict' AND class NOT IN ('n0_conflict', 'setup')),
       count(*) FILTER (WHERE kind = 'guard' AND class NOT IN ('n0_guard', 'n0_conflict', 'setup')),
       count(*) FILTER (WHERE gauge_rows NOT IN (-1, 1)))
FROM mb.v_res WHERE run ~ :'runs' GROUP BY run, provider ORDER BY run, provider;
\echo 'aggregate over every matched run, per provider (the sub-run as a whole): attempts, inserting, p50 / p99 / max over inserting copies, n = 0 (count, p99, max), unknown, errors (count, max ms):'
SELECT format('| %s | %s | %s | %s | %s | %s | %s | %s (p99 %s, max %s) | %s | %s (max %s) |', :'runs', provider, count(*), count(*) FILTER (WHERE class = 'insert'),
       to_char(percentile_cont(0.5) WITHIN GROUP (ORDER BY lat_us) FILTER (WHERE class = 'insert') / 1000, 'FM990.000'),
       to_char(percentile_cont(0.99) WITHIN GROUP (ORDER BY lat_us) FILTER (WHERE class = 'insert') / 1000, 'FM990.000'),
       to_char(max(lat_us) FILTER (WHERE class = 'insert') / 1000.0, 'FM990.000'),
       count(*) FILTER (WHERE class LIKE 'n0%'),
       to_char(percentile_cont(0.99) WITHIN GROUP (ORDER BY lat_us) FILTER (WHERE class LIKE 'n0%') / 1000, 'FM990.000'),
       to_char(max(lat_us) FILTER (WHERE class LIKE 'n0%') / 1000.0, 'FM990.000'),
       count(*) FILTER (WHERE class LIKE 'unknown%'),
       count(*) FILTER (WHERE class NOT IN ('insert', 'n0_conflict', 'n0_guard', 'unknown_committed', 'unknown_not_committed', 'unknown_unresolved')),
       to_char(max(lat_us) FILTER (WHERE class NOT IN ('insert', 'n0_conflict', 'n0_guard', 'unknown_committed', 'unknown_not_committed', 'unknown_unresolved')) / 1000.0, 'FM990.000'))
FROM mb.v_res WHERE run ~ :'runs' GROUP BY provider ORDER BY provider;
