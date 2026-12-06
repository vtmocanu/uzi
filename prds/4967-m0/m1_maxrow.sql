-- Issue #4967 M1 prototype (0.5-scale measurement, P3 diagnostic): the tuple-size limit of a covering index that includes
-- the Codex `buckets` column, over a fixture of the LARGEST ADMISSIBLE rows. Non-normative.
-- The row generator is the #4894 harness's (hevMaxRowIDLen / hevMaxRowBuckets / hevMaxRowInsert in
-- api/internal/store/analytics_capacity_headroom_evidence_livedb_test.go): 17 buckets, both windows, the longest uniform id
-- length (at most 99) that keeps octet_length(buckets::text) <= 4096 with worst-case digits, random ids and used percents
-- (resist compression). A separate table (LIKE codex_usage_samples), 100 rows = 10 accounts x 10 grid points, then
-- CREATE INDEX ... INCLUDE (buckets), inside a DO block so an error is reported as a line instead of ending the run.
\set ON_ERROR_STOP on
DROP SCHEMA IF EXISTS m1x CASCADE;
CREATE SCHEMA m1x;
CREATE TABLE m1x.maxrow (LIKE public.codex_usage_samples INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS);
CREATE FUNCTION m1x.buckets17(p_id text, p_p text, p_r text) RETURNS jsonb LANGUAGE plpgsql AS $$
DECLARE r jsonb;
BEGIN
    EXECUTE format($q$SELECT jsonb_agg(jsonb_build_object('id', lpad(to_hex(b), 2, '0') || %1$s, 'a', true, 'l', false,
                   's1', jsonb_build_object('p', %2$s, 'w', 18000, 'r', %3$s, 'rd', false),
                   's2', jsonb_build_object('p', %2$s, 'w', 604800, 'r', %3$s, 'rd', false)) ORDER BY b)
                   FROM generate_series(1, 17) b$q$, p_id, p_p, p_r) INTO r;
    RETURN r;
END
$$;
DO $m$
DECLARE l int; n int; idlen int; nn int;
BEGIN
    FOR l IN REVERSE 99..1 LOOP
        n := octet_length(m1x.buckets17(format('repeat(''x'', %s)', l - 2), '100', '1999999999')::text);
        IF n <= 4096 THEN idlen := l; nn := n; EXIT; END IF;
    END LOOP;
    IF idlen IS NULL THEN RAISE EXCEPTION 'no id length keeps the 17-bucket projection within 4096 bytes'; END IF;
    RAISE NOTICE 'MAXROW uniform_id_length=% worst_case_text_length=%', idlen, nn;
    PERFORM set_config('m1x.idlen', idlen::text, false);
END
$m$;
CREATE FUNCTION m1x.fill(p_tbl text, p_idexpr text) RETURNS void LANGUAGE plpgsql AS $f$
BEGIN
    EXECUTE format($q$INSERT INTO %1$s (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
        SELECT (SELECT id FROM users ORDER BY email LIMIT 1), a.id, '2026-11-20T12:00:00Z'::timestamptz - g.k * interval '5 minutes', 1, 1,
               m1x.buckets17(%2$L, '(floor(random() * 101))::int', '1700000000 + floor(random() * 299999999)::bigint')
        FROM generate_series(1, 10) g(k) CROSS JOIN (SELECT gen_random_uuid() AS id FROM generate_series(1, 10)) a$q$, p_tbl, p_idexpr);
END
$f$;
-- fixture 1: the harness's ids (hex of md5, random per bucket)
SELECT m1x.fill('m1x.maxrow', format('substr(md5(random()::text || b::text) || md5(random()::text || b::text) || md5(random()::text || b::text), 1, %s)', current_setting('m1x.idlen')::int - 2));
-- fixture 2 (extra): the same row shape with ids drawn uniformly from 62 alphanumerics, which compress far less than hex
CREATE TABLE m1x.maxrow_alnum (LIKE m1x.maxrow INCLUDING DEFAULTS INCLUDING GENERATED INCLUDING CONSTRAINTS);
SELECT m1x.fill('m1x.maxrow_alnum', format('(SELECT string_agg(substr(''ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789'', 1 + floor(random() * 62)::int, 1), '''') FROM generate_series(1, %s + b * 0))', current_setting('m1x.idlen')::int - 2));
SELECT 'maxrow' AS fixture, count(*) AS rows, min(octet_length(buckets::text)) AS text_min, round(avg(octet_length(buckets::text))) AS text_avg,
       max(octet_length(buckets::text)) AS text_max, round(avg(pg_column_size(buckets))) AS pg_column_size_avg,
       max(pg_column_size(buckets)) AS pg_column_size_max FROM m1x.maxrow
UNION ALL
SELECT 'maxrow_alnum', count(*), min(octet_length(buckets::text)), round(avg(octet_length(buckets::text))),
       max(octet_length(buckets::text)), round(avg(pg_column_size(buckets))), max(pg_column_size(buckets)) FROM m1x.maxrow_alnum;
CREATE UNIQUE INDEX maxrow_pk ON m1x.maxrow (user_id, provider_account_id, bucket_start);
DO $i$
DECLARE st text; msg text; t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['maxrow', 'maxrow_alnum'] LOOP
        BEGIN
            EXECUTE format('CREATE INDEX %1$s_cov ON m1x.%1$s (user_id, provider_account_id, bucket_start) INCLUDE (buckets)', t);
            RAISE NOTICE 'COVERING INDEX BUILD (%): succeeded (INCLUDE (buckets)); index size % B over 100 rows', t, pg_relation_size(format('m1x.%s_cov', t)::regclass);
        EXCEPTION WHEN OTHERS THEN
            GET STACKED DIAGNOSTICS st = RETURNED_SQLSTATE, msg = MESSAGE_TEXT;
            RAISE NOTICE 'COVERING INDEX BUILD (%): ERROR sqlstate=% message=%', t, st, msg;
        END;
    END LOOP;
    -- the failure mode of a row written after the covering index exists
    FOREACH t IN ARRAY ARRAY['maxrow', 'maxrow_alnum'] LOOP
        BEGIN
            EXECUTE format('CREATE TABLE m1x.%1$s_ins (LIKE m1x.%1$s INCLUDING DEFAULTS INCLUDING GENERATED)', t);
            EXECUTE format('CREATE INDEX %1$s_ins_cov ON m1x.%1$s_ins (user_id, provider_account_id, bucket_start) INCLUDE (buckets)', t);
            EXECUTE format('INSERT INTO m1x.%1$s_ins (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets) SELECT user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets FROM m1x.%1$s', t);
            RAISE NOTICE 'COVERING INDEX INSERT (%): succeeded for % rows', t, 100;
        EXCEPTION WHEN OTHERS THEN
            GET STACKED DIAGNOSTICS st = RETURNED_SQLSTATE, msg = MESSAGE_TEXT;
            RAISE NOTICE 'COVERING INDEX INSERT (%): ERROR sqlstate=% message=%', t, st, msg;
        END;
    END LOOP;
END
$i$;
SELECT pg_size_pretty(pg_table_size('m1x.maxrow')) AS heap_plus_toast, pg_size_pretty(pg_relation_size('m1x.maxrow_pk')) AS pk_index;
DROP SCHEMA m1x CASCADE;
