-- Issue #4967 M1 prototype (part D1b): the trigger-path sanity for an installed rollup tier set.
-- Non-normative prototype artifact; it modifies the sample tables of the prototype database (inserts after the
-- seed clock, mid-grain and grain-sized deletes, a retention-style cutoff delete, two user cascades), so run it
-- after the first compare and compare again afterwards with an off-grid clock:
--   proto.sh psql -d proto -v ON_ERROR_STOP=1 -f - < trigger_path.sql
--   cat oracle.sql bounds.sql templates.sql candidate.sql compare.sql | proto.sh psql -d proto -v ON_ERROR_STOP=1 \
--       -v nows=2026-11-20T12:37:12Z,2026-11-20T13:07:12Z -v expect=168 -v relaxed=1 -v candidate=HQ -v tierset=HQ -f -
-- (nows needs expect = clocks x 84; relaxed=1 because this script deletes four fleet identities.)
-- After every step m0r.verify() recomputes every rollup of the installed tier set from raw and must find zero
-- differences in both directions. It is idempotent (a second tier set can run it on the already modified data).
-- The rollup state must be ready and not poisoned at the start and at the end (m0.assert_ready, templates.sql), and
-- m0r.pass must fail closed when its chunk transactions would not be READ COMMITTED (last step).
\set ON_ERROR_STOP on
SET jit = off;
SET statement_timeout = 0;

CREATE OR REPLACE FUNCTION m0.assert_rollup_clean(p_label text) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    v_bad bigint; v_rows bigint;
BEGIN
    SELECT COALESCE(sum(only_raw + only_rollup), 0), count(*) INTO v_bad, v_rows FROM m0r.verify();
    IF v_bad <> 0 THEN
        RAISE EXCEPTION 'rollup differs from raw after %: % differing rows', p_label, v_bad;
    END IF;
    RAISE NOTICE 'OK after %: rollup == raw (% tier checks, 0 differences; raw rows now claude %, codex %)', p_label, v_rows,
        (SELECT count(*) FROM anthropic_usage_samples), (SELECT count(*) FROM codex_usage_samples);
END
$$;

SELECT m0.assert_ready();
SELECT m0.assert_rollup_clean('start (after the pass)');

-- ---- 1. inserts after the seed clock: direct rows, ON CONFLICT DO NOTHING, 12:00 to 12:35 -------------------------
INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source,
    five_hour_pct, five_hour_resets_at, seven_day_pct, seven_day_resets_at)
SELECT i.user_id, i.id, TIMESTAMPTZ '2026-11-20 12:00:00+00' + g * interval '5 minutes' + ((i.n * 7 + g * 13) % 300) * interval '1 second',
       1, 'usage_endpoint',
       CASE WHEN (i.n + g) % 4 = 0 THEN NULL ELSE ((i.n * 3 + g * 5) % 101)::smallint END, NULL,
       ((i.n * 7 + g * 11) % 101)::smallint, NULL
FROM m0.ident i CROSS JOIN generate_series(0, 7) g
WHERE i.provider = 'claude' AND (i.n % 5 = 0 OR i.n >= 200 OR i.supp)
ON CONFLICT DO NOTHING;

INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
SELECT i.user_id, i.id, TIMESTAMPTZ '2026-11-20 12:00:00+00' + g * interval '5 minutes' + ((i.n * 11 + g * 17) % 300) * interval '1 second',
       1, 1,
       jsonb_build_array(
           jsonb_build_object('id', 'codex', 'a', true, 'l', false,
               's1', m0.cwin(0, i.n % 1000, g, 1800000000 + g * 300), 's2', m0.cwin(1, i.n % 1000, g, 1800000000 + g * 300)),
           jsonb_build_object('id', 'trig-new', 'a', true, 'l', false,
               's1', jsonb_build_object('p', (g * 7 + i.n) % 101, 'w', NULL, 'rd', true),
               's2', CASE WHEN g % 3 = 0 THEN NULL ELSE jsonb_build_object('p', NULL, 'w', 3600 * (1 + g % 2), 'rd', false) END),
           jsonb_build_object('id', 'codex_bengalfox', 'a', true, 'l', false,
               's1', m0.cwin(2, i.n % 1000, g, 1800000000 + g * 300)))
FROM m0.ident i CROSS JOIN generate_series(0, 7) g
WHERE i.provider = 'codex' AND (i.n % 5 = 0 OR i.n >= 200 OR i.supp)
ON CONFLICT DO NOTHING;
SELECT m0.assert_rollup_clean('direct inserts 12:00-12:35');

-- single-row statements, one trigger firing each, at awkward instants (a bucket boundary, the second before one)
DO $$
DECLARE
    v_u uuid; v_i uuid; k int;
BEGIN
    SELECT user_id, id INTO v_u, v_i FROM m0.ident WHERE provider = 'claude' AND n = 3;
    FOR k IN 0..5 LOOP
        INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
        VALUES (v_u, v_i, TIMESTAMPTZ '2026-11-20 12:35:00+00' + k * interval '4 minutes 59 seconds', 1, 'header_probe', 90 + k, 95 + k)
        ON CONFLICT DO NOTHING;
    END LOOP;
END
$$;
SELECT m0.assert_rollup_clean('single-row inserts');

-- ---- 2. mid-grain deletes, re-inserts that differ from the deleted rows ---------------------------------------------
DELETE FROM anthropic_usage_samples
WHERE bucket_start >= '2026-11-19 05:40:00+00' AND bucket_start < '2026-11-19 05:50:00+00'
  AND user_id IN (SELECT user_id FROM m0.ident WHERE provider = 'claude' AND n % 7 = 0 AND NOT supp);
DELETE FROM codex_usage_samples
WHERE bucket_start >= '2026-11-19 05:40:00+00' AND bucket_start < '2026-11-19 05:50:00+00'
  AND user_id IN (SELECT user_id FROM m0.ident WHERE provider = 'codex' AND n % 7 = 0 AND NOT supp);
SELECT m0.assert_rollup_clean('mid-grain delete 05:40-05:50');

INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
SELECT i.user_id, i.id, TIMESTAMPTZ '2026-11-19 05:41:07+00' + d * interval '5 minutes 23 seconds', 1, 'usage_endpoint',
       CASE WHEN d = 1 THEN NULL ELSE 99 - d END, 77 + d
FROM m0.ident i CROSS JOIN generate_series(0, 1) d
WHERE i.provider = 'claude' AND i.n % 7 = 0 AND NOT i.supp
ON CONFLICT DO NOTHING;
INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
SELECT i.user_id, i.id, TIMESTAMPTZ '2026-11-19 05:41:07+00' + d * interval '5 minutes 23 seconds', 1, 1,
       jsonb_build_array(jsonb_build_object('id', 'codex', 'a', true, 'l', false,
           's1', jsonb_build_object('p', 99 - d, 'w', 18000, 'rd', d = 0), 's2', jsonb_build_object('p', NULL, 'w', 604800)))
FROM m0.ident i CROSS JOIN generate_series(0, 1) d
WHERE i.provider = 'codex' AND i.n % 7 = 0 AND NOT i.supp
ON CONFLICT DO NOTHING;
SELECT m0.assert_rollup_clean('re-insert into the gap');

-- ---- 3. the Kolkata half-hour edge (18:30 UTC is local midnight) ---------------------------------------------------
DELETE FROM anthropic_usage_samples
WHERE bucket_start >= '2026-11-19 18:25:00+00' AND bucket_start < '2026-11-19 18:40:00+00'
  AND user_id IN (SELECT user_id FROM m0.ident WHERE provider = 'claude' AND n % 10 = 0 AND NOT supp);
DELETE FROM codex_usage_samples
WHERE bucket_start >= '2026-11-19 18:25:00+00' AND bucket_start < '2026-11-19 18:40:00+00'
  AND user_id IN (SELECT user_id FROM m0.ident WHERE provider = 'codex' AND n % 10 = 0 AND NOT supp);
SELECT m0.assert_rollup_clean('Kolkata-edge delete 18:25-18:40');
INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
SELECT i.user_id, i.id, TIMESTAMPTZ '2026-11-19 18:25:00+00' + d * interval '5 minutes', 1, 'usage_endpoint', 40 + d, 60 - d
FROM m0.ident i CROSS JOIN generate_series(0, 2) d
WHERE i.provider = 'claude' AND i.n % 10 = 0 AND NOT i.supp
ON CONFLICT DO NOTHING;
INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
SELECT i.user_id, i.id, TIMESTAMPTZ '2026-11-19 18:25:00+00' + d * interval '5 minutes', 1, 1,
       jsonb_build_array(jsonb_build_object('id', 'codex', 'a', true, 'l', false,
           's1', jsonb_build_object('p', 40 + d, 'w', 18000, 'rd', false), 's2', jsonb_build_object('p', 60 - d, 'w', 604800, 'rd', true)),
           jsonb_build_object('id', 'kolkata-edge', 'a', true, 'l', false, 's1', jsonb_build_object('p', d, 'w', NULL)))
FROM m0.ident i CROSS JOIN generate_series(0, 2) d
WHERE i.provider = 'codex' AND i.n % 10 = 0 AND NOT i.supp
ON CONFLICT DO NOTHING;
SELECT m0.assert_rollup_clean('Kolkata-edge re-insert');

-- ---- 4. a whole grain deleted (the keys reach zero) ------------------------------------------------------------------
DELETE FROM anthropic_usage_samples
WHERE bucket_start >= '2026-11-19 07:00:00+00' AND bucket_start < '2026-11-19 08:00:00+00'
  AND user_id IN (SELECT user_id FROM m0.ident WHERE provider = 'claude' AND n % 11 = 0 AND NOT supp);
DELETE FROM codex_usage_samples
WHERE bucket_start >= '2026-11-19 07:00:00+00' AND bucket_start < '2026-11-19 08:00:00+00'
  AND user_id IN (SELECT user_id FROM m0.ident WHERE provider = 'codex' AND n % 11 = 0 AND NOT supp);
SELECT m0.assert_rollup_clean('whole-grain delete 07:00-08:00');

-- ---- 5. a retention-style delete by bucket_start < cutoff, mid-grain ------------------------------------------------
DELETE FROM anthropic_usage_samples WHERE bucket_start < '2026-11-15 07:23:41+00';
DELETE FROM codex_usage_samples WHERE bucket_start < '2026-11-15 07:23:41+00';
SELECT m0.assert_rollup_clean('cutoff delete bucket_start < 2026-11-15 07:23:41');

-- ---- 6. user cascades: a throwaway user, then a fleet user other than evid-0001 / evid-0002 -----------------------
INSERT INTO users (id, email, password_hash) VALUES ('00000000-0000-4000-8000-000000000099', 'evid-0099@e2e', 'x')
ON CONFLICT DO NOTHING;
INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
SELECT '00000000-0000-4000-8000-000000000099', m0.uuid_v5('5b0c6a54-2d6e-4b1e-9a43-489400000001', 'throwaway-claude'),
       TIMESTAMPTZ '2026-11-19 20:00:00+00' + g * interval '7 minutes', 1, 'usage_endpoint', g % 101, (g * 3) % 101
FROM generate_series(0, 200) g ON CONFLICT DO NOTHING;
INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
SELECT '00000000-0000-4000-8000-000000000099', m0.uuid_v5('5b0c6a54-2d6e-4b1e-9a43-489400000001', 'throwaway-codex'),
       TIMESTAMPTZ '2026-11-19 20:00:00+00' + g * interval '7 minutes', 1, 1,
       jsonb_build_array(jsonb_build_object('id', 'codex', 'a', true, 'l', false,
           's1', m0.cwin(0, 5, g, 1800000000 + g * 300), 's2', m0.cwin(1, 5, g, 1800000000 + g * 300)))
FROM generate_series(0, 200) g ON CONFLICT DO NOTHING;
SELECT m0.assert_rollup_clean('throwaway user inserts');
DO $$
BEGIN
    IF (SELECT count(*) FROM m0r.anthropic_1h WHERE user_id = '00000000-0000-4000-8000-000000000099') = 0
       OR (SELECT count(*) FROM m0r.codex_1h WHERE user_id = '00000000-0000-4000-8000-000000000099') = 0 THEN
        RAISE EXCEPTION 'the throwaway user has no rollup rows before the cascade';
    END IF;
END
$$;
DELETE FROM users WHERE id = '00000000-0000-4000-8000-000000000099';
DO $$
DECLARE
    v_t text; v_n bigint; v_all bigint := 0;
BEGIN
    FOR v_t IN SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
               WHERE n.nspname = 'm0r' AND c.relkind = 'r' AND c.relname ~ '^(anthropic|codex)_' LOOP
        EXECUTE format('SELECT count(*) FROM m0r.%I WHERE user_id = ''00000000-0000-4000-8000-000000000099''', v_t) INTO v_n;
        v_all := v_all + v_n;
    END LOOP;
    IF v_all <> 0 OR EXISTS (SELECT 1 FROM anthropic_usage_samples WHERE user_id = '00000000-0000-4000-8000-000000000099')
       OR EXISTS (SELECT 1 FROM codex_usage_samples WHERE user_id = '00000000-0000-4000-8000-000000000099') THEN
        RAISE EXCEPTION 'rows of the deleted throwaway user are left (% rollup rows)', v_all;
    END IF;
END
$$;
SELECT m0.assert_rollup_clean('throwaway user cascade');

DELETE FROM users WHERE email = 'evid-0030@e2e';
SELECT m0.assert_rollup_clean('fleet user evid-0030 cascade');

-- ---- 7. UPDATE is rejected, and every trigger fails closed outside READ COMMITTED -------------------------------------
DO $$
BEGIN
    UPDATE anthropic_usage_samples SET five_hour_pct = 1 WHERE ctid = (SELECT ctid FROM anthropic_usage_samples LIMIT 1);
    RAISE EXCEPTION 'an UPDATE of a sample row was not rejected';
EXCEPTION WHEN feature_not_supported THEN
    RAISE NOTICE 'OK: UPDATE on anthropic_usage_samples rejected';
END
$$;
DO $$
BEGIN
    UPDATE codex_usage_samples SET buckets = '[]' WHERE ctid = (SELECT ctid FROM codex_usage_samples LIMIT 1);
    RAISE EXCEPTION 'an UPDATE of a sample row was not rejected';
EXCEPTION WHEN feature_not_supported THEN
    RAISE NOTICE 'OK: UPDATE on codex_usage_samples rejected';
END
$$;
BEGIN ISOLATION LEVEL REPEATABLE READ;
DO $$
BEGIN
    INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
    SELECT user_id, id, TIMESTAMPTZ '2026-11-20 12:50:00+00', 1, 'usage_endpoint', 1, 1 FROM m0.ident WHERE provider = 'claude' AND n = 0;
    RAISE EXCEPTION 'an INSERT under REPEATABLE READ did not fail closed';
EXCEPTION WHEN feature_not_supported THEN
    RAISE NOTICE 'OK: INSERT under REPEATABLE READ fails closed';
END
$$;
DO $$
BEGIN
    DELETE FROM codex_usage_samples WHERE bucket_start = '2026-11-20 12:00:00+00' AND user_id = (SELECT user_id FROM m0.ident WHERE provider = 'codex' AND n = 0);
    RAISE EXCEPTION 'a DELETE under REPEATABLE READ did not fail closed';
EXCEPTION WHEN feature_not_supported THEN
    RAISE NOTICE 'OK: DELETE under REPEATABLE READ fails closed';
END
$$;
ROLLBACK;
SELECT m0.assert_rollup_clean('the rejected statements');

-- ---- 8. m0r.pass fails closed when its chunk transactions would not be READ COMMITTED ---------------------------------
-- A session default of REPEATABLE READ makes every chunk transaction RR; the pass must raise (0A000) before it writes,
-- and the state must stay ready and the rollups clean. ON_ERROR_STOP is off for the one expected failure only.
\set ON_ERROR_STOP off
SET default_transaction_isolation = 'repeatable read';
CALL m0r.pass('anthropic');
\set pass_rr_failed :ERROR
\set pass_rr_sqlstate :SQLSTATE
RESET default_transaction_isolation;
\set ON_ERROR_STOP on
\if :pass_rr_failed
  \echo 'OK: m0r.pass under default_transaction_isolation = repeatable read failed closed (SQLSTATE' :pass_rr_sqlstate ')'
\else
  SELECT 1/0 AS m0r_pass_did_not_fail_closed;
\endif
SELECT (:'pass_rr_sqlstate' = '0A000') AS pass_rr_is_feature_not_supported \gset
\if :pass_rr_is_feature_not_supported
\else
  SELECT 1/0 AS m0r_pass_failed_for_another_reason;
\endif
SELECT m0.assert_ready();
SELECT m0.assert_rollup_clean('the fail-closed pass');

SELECT provider, ready, poisoned, generation FROM m0r.state ORDER BY provider;
\echo 'TRIGGER PATH PASS'
