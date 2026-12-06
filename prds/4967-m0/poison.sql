-- Issue #4967 M1 prototype (part D1b): the poison fixtures. Non-normative prototype artifact.
--
--   proto.sh psql -d proto_poison -v action=install -v tierset=HQ -f - < rollup.sql
--   proto.sh psql -d proto_poison -f - < poison.sql
--
-- Runs in the second database (proto_poison), which holds no seed. Needs an installed tier set (any).
-- 1. an agreement battery: for every combination of w, p and rd values below, m0r.codex_windows(...).ok must equal
--    "the reader's three casts do not raise" (the reader = the oracle's cw expressions, run here as plain casts);
-- 2. per-case insert fixtures through the trigger: the insert never raises; a value the reader rejects (or an id
--    outside 1..99 bytes) leaves ready=false, poisoned=true, generation+1 and contributes nothing, every other
--    window of the same sample still counts; a clean row after the poison still increments;
-- 3. the pass finds the poison rows and keeps the state poisoned; after the poison rows are deleted, repair flips
--    the state back to ready; TRUNCATE empties the rollups of both providers.
\set ON_ERROR_STOP on
SET jit = off;
CREATE SCHEMA IF NOT EXISTS m0;

INSERT INTO users (id, email, password_hash) VALUES ('00000000-0000-4000-8000-0000000000a1', 'poison@e2e', 'x') ON CONFLICT DO NOTHING;
DROP SEQUENCE IF EXISTS m0.poison_seq;
CREATE SEQUENCE m0.poison_seq;
DROP TABLE IF EXISTS m0.poison_results;
CREATE TABLE m0.poison_results (n int, label text, expect_poison boolean, got_poison boolean, ready boolean, generation_delta bigint,
                                raised text, bad_id_rows bigint, good_id_rows bigint, verdict text);

-- ---- 1. the agreement battery ---------------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION m0.reader_raises(j jsonb) RETURNS boolean LANGUAGE plpgsql AS $$
BEGIN
    PERFORM (j ->> 'w')::numeric::bigint;
    PERFORM (j ->> 'p')::numeric;
    PERFORM COALESCE((j ->> 'rd')::boolean, false);
    RETURN false;
EXCEPTION WHEN OTHERS THEN
    RETURN true;
END
$$;

DO $battery$
DECLARE
    v_w jsonb[] := ARRAY['12', '"12"', '1.5', '-0.4', '9223372036854775807', '9223372036854775808', '"9223372036854775807.5"',
                         '"-9223372036854775808.4"', '-9223372036854775809', '"1e30"', '"NaN"', '"Infinity"', '"-Infinity"', '"abc"',
                         '""', '" 12 "', 'null', 'true', '{}', '[1]', '1e400', '0']::jsonb[];
    v_p jsonb[] := ARRAY['50', '"50"', '"abc"', 'null', '"NaN"', '"Infinity"', '{}', 'true', '1e400', '""', '-5', '"1e3"']::jsonb[];
    v_rd jsonb[] := ARRAY['true', 'false', '"yes"', '"y"', '"on"', '"1"', '"t"', '"TRUE"', '"maybe"', '"2"', '""', 'null', '1', '0', '{}']::jsonb[];
    w jsonb; p jsonb; rd jsonb; j jsonb; v_ok boolean; v_raises boolean;
    v_n int := 0; v_bad int := 0; v_poison int := 0;
BEGIN
    FOREACH w IN ARRAY v_w LOOP
        FOREACH p IN ARRAY v_p LOOP
            FOREACH rd IN ARRAY v_rd LOOP
                j := jsonb_build_object('w', w, 'p', p, 'rd', rd);
                v_raises := m0.reader_raises(j);
                SELECT x.ok INTO STRICT v_ok FROM m0r.codex_windows(jsonb_build_array(jsonb_build_object('id', 'bat', 's1', j))) x WHERE x.slot = 1;
                v_n := v_n + 1;
                IF v_ok = v_raises THEN
                    v_bad := v_bad + 1;
                    IF v_bad <= 5 THEN RAISE NOTICE 'DISAGREE on %: reader raises=%, ok=%', j, v_raises, v_ok; END IF;
                END IF;
                IF NOT v_ok THEN v_poison := v_poison + 1; END IF;
            END LOOP;
        END LOOP;
    END LOOP;
    IF v_bad > 0 THEN RAISE EXCEPTION 'BATTERY FAIL: % of % combinations disagree', v_bad, v_n; END IF;
    RAISE NOTICE 'BATTERY PASS: % w/p/rd combinations, the conversion agrees with the reader on all (% would raise, % would not)', v_n, v_poison, v_n - v_poison;
END
$battery$;

-- ---- 2. insert fixtures through the trigger -----------------------------------------------------------------------
-- Every case inserts one sample whose buckets are: the window under test (id = p_id || n, or exactly p_id when
-- p_exact, slot s1 = p_s1) and a second, valid window okpc<n>. Each case starts from ready=true, poisoned=false.
-- p_rows = the rollup rows (tier 1h) expected for the id under test: 1 when the window converts, 0 when it is
-- poison or skipped by the reader's filter.
CREATE OR REPLACE FUNCTION m0.poison_case(p_label text, p_id text, p_s1 jsonb, p_expect_poison boolean,
                                          p_exact boolean DEFAULT false, p_rows int DEFAULT NULL) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
    v_n int := nextval('m0.poison_seq');
    v_id text := CASE WHEN p_exact THEN p_id ELSE p_id || v_n END;
    v_want_rows int := COALESCE(p_rows, CASE WHEN p_expect_poison THEN 0 ELSE 1 END);
    v_g0 bigint; v_g1 bigint; v_ready boolean; v_poisoned boolean;
    v_bad bigint; v_good bigint; v_raised text := NULL; v_verdict text;
BEGIN
    UPDATE m0r.state SET ready = true, poisoned = false WHERE provider = 'codex';
    SELECT generation INTO v_g0 FROM m0r.state WHERE provider = 'codex';
    BEGIN
        INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
        VALUES ('00000000-0000-4000-8000-0000000000a1', '00000000-0000-4000-8000-0000000000b1',
                TIMESTAMPTZ '2026-11-10 00:00:00+00' + v_n * interval '5 minutes', 1, 1,
                jsonb_build_array(jsonb_build_object('id', v_id, 's1', p_s1),
                                  jsonb_build_object('id', 'okpc' || v_n, 's1', jsonb_build_object('p', 7, 'w', 18000, 'rd', false))));
    EXCEPTION WHEN OTHERS THEN
        v_raised := SQLSTATE || ' ' || SQLERRM;
    END;
    SELECT ready, poisoned, generation INTO v_ready, v_poisoned, v_g1 FROM m0r.state WHERE provider = 'codex';
    SELECT count(*) INTO v_bad FROM m0r.codex_1h WHERE window_id = v_id;
    SELECT count(*) INTO v_good FROM m0r.codex_1h WHERE window_id = 'okpc' || v_n AND samples = 1;
    v_verdict := CASE
        WHEN v_raised IS NOT NULL THEN 'FAIL (raised)'
        WHEN p_expect_poison AND v_poisoned AND NOT v_ready AND v_g1 = v_g0 + 1 AND v_bad = v_want_rows AND v_good = 1 THEN 'ok'
        WHEN NOT p_expect_poison AND NOT v_poisoned AND v_ready AND v_g1 = v_g0 AND v_bad = v_want_rows AND v_good = 1 THEN 'ok'
        ELSE 'FAIL' END;
    INSERT INTO m0.poison_results VALUES (v_n, p_label, p_expect_poison, v_poisoned, v_ready, v_g1 - v_g0, v_raised, v_bad, v_good, v_verdict);
END
$$;

SELECT m0.poison_case('clean window', 'ok', '{"p": 50, "w": 18000, "rd": false}', false);
SELECT m0.poison_case('w as the numeric string "12"', 'wstr', '{"p": 50, "w": "12", "rd": false}', false);
SELECT m0.poison_case('w fractional 1.5 (rounds to 2)', 'wfrac', '{"p": 50, "w": 1.5}', false);
SELECT m0.poison_case('w null', 'wnull', '{"p": 50, "w": null}', false);
SELECT m0.poison_case('rd as "yes" (a valid boolean text)', 'rdyes', '{"p": 50, "w": 18000, "rd": "yes"}', false);
SELECT m0.poison_case('p null, rd absent', 'pnull', '{"p": null, "w": 18000}', false);
SELECT m0.poison_case('id of exactly 99 bytes', repeat('x', 99), '{"p": 1, "w": 1}', false, true);
SELECT m0.poison_case('id of 99 bytes with 49 two-byte characters', repeat(chr(233), 49) || 'z', '{"p": 1, "w": 1}', false, true);
SELECT m0.poison_case('window not an object (s1 = 5), skipped by the reader', 'nobj', '5', false, false, 0);
SELECT m0.poison_case('w overflow (bigint + 1)', 'wov', '{"p": 50, "w": 9223372036854775808}', true);
SELECT m0.poison_case('w overflow as a string', 'wov2', '{"p": 50, "w": "1e30"}', true);
SELECT m0.poison_case('w NaN', 'wnan', '{"p": 50, "w": "NaN"}', true);
SELECT m0.poison_case('w not a number', 'wbad', '{"p": 50, "w": "abc"}', true);
SELECT m0.poison_case('rd invalid ("maybe")', 'rdbad', '{"p": 50, "w": 18000, "rd": "maybe"}', true);
SELECT m0.poison_case('p invalid ("abc")', 'pbad', '{"p": "abc", "w": 18000}', true);
SELECT m0.poison_case('p an object', 'pobj', '{"p": {}, "w": 18000}', true);
SELECT m0.poison_case('id of 100 bytes', repeat('y', 100), '{"p": 1, "w": 1}', true, true);
SELECT m0.poison_case('id of 50 two-byte characters (100 bytes)', repeat(chr(233), 50), '{"p": 1, "w": 1}', true, true);
SELECT m0.poison_case('empty id', '', '{"p": 1, "w": 1}', true, true);

SELECT n, label, expect_poison AS expect, got_poison AS got, ready, generation_delta AS gen_delta, COALESCE(raised, '') AS raised,
       bad_id_rows, good_id_rows, verdict
FROM m0.poison_results ORDER BY n;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM m0.poison_results WHERE verdict <> 'ok') THEN
        RAISE EXCEPTION 'POISON FIXTURES FAIL';
    END IF;
    RAISE NOTICE 'POISON INSERT FIXTURES PASS: % cases (no insert raised)', (SELECT count(*) FROM m0.poison_results);
END
$$;

-- a clean row after a poison still increments, and does not touch the state
UPDATE m0r.state SET ready = true, poisoned = false WHERE provider = 'codex';
SELECT m0.poison_case('poison again (rd invalid)', 'seqp', '{"p": 1, "w": 1, "rd": "nope"}', true);
DO $$
DECLARE
    v_g0 bigint; v_before bigint; v_after bigint; v_st record;
BEGIN
    SELECT generation INTO v_g0 FROM m0r.state WHERE provider = 'codex';
    SELECT COALESCE(sum(samples), 0) INTO v_before FROM m0r.codex_1h WHERE window_id = 'codex';
    INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
    VALUES ('00000000-0000-4000-8000-0000000000a1', '00000000-0000-4000-8000-0000000000b1', TIMESTAMPTZ '2026-11-11 00:00:00+00', 1, 1,
            jsonb_build_array(jsonb_build_object('id', 'codex', 's1', jsonb_build_object('p', 3, 'w', 18000, 'rd', false))));
    INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
    VALUES ('00000000-0000-4000-8000-0000000000a1', '00000000-0000-4000-8000-0000000000b1', TIMESTAMPTZ '2026-11-11 00:05:00+00', 1, 1,
            jsonb_build_array(jsonb_build_object('id', 'codex', 's1', jsonb_build_object('p', 9, 'w', 18000, 'rd', true))));
    SELECT COALESCE(sum(samples), 0) INTO v_after FROM m0r.codex_1h WHERE window_id = 'codex';
    SELECT * INTO v_st FROM m0r.state WHERE provider = 'codex';
    IF v_after <> v_before + 2 THEN RAISE EXCEPTION 'clean rows after a poison did not increment (% -> %)', v_before, v_after; END IF;
    IF v_st.ready OR NOT v_st.poisoned OR v_st.generation <> v_g0 THEN RAISE EXCEPTION 'clean rows changed the poisoned state: %', v_st; END IF;
    RAISE NOTICE 'OK: two clean rows after the poison incremented the rollup (% -> %); state still ready=false poisoned=true generation=%', v_before, v_after, v_st.generation;
END
$$;
SELECT * FROM m0r.verify() ORDER BY provider, tier;

-- ---- 3. the pass, the repair, TRUNCATE ------------------------------------------------------------------------------
CALL m0r.pass('codex');
SELECT provider, ready, poisoned, generation FROM m0r.state ORDER BY provider;
DO $$
DECLARE v_st record;
BEGIN
    SELECT * INTO v_st FROM m0r.state WHERE provider = 'codex';
    IF v_st.ready OR NOT v_st.poisoned THEN RAISE EXCEPTION 'the pass over poison rows left the state %', v_st; END IF;
    RAISE NOTICE 'OK: the pass found the poison rows and left ready=false poisoned=true (generation %)', v_st.generation;
END
$$;
-- delete every poison row (the ones with a case id in poison_results whose expect_poison is true), then repair
DELETE FROM codex_usage_samples s WHERE EXISTS (
    SELECT 1 FROM m0.poison_results r
    WHERE r.expect_poison AND s.observed_at = TIMESTAMPTZ '2026-11-10 00:00:00+00' + r.n * interval '5 minutes');
CALL m0r.repair('codex');
SELECT provider, ready, poisoned, generation FROM m0r.state ORDER BY provider;
SELECT * FROM m0r.verify() ORDER BY provider, tier;
DO $$
DECLARE v_st record;
BEGIN
    SELECT * INTO v_st FROM m0r.state WHERE provider = 'codex';
    IF NOT v_st.ready OR v_st.poisoned THEN RAISE EXCEPTION 'repair after deleting the poison rows left the state %', v_st; END IF;
    RAISE NOTICE 'OK: repair after the poison rows were deleted flipped the state back to ready=true poisoned=false (generation %)', v_st.generation;
END
$$;

INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
SELECT '00000000-0000-4000-8000-0000000000a1', '00000000-0000-4000-8000-0000000000c1', TIMESTAMPTZ '2026-11-10 00:00:00+00' + g * interval '5 minutes', 1, 'usage_endpoint', g % 100, g % 100
FROM generate_series(0, 50) g;
SELECT (SELECT count(*) FROM m0r.anthropic_1h) AS a_1h_before, (SELECT count(*) FROM m0r.codex_1h) AS c_1h_before;
TRUNCATE anthropic_usage_samples;
TRUNCATE codex_usage_samples;
DO $$
DECLARE v_t text; v_n bigint; v_all bigint := 0;
BEGIN
    FOR v_t IN SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
               WHERE n.nspname = 'm0r' AND c.relkind = 'r' AND c.relname ~ '^(anthropic|codex)_' LOOP
        EXECUTE format('SELECT count(*) FROM m0r.%I', v_t) INTO v_n;
        v_all := v_all + v_n;
    END LOOP;
    IF v_all <> 0 THEN RAISE EXCEPTION 'TRUNCATE left % rollup rows', v_all; END IF;
    RAISE NOTICE 'OK: TRUNCATE of both sample tables emptied every rollup table';
END
$$;
\echo 'POISON PASS'
