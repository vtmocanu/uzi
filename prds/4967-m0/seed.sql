-- Issue #4967 M1 prototype: seeds the provider usage tables in the SHAPES of the #4894 harness
-- (api/internal/store/analytics_capacity_headroom_evidence_unit_test.go and
-- analytics_capacity_headroom_evidence_livedb_test.go, base 6029060da). Non-normative prototype artifact.
--
-- Run it into a migrated database (see README.md), for example:
--   ./proto.sh psql -d proto -v scale=0.02 -v now=2026-11-20T12:00:00Z -f - < seed.sql
--
-- Variables (psql -v):
--   scale  multiplies the days of every identity, days = max(1, round(base * scale)) like hevDays; default 1.
--          At scale 1 each provider table holds exactly 5,394,240 harness rows (hevFullRowsPerProvider).
--   now    the pinned clock, default 2026-11-20T12:00:00Z (the store seed's evNowRFC); every sample is on
--          the five-minute grid, strictly before it.
--
-- What it creates, all deterministic:
--   * users evid-0001@e2e .. evid-0051@e2e (the harness takes them from the store seed; here they are
--     inserted directly, ids are a name-based uuid, so owner ids and the identity order differ from a
--     harness run). The supplementary user evid-0060@e2e gets the lowest possible id (…0060), so its
--     identities sort first and are always among the 200 the statements keep;
--   * 200 fleet Claude and 200 Codex identities, four each for evid-0002 .. evid-0051, for round(90 * scale)
--     days, and the P4 owner evid-0001 with 2 Claude + 2 Codex identities for round(365 * scale) days,
--     samples time-major (ORDER BY bucket_start, user_id, identity), one day of grid points per
--     transaction; identity ids are the harness's (uuid v5 over its namespace, computed with pgcrypto);
--   * the harness metadata (hevEnsureMetadata): user_secrets anthropic_token rows, codex_provider_account,
--     codex_credential_state (linked) plus user_secrets codex_auth aliases, with the documented missing
--     and disabled subsets (Claude n%10=9 deleted and n%10=5 disabled; Codex n%10=9 no account, n%13=4
--     account without alias, n%10=5 disabled alias);
--   * a small SUPPLEMENTARY fixture on evid-0060@e2e (in all-users scope, in no owner case): one Codex
--     identity with 14 distinct window keys (15 in a window with an edge sample), nine of them with the
--     same sample total (rank ties) and more than the 8 the reader keeps, samples whose buckets are [], samples with null or missing
--     s1/s2, a non-string bucket id, one Codex identity that is all [] and one with only null windows,
--     one Claude identity, and samples exactly at every day-window `from` (UTC and Asia/Kolkata, 7d, 30d,
--     90d), exactly at the UTC Monday that window=all starts from, and exactly at `now` (the reader must
--     exclude the last). The supplementary rows are NOT part of the 5,394,240 per table; they are counted
--     separately and are about 0.01 percent of the full seed.
-- It truncates both sample tables first, so a second run replaces the first.
\set ON_ERROR_STOP on
\if :{?scale}
\else
  \set scale 1
\endif
\if :{?now}
\else
  \set now '2026-11-20T12:00:00Z'
\endif
SELECT set_config('m0.scale', :'scale', false) AS _a, set_config('m0.now', :'now', false) AS _b \gset
SET work_mem = '256MB';
SET jit = off;
SET statement_timeout = 0;

CREATE SCHEMA IF NOT EXISTS m0;

-- Name-based uuid v5 (RFC 4122), identical to the harness's uuid.NewSHA1(hevNS, name).
CREATE OR REPLACE FUNCTION m0.uuid_v5(ns uuid, nm text) RETURNS uuid LANGUAGE sql IMMUTABLE AS $$
SELECT encode(
         set_byte(set_byte(substring(h FROM 1 FOR 16), 6, (get_byte(h, 6) & 15) | 80), 8, (get_byte(h, 8) & 63) | 128),
         'hex')::uuid
FROM (SELECT digest(decode(replace(ns::text, '-', ''), 'hex') || convert_to(nm, 'UTF8'), 'sha1') AS h) s
$$;

-- hevCodexWindowSQL as a function: the stored-projection window {p, w, r, rd} of window wi (0 = "codex" s1,
-- 1 = "codex" s2, 2 = feature s1, 3 = feature s2) of identity n at grid point k; ep is the grid point's epoch.
CREATE OR REPLACE FUNCTION m0.cwin(wi int, n int, k int, ep bigint) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT jsonb_build_object(
    'p', CASE WHEN (n * 3 + k * 7 + wi * 11) % 20 = 0 THEN NULL ELSE (n * 5 + k / 6 + wi * 17 + k % 7) % 101 END,
    'w', CASE WHEN wi = 3 AND n = 1 AND k % 50 = 0 THEN NULL WHEN wi % 2 = 1 THEN 604800 ELSE 18000 END,
    'r', ep + CASE WHEN wi % 2 = 1 THEN 86400 + (k * 91 + n * 13 + wi * 5) % 500000
                   ELSE 3600 + (k * 37 + n * 101 + wi * 7) % 14400 END,
    'rd', (n + k * 3 + wi) % 10 = 0)
$$;

-- Supplementary fixture window object.
CREATE OR REPLACE FUNCTION m0.supw(k int, j int, w bigint) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT jsonb_build_object(
    'p', CASE WHEN (k + j) % 9 = 0 THEN NULL ELSE (k * 7 + j * 13) % 101 END,
    'w', w, 'r', 1800000000 + k * 60 + j, 'rd', (k + j) % 3 = 0)
$$;

-- ---- reset ---------------------------------------------------------------------------------------
TRUNCATE anthropic_usage_samples, codex_usage_samples;
DELETE FROM users WHERE email ~ '^evid-[0-9]{4}@e2e$';

-- ---- users ---------------------------------------------------------------------------------------
INSERT INTO users (id, email, password_hash)
SELECT CASE WHEN e = 'evid-0060@e2e' THEN '00000000-0000-4000-8000-000000000060'::uuid
            ELSE m0.uuid_v5('5b0c6a54-2d6e-4b1e-9a43-489400000002', e) END, e, 'x'
FROM (SELECT format('evid-%s@e2e', lpad(i::text, 4, '0')) AS e FROM generate_series(1, 51) i
      UNION ALL SELECT 'evid-0060@e2e') s;

-- ---- identity plan (hevPlanIdents + hevMeta) ------------------------------------------------------
DROP TABLE IF EXISTS m0.ident;
CREATE TABLE m0.ident (
    provider  text    NOT NULL,
    n         int     NOT NULL,
    id        uuid    NOT NULL,
    user_id   uuid    NOT NULL,
    email     text    NOT NULL,
    points    int     NOT NULL,   -- grid points back from the clock, one sample each (0 = supplementary)
    supp      boolean NOT NULL,
    deleted   boolean NOT NULL,   -- Claude: no user_secrets row; Codex: no codex_provider_account row
    disabled  boolean NOT NULL,
    label     text,               -- Claude token label, or the Codex alias label
    alias_id  uuid,               -- Codex alias secret (null when the account has no alias)
    PRIMARY KEY (provider, n)
);
INSERT INTO m0.ident
SELECT p.provider, g.n,
       m0.uuid_v5('5b0c6a54-2d6e-4b1e-9a43-489400000001', p.provider || ':' || g.n),
       u.id, u.email,
       288 * greatest(1, CASE WHEN g.n < 200 THEN round(90 * :scale::numeric)::int
                              ELSE round(365 * :scale::numeric)::int END),
       false,
       g.n % 10 = 9,
       CASE WHEN p.provider = 'claude' THEN g.n % 10 = 5
            ELSE g.n % 10 = 5 AND g.n % 13 <> 4 END,
       CASE WHEN p.provider = 'claude' AND g.n % 10 <> 9 THEN format('hev-claude-%s', lpad(g.n::text, 3, '0'))
            WHEN p.provider = 'codex' AND g.n % 10 <> 9 AND g.n % 13 <> 4 THEN format('hev-codex-%s', lpad(g.n::text, 3, '0')) END,
       CASE WHEN p.provider = 'codex' AND g.n % 10 <> 9 AND g.n % 13 <> 4
            THEN m0.uuid_v5('5b0c6a54-2d6e-4b1e-9a43-489400000001', 'codex-secret:' || g.n) END
FROM (VALUES ('claude'), ('codex')) p(provider)
CROSS JOIN generate_series(0, 201) g(n)
JOIN users u ON u.email = CASE WHEN g.n < 200 THEN format('evid-%s@e2e', lpad((2 + g.n / 4)::text, 4, '0'))
                               ELSE 'evid-0001@e2e' END;

-- Supplementary identities (user evid-0060@e2e), n >= 1000 so they never meet the harness's n: Claude 1000;
-- Codex 1000 many windows, 1001 all [], 1002 null windows.
INSERT INTO m0.ident
SELECT s.provider, s.n, m0.uuid_v5('5b0c6a54-2d6e-4b1e-9a43-489400000001', 'sup-' || s.provider || ':' || s.n),
       u.id, u.email, 0, true, s.deleted, false, s.label,
       CASE WHEN s.alias THEN m0.uuid_v5('5b0c6a54-2d6e-4b1e-9a43-489400000001', 'sup-codex-secret:' || s.n) END
FROM (VALUES ('claude', 1000, false, 'hevsup-claude-000', false),
             ('codex', 1000, false, 'hevsup-codex-000', true),
             ('codex', 1001, false, NULL, false),
             ('codex', 1002, true, NULL, false)) s(provider, n, deleted, label, alias)
JOIN users u ON u.email = 'evid-0060@e2e';

-- ---- harness metadata (hevEnsureMetadata) ---------------------------------------------------------
INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, disabled_at)
SELECT i.id, i.user_id, 'anthropic_token', i.label, false, '\x01'::bytea, 'master', CASE WHEN i.disabled THEN now() END
FROM m0.ident i WHERE i.provider = 'claude' AND i.label IS NOT NULL;

INSERT INTO codex_provider_account (id, user_id, provider_user_id, workspace_account_id, sealed_login, sealed_with)
SELECT i.id, i.user_id, 'hev-' || i.id::text, 'hev-' || i.id::text, '\x01'::bytea, 'master'
FROM m0.ident i WHERE i.provider = 'codex' AND NOT i.deleted;

INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, disabled_at)
SELECT i.alias_id, i.user_id, 'codex_auth', i.label, false, '\x01'::bytea, 'master', CASE WHEN i.disabled THEN now() END
FROM m0.ident i WHERE i.provider = 'codex' AND i.alias_id IS NOT NULL;

INSERT INTO codex_credential_state (user_secret_id, user_id, status, provider_account_id)
SELECT i.alias_id, i.user_id, 'linked', i.id FROM m0.ident i WHERE i.provider = 'codex' AND i.alias_id IS NOT NULL;

-- ---- samples (hevClaudeInsertSQL / hevCodexInsertSQL), one day of grid points per transaction -----------
-- A DO block that COMMITs between days: each day is its own transaction, like the harness's chunks.
DO $seed$
DECLARE
    v_now  timestamptz := current_setting('m0.now')::timestamptz;
    v_max  int;
    v_hi   int;
    v_lo   int;
    v_rows bigint;
    v_tot  bigint;
    v_n    int;
    v_t0   timestamptz;
    v_prov text;
BEGIN
    FOREACH v_prov IN ARRAY ARRAY['claude', 'codex'] LOOP
        SELECT max(points) INTO v_max FROM m0.ident WHERE provider = v_prov AND NOT supp;
        v_tot := 0; v_n := 0; v_t0 := clock_timestamp();
        FOR v_hi IN REVERSE v_max..1 BY 288 LOOP
            v_lo := greatest(1, v_hi - 287);
            IF v_prov = 'claude' THEN
                INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source,
                    five_hour_pct, five_hour_resets_at, seven_day_pct, seven_day_resets_at)
                SELECT q.user_id, q.ident, q.observed_at, q.rev, q.source, q.five, q.five_reset, q.seven, q.seven_reset
                FROM (
                    SELECT w.user_id AS user_id, w.id AS ident,
                           p.bs + ((w.n * 7 + p.k * 13) % 300) * interval '1 second' AS observed_at,
                           1 + w.n % 3 AS rev,
                           CASE WHEN (w.n + p.k) % 10 = 0 THEN 'header_probe' ELSE 'usage_endpoint' END AS source,
                           CASE WHEN (w.n + p.k * 3) % 20 = 0 THEN NULL ELSE ((w.n * 11 + p.k / 6 + p.k % 7) % 101)::smallint END AS five,
                           CASE WHEN (w.n + p.k * 3) % 20 = 0 THEN NULL
                                ELSE p.bs + (3600 + (p.k * 37 + w.n * 101) % 14400) * interval '1 second' END AS five_reset,
                           ((w.n * 7 + p.k / 12 + p.k % 5) % 101)::smallint AS seven,
                           p.bs + (86400 + (p.k * 91 + w.n * 13) % 500000) * interval '1 second' AS seven_reset,
                           p.bs AS bs
                    FROM m0.ident w
                    CROSS JOIN LATERAL (
                        SELECT g.k, v_now - g.k * interval '5 minutes' AS bs
                        FROM generate_series(v_lo, least(v_hi, w.points)) AS g(k)
                    ) p
                    WHERE w.provider = 'claude' AND NOT w.supp
                ) q
                ORDER BY q.bs, q.user_id, q.ident;
            ELSE
                INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation,
                    observed_credential_revision, buckets)
                SELECT q.user_id, q.ident, q.observed_at, q.gen, q.rev, q.buckets
                FROM (
                    SELECT w.user_id AS user_id, w.id AS ident,
                           p.bs + ((w.n * 11 + p.k * 17) % 300) * interval '1 second' AS observed_at,
                           1 AS gen, 1 AS rev,
                           jsonb_build_array(
                               jsonb_build_object('id', 'codex', 'a', true, 'l', false,
                                                  's1', m0.cwin(0, w.n, p.k, p.ep), 's2', m0.cwin(1, w.n, p.k, p.ep)),
                               jsonb_build_object('id', 'codex_bengalfox', 'a', true, 'l', false,
                                                  's1', m0.cwin(2, w.n, p.k, p.ep), 's2', m0.cwin(3, w.n, p.k, p.ep))) AS buckets,
                           p.bs AS bs
                    FROM m0.ident w
                    CROSS JOIN LATERAL (
                        SELECT g.k, v_now - g.k * interval '5 minutes' AS bs,
                               extract(epoch FROM v_now - g.k * interval '5 minutes')::bigint AS ep
                        FROM generate_series(v_lo, least(v_hi, w.points)) AS g(k)
                    ) p
                    WHERE w.provider = 'codex' AND NOT w.supp
                ) q
                ORDER BY q.bs, q.user_id, q.ident;
            END IF;
            GET DIAGNOSTICS v_rows = ROW_COUNT;
            v_tot := v_tot + v_rows;
            v_n := v_n + 1;
            COMMIT;
            IF v_n % 20 = 0 THEN
                RAISE NOTICE 'SEED % progress statements=% rows=% elapsed=%', v_prov, v_n, v_tot, clock_timestamp() - v_t0;
            END IF;
        END LOOP;
        RAISE NOTICE 'SEED % inserted rows=% statements=% wall=%', v_prov, v_tot, v_n, clock_timestamp() - v_t0;
    END LOOP;
END
$seed$;

-- ---- supplementary fixture (evid-0060@e2e) ---------------------------------------------------------
-- Edge instants: every day-window `from` for UTC and Asia/Kolkata and 7d/30d/90d, and `now` itself.
CREATE TEMP TABLE supp_edge (kind text PRIMARY KEY, ts timestamptz NOT NULL);
INSERT INTO supp_edge
SELECT format('from-%s-%sd', z.tz, w.n),
       ((:'now'::timestamptz AT TIME ZONE z.tz)::date - (w.n - 1))::timestamp AT TIME ZONE z.tz
FROM (VALUES ('UTC'), ('Asia/Kolkata')) z(tz) CROSS JOIN (VALUES (7), (30), (90)) w(n);
INSERT INTO supp_edge VALUES ('now', :'now'::timestamptz);
-- The UTC Monday that window=all starts from for the earliest sample overall (itself a sample). It is the
-- earliest instant in the tables, so the all-users window=all `from` equals this sample's bucket_start in
-- UTC. (Asia/Kolkata cannot be satisfied at the same time: its Monday instant precedes this one.)
INSERT INTO supp_edge
SELECT 'monday-utc',
       date_trunc('week', (least((SELECT min(bucket_start) FROM anthropic_usage_samples),
                                 (SELECT min(bucket_start) FROM codex_usage_samples),
                                 (SELECT min(ts) FROM supp_edge)) AT TIME ZONE 'UTC')) AT TIME ZONE 'UTC';

-- Claude: 40 dense grid points (five_hour_pct null on every sixth), plus one sample at every edge instant.
INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source,
    five_hour_pct, five_hour_resets_at, seven_day_pct, seven_day_resets_at)
SELECT i.user_id, i.id, d.ts, 1, 'usage_endpoint',
       CASE WHEN d.k % 6 = 0 THEN NULL ELSE (d.k * 5 % 101)::smallint END,
       CASE WHEN d.k % 6 = 0 THEN NULL ELSE d.ts + interval '3 hours' END,
       (d.k * 3 % 101)::smallint, d.ts + interval '2 days'
FROM m0.ident i
CROSS JOIN (SELECT k, :'now'::timestamptz - k * interval '5 minutes' AS ts FROM generate_series(1, 40) k
            UNION ALL SELECT 50, ts FROM supp_edge) d
WHERE i.provider = 'claude' AND i.supp
ON CONFLICT DO NOTHING;

-- Codex n=1000: 14 distinct window keys (sup-b1..sup-b7 with s1/s2, sup-b6 s2 also with a null length; the edge
-- samples add a sup-edge key to any window that contains one). Every
-- seventh grid point is []. The keys sup-b3, sup-b4, sup-b5 (both slots), sup-b2 primary and sup-b6 primary
-- all total 35 (a rank tie wider than the 8 kept); sup-b1 primary (s1 null on every fourth), sup-b2
-- secondary (JSON null on every fifth), sup-b6 secondary (null length on every fifth) and sup-b7 differ.
-- k=8 also carries a bucket whose id is a number (skipped by the reader). Edge samples carry one
-- sup-edge bucket: a sample at `now` must never show up in any result.
INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation,
    observed_credential_revision, buckets)
SELECT i.user_id, i.id, d.ts, 1, 1,
       CASE WHEN d.k % 7 = 0 THEN '[]'::jsonb
            WHEN d.k = 50 THEN jsonb_build_array(jsonb_build_object('id', e.edge_id, 'a', true, 'l', false,
                                                                      's1', m0.supw(1, 9, 18000), 's2', NULL))
            ELSE (SELECT coalesce(jsonb_agg(v.b ORDER BY v.ord), '[]'::jsonb) FROM (VALUES
                (1, jsonb_build_object('id', 'sup-b1', 'a', true, 'l', false,
                      's1', CASE WHEN d.k % 4 = 0 THEN NULL ELSE m0.supw(d.k, 1, 18000) END, 's2', m0.supw(d.k, 1, 604800))),
                (2, jsonb_build_object('id', 'sup-b2', 'a', true, 'l', false,
                      's1', m0.supw(d.k, 2, 18000), 's2', CASE WHEN d.k % 5 = 0 THEN NULL ELSE m0.supw(d.k, 2, 604800) END)),
                (3, jsonb_build_object('id', 'sup-b3', 'a', true, 'l', false,
                      's1', m0.supw(d.k, 3, 18000), 's2', m0.supw(d.k, 3, 604800))),
                (4, jsonb_build_object('id', 'sup-b4', 'a', true, 'l', false,
                      's1', m0.supw(d.k, 4, 18000), 's2', m0.supw(d.k, 4, 604800))),
                (5, jsonb_build_object('id', 'sup-b5', 'a', true, 'l', false,
                      's1', m0.supw(d.k, 5, 18000), 's2', m0.supw(d.k, 5, 604800))),
                (6, jsonb_build_object('id', 'sup-b6', 'a', true, 'l', false,
                      's1', m0.supw(d.k, 6, 18000), 's2', m0.supw(d.k, 6, CASE WHEN d.k % 5 = 0 THEN NULL::bigint ELSE 604800 END))),
                (7, CASE WHEN d.k % 2 = 0 THEN jsonb_build_object('id', 'sup-b7', 'a', true, 'l', false,
                      's1', m0.supw(d.k, 7, 18000)) END),
                (8, CASE WHEN d.k = 8 THEN jsonb_build_object('id', 7, 'a', true, 's1', m0.supw(d.k, 8, 18000)) END)
              ) v(ord, b) WHERE v.b IS NOT NULL)
       END
FROM m0.ident i
CROSS JOIN (SELECT k, :'now'::timestamptz - k * interval '5 minutes' AS ts, NULL::text AS kind FROM generate_series(1, 40) k
            UNION ALL SELECT 50, ts, kind FROM supp_edge) d
CROSS JOIN LATERAL (SELECT CASE WHEN d.kind = 'now' THEN 'sup-edge-now'
                                WHEN d.kind = 'monday-utc' THEN 'sup-edge-monday'
                                ELSE 'sup-edge-from' END AS edge_id) e
WHERE i.provider = 'codex' AND i.supp AND i.n = 1000
ON CONFLICT DO NOTHING;

-- Codex n=1001: every sample is [] (an identity with no window at all).
INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation,
    observed_credential_revision, buckets)
SELECT i.user_id, i.id, :'now'::timestamptz - k * interval '5 minutes', 1, 1, '[]'::jsonb
FROM m0.ident i CROSS JOIN generate_series(1, 5) k WHERE i.provider = 'codex' AND i.supp AND i.n = 1001;

-- Codex n=1002: windows that are all null (s1 and s2 JSON null) for k=1..5, keys absent for k=6..8.
INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation,
    observed_credential_revision, buckets)
SELECT i.user_id, i.id, :'now'::timestamptz - k * interval '5 minutes', 1, 1,
       CASE WHEN k <= 5 THEN jsonb_build_array(jsonb_build_object('id', 'sup-n', 'a', true, 'l', false, 's1', NULL, 's2', NULL))
            ELSE jsonb_build_array(jsonb_build_object('id', 'sup-n', 'a', true, 'l', false)) END
FROM m0.ident i CROSS JOIN generate_series(1, 8) k WHERE i.provider = 'codex' AND i.supp AND i.n = 1002;

-- The supplementary identities' metadata (Claude token, the 1000 account with an alias, the 1001 account
-- without one; 1002 has no account row, so it reads as deleted) came from the generic metadata inserts above,
-- because the supplementary identities are rows of m0.ident.

-- ---- verify and report -----------------------------------------------------------------------------
-- The harness rows (everything but the supplementary user) must equal the plan, and at scale 1 exactly
-- hevFullRowsPerProvider = 5,394,240 per table.
DO $chk$
DECLARE
    v_scale numeric := current_setting('m0.scale')::numeric;
    v_fd int := greatest(1, round(90 * v_scale)::int);
    v_td int := greatest(1, round(365 * v_scale)::int);
    v_want bigint := (200 * v_fd + 2 * v_td) * 288;
    v_sup uuid := (SELECT id FROM users WHERE email = 'evid-0060@e2e');
    v_c bigint;
    v_x bigint;
BEGIN
    SELECT count(*) INTO v_c FROM anthropic_usage_samples WHERE user_id <> v_sup;
    SELECT count(*) INTO v_x FROM codex_usage_samples WHERE user_id <> v_sup;
    RAISE NOTICE 'scale=% fleet_days=% top_days=% planned_rows_per_table=% claude_harness_rows=% codex_harness_rows=%',
        v_scale, v_fd, v_td, v_want, v_c, v_x;
    IF v_c <> v_want OR v_x <> v_want THEN
        RAISE EXCEPTION 'harness row counts differ from the plan (%, %, want %)', v_c, v_x, v_want;
    END IF;
    IF v_scale = 1 AND v_want <> 5394240 THEN
        RAISE EXCEPTION 'scale 1 plan is % rows, want 5394240', v_want;
    END IF;
END
$chk$;

VACUUM (ANALYZE) anthropic_usage_samples;
VACUUM (ANALYZE) codex_usage_samples;
ANALYZE users;
ANALYZE user_secrets;
ANALYZE codex_provider_account;
ANALYZE codex_credential_state;

SELECT 'anthropic_usage_samples' AS tbl,
       count(*) FILTER (WHERE user_id <> (SELECT id FROM users WHERE email = 'evid-0060@e2e')) AS harness_rows,
       count(*) FILTER (WHERE user_id = (SELECT id FROM users WHERE email = 'evid-0060@e2e')) AS supplementary_rows,
       count(*) AS total_rows,
       (SELECT count(*) FROM (SELECT DISTINCT user_id, user_secret_id FROM anthropic_usage_samples) d) AS identities,
       min(bucket_start) AS first_bucket, max(bucket_start) AS last_bucket
FROM anthropic_usage_samples
UNION ALL
SELECT 'codex_usage_samples',
       count(*) FILTER (WHERE user_id <> (SELECT id FROM users WHERE email = 'evid-0060@e2e')),
       count(*) FILTER (WHERE user_id = (SELECT id FROM users WHERE email = 'evid-0060@e2e')),
       count(*),
       (SELECT count(*) FROM (SELECT DISTINCT user_id, provider_account_id FROM codex_usage_samples) d),
       min(bucket_start), max(bucket_start)
FROM codex_usage_samples;

SELECT 'metadata' AS what,
       (SELECT count(*) FROM user_secrets WHERE kind = 'anthropic_token' AND label LIKE 'hev%') AS claude_tokens,
       (SELECT count(*) FROM user_secrets WHERE kind = 'anthropic_token' AND label LIKE 'hev%' AND disabled_at IS NOT NULL) AS claude_disabled,
       (SELECT count(*) FROM codex_provider_account WHERE provider_user_id LIKE 'hev-%') AS codex_accounts,
       (SELECT count(*) FROM user_secrets WHERE kind = 'codex_auth' AND label LIKE 'hev%') AS codex_aliases,
       (SELECT count(*) FROM user_secrets WHERE kind = 'codex_auth' AND label LIKE 'hev%' AND disabled_at IS NOT NULL) AS codex_aliases_disabled,
       (SELECT count(*) FROM codex_credential_state WHERE status = 'linked') AS codex_linked;

SELECT 'sizes' AS what, pg_size_pretty(pg_relation_size('anthropic_usage_samples')) AS claude_heap,
       pg_size_pretty(pg_relation_size('anthropic_usage_samples_pkey')) AS claude_pkey,
       pg_size_pretty(pg_relation_size('codex_usage_samples')) AS codex_heap,
       pg_size_pretty(pg_relation_size('codex_usage_samples_pkey')) AS codex_pkey;
