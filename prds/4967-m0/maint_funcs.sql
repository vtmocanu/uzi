-- Issue #4967 M1 prototype (maintenance part): the benchmark helpers of database proto_maint (schema mb). Non-normative prototype
-- artifact; prototype database only. Applied by maint_fixture.sql; idempotent (CREATE OR REPLACE, tables IF NOT EXISTS).
--   mb.ident   the fleet identities (provider anthropic|codex, n, id = token / account uuid, user_id, alias_id = the Codex alias secret)
--   mb.plan    one row per planned copy: the gauge values to write and the parameters of the real copy statement
--   mb.res     one row per executed copy (loaded from the driver's TSV by maint_run.sh)
\set ON_ERROR_STOP on
CREATE SCHEMA IF NOT EXISTS mb;

CREATE TABLE IF NOT EXISTS mb.ident (
    provider text NOT NULL, n int NOT NULL, id uuid NOT NULL, user_id uuid NOT NULL, alias_id uuid,
    kind text NOT NULL DEFAULT 'fleet',   -- fleet | victim | worst
    PRIMARY KEY (provider, n)
);
CREATE UNIQUE INDEX IF NOT EXISTS mb_ident_id ON mb.ident (provider, id);

CREATE TABLE IF NOT EXISTS mb.plan (
    run text NOT NULL, seq int NOT NULL, provider text NOT NULL, user_id uuid NOT NULL, ident uuid NOT NULL,
    observed_at timestamptz NOT NULL, bucket timestamptz NOT NULL, kind text NOT NULL,   -- ok | conflict | guard
    a_rev bigint, a_source text, a_five smallint, a_five_reset timestamptz, a_seven smallint, a_seven_reset timestamptz, gauge_rev bigint,
    c_gen bigint, c_credrev bigint, c_sig text, gauge_sig text, c_buckets jsonb, c_expected jsonb,
    PRIMARY KEY (run, provider, seq)
);
CREATE INDEX IF NOT EXISTS mb_plan_bucket ON mb.plan (provider, ident, bucket);

CREATE TABLE IF NOT EXISTS mb.res (
    run text NOT NULL, seq int NOT NULL, provider text NOT NULL, kind text NOT NULL, worker int NOT NULL, started_us bigint NOT NULL,
    lat_us bigint NOT NULL, outcome text NOT NULL, rowcount bigint NOT NULL, sqlstate text NOT NULL,
    PRIMARY KEY (run, provider, seq)
);
-- gauge_rows: the row count of the untimed gauge UPDATE before the copy (the driver's last TSV column); -1 = no gauge write (direct mode) or it failed.
ALTER TABLE mb.res ADD COLUMN IF NOT EXISTS gauge_rows int NOT NULL DEFAULT -1;

-- ---- Codex payloads --------------------------------------------------------------------------------------------------------

-- A window of the gauge's bucket JSON (the shape the reader and the copy statement parse).
CREATE OR REPLACE FUNCTION mb.cx_win(p numeric, w bigint, reset_at bigint, reset_after bigint) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT jsonb_strip_nulls(jsonb_build_object('used_percent', p, 'limit_window_seconds', w, 'reset_at', reset_at, 'reset_after_seconds', reset_after))
$$;

-- The gauge buckets of one reading: two buckets, the first with both windows (the secondary one resets after N seconds, which
-- the copy turns into an approximate reset), the second with a primary window only.
CREATE OR REPLACE FUNCTION mb.cx_gauge(p_n int, p_seq int, p_obs timestamptz) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT jsonb_build_array(
    jsonb_build_object('id', 'codex', 'display_name', 'Codex', 'allowed', true, 'limit_reached', false,
        'primary', mb.cx_win(((p_n * 7 + p_seq * 13) % 1000) / 10.0, 18000, extract(epoch FROM p_obs)::bigint + 3600 + (p_seq % 7) * 60, NULL),
        'secondary', mb.cx_win(((p_n * 3 + p_seq * 5) % 1000) / 10.0, 604800, NULL, 86400 + (p_seq % 11) * 60)),
    jsonb_build_object('id', 'codex_bengalfox', 'allowed', true, 'limit_reached', false,
        'primary', mb.cx_win(((p_n * 11 + p_seq * 17) % 1000) / 10.0, 18000, extract(epoch FROM p_obs)::bigint + 7200, NULL),
        'secondary', 'null'::jsonb))
$$;

-- The projection the copy statement stores for one window, and for a whole reading (computed independently of the statement,
-- the way the README's settlement of an unknown outcome needs it). Every inserting copy's stored buckets are compared with it.
CREATE OR REPLACE FUNCTION mb.cx_win_proj(j jsonb, p_last timestamptz) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT CASE WHEN jsonb_typeof(j) = 'object' THEN jsonb_build_object(
    'p', j -> 'used_percent',
    'w', j -> 'limit_window_seconds',
    'r', CASE WHEN jsonb_typeof(j -> 'reset_at') = 'number' THEN j -> 'reset_at'
              WHEN jsonb_typeof(j -> 'reset_after_seconds') = 'number'
                  THEN to_jsonb(floor(extract(epoch FROM p_last))::bigint + (j ->> 'reset_after_seconds')::numeric::bigint)
              ELSE 'null'::jsonb END,
    'rd', COALESCE(jsonb_typeof(j -> 'reset_at'), 'null') <> 'number' AND jsonb_typeof(j -> 'reset_after_seconds') = 'number')
    ELSE 'null'::jsonb END
$$;

CREATE OR REPLACE FUNCTION mb.cx_expected(p_g jsonb, p_last timestamptz) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT COALESCE(jsonb_agg(jsonb_build_object('id', e.v -> 'id', 'a', e.v -> 'allowed', 'l', e.v -> 'limit_reached',
                                             's1', mb.cx_win_proj(e.v -> 'primary', p_last), 's2', mb.cx_win_proj(e.v -> 'secondary', p_last))
                         ORDER BY e.ord), '[]'::jsonb)
FROM jsonb_array_elements(p_g) WITH ORDINALITY e(v, ord)
$$;

-- The stored form of the seeded history rows of a fleet identity (two buckets, like seed.sql) and of the 17-bucket fixture.
CREATE OR REPLACE FUNCTION mb.cx_stored(p_n int, p_k int, p_bs timestamptz) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT mb.cx_expected(mb.cx_gauge(p_n, p_k, p_bs), p_bs)
$$;

CREATE OR REPLACE FUNCTION mb.cx_stored17(p_k int, p_bs timestamptz) RETURNS jsonb LANGUAGE sql IMMUTABLE AS $$
SELECT jsonb_agg(jsonb_build_object('id', 'bkt-' || lpad(j::text, 2, '0'), 'a', true, 'l', false,
    's1', jsonb_build_object('p', ((p_k * 7 + j * 3) % 1000) / 10.0, 'w', 18000, 'r', extract(epoch FROM p_bs)::bigint + 3600 + j, 'rd', false),
    's2', jsonb_build_object('p', ((p_k * 5 + j * 11) % 1000) / 10.0, 'w', 604800, 'r', extract(epoch FROM p_bs)::bigint + 86400 + j, 'rd', false))
    ORDER BY j)
FROM generate_series(1, 17) j
$$;

-- ---- the plan --------------------------------------------------------------------------------------------------------------
-- mb.make_plan(run, provider, items, idents, lo, hi_off, hi_abs, conflict_every, guard_every): up to p_items copies, each on a
-- distinct (identity, 5 minute bucket) that has no sample row yet and was never planned before (in any run), with an observed_at
-- that is admissible NOW (database clock: newer than p_lo ago ... older than the real 1 hour limit, and earlier than p_hi_off
-- ahead (the real limit is 15 minutes) and, when given, earlier than p_hi_abs). Items are ordered by the identity's rank of
-- bucket (oldest bucket of every identity first) so the soonest-to-expire buckets run first and two items of one identity are
-- never close together. Every p_conflict_every-th item is a designed CONFLICT (its bucket gets a direct row first) and every
-- p_guard_every-th a designed GUARD miss (the copy carries a stale enablement revision / signature): both are n = 0 by design.
CREATE OR REPLACE FUNCTION mb.make_plan(p_run text, p_provider text, p_items int, p_idents uuid[] DEFAULT NULL,
    p_lo interval DEFAULT '55 minutes', p_hi_off interval DEFAULT '10 minutes', p_hi_abs timestamptz DEFAULT NULL,
    p_conflict_every int DEFAULT 0, p_guard_every int DEFAULT 0) RETURNS int
LANGUAGE plpgsql AS $$
DECLARE
    v_now timestamptz := clock_timestamp(); v_n int;
    c_o constant timestamptz := TIMESTAMPTZ '2000-01-01 00:00:00+00';
BEGIN
    IF p_provider NOT IN ('anthropic', 'codex') THEN RAISE EXCEPTION 'provider %', p_provider; END IF;
    IF p_lo > interval '58 minutes' OR p_hi_off > interval '14 minutes' THEN RAISE EXCEPTION 'window wider than the admission window'; END IF;
    INSERT INTO mb.plan (run, seq, provider, user_id, ident, observed_at, bucket, kind, a_rev, a_source, a_five, a_five_reset, a_seven,
                         a_seven_reset, gauge_rev, c_gen, c_credrev, c_sig, gauge_sig, c_buckets, c_expected)
    SELECT p_run, q.seq, p_provider, q.user_id, q.ident, q.obs, q.bs, q.kind,
           CASE WHEN p_provider = 'anthropic' THEN CASE WHEN q.kind = 'guard' THEN 2 ELSE 1 END END,
           CASE WHEN p_provider = 'anthropic' THEN CASE WHEN q.seq % 10 = 0 THEN 'header_probe' ELSE 'usage_endpoint' END END,
           CASE WHEN p_provider = 'anthropic' AND q.seq % 20 <> 0 THEN ((q.n * 11 + q.seq) % 101)::smallint END,
           CASE WHEN p_provider = 'anthropic' AND q.seq % 20 <> 0 THEN q.obs + interval '2 hours' END,
           CASE WHEN p_provider = 'anthropic' THEN ((q.n * 7 + q.seq) % 101)::smallint END,
           CASE WHEN p_provider = 'anthropic' THEN q.obs + interval '3 days' END,
           CASE WHEN p_provider = 'anthropic' THEN 1 END,
           CASE WHEN p_provider = 'codex' THEN 1 END, CASE WHEN p_provider = 'codex' THEN 1 END,
           CASE WHEN p_provider = 'codex' THEN CASE WHEN q.kind = 'guard' THEN 'stale' ELSE q.alias_id::text || ':1' END END,
           CASE WHEN p_provider = 'codex' THEN q.alias_id::text || ':1' END,
           CASE WHEN p_provider = 'codex' THEN mb.cx_gauge(q.n, q.seq, q.obs) END,
           CASE WHEN p_provider = 'codex' THEN mb.cx_expected(mb.cx_gauge(q.n, q.seq, q.obs), q.obs) END
    FROM (
        SELECT c.*, (row_number() OVER (ORDER BY c.r, hashtext(c.ident::text || c.r::text)))::int AS seq,
               CASE WHEN p_conflict_every > 0 AND (row_number() OVER (ORDER BY c.r, hashtext(c.ident::text || c.r::text))) % p_conflict_every = 0 THEN 'conflict'
                    WHEN p_guard_every > 0 AND (row_number() OVER (ORDER BY c.r, hashtext(c.ident::text || c.r::text))) % p_guard_every = 1 THEN 'guard'
                    ELSE 'ok' END AS kind
        FROM (
            SELECT k.*, row_number() OVER (PARTITION BY k.ident ORDER BY k.bs) AS r
            FROM (
                SELECT i.n, i.id AS ident, i.user_id, i.alias_id, b.bs,
                       b.bs + (20 + (abs(hashtext(i.id::text)) % 200)) * interval '1 second' AS obs
                FROM mb.ident i
                CROSS JOIN LATERAL generate_series(date_bin(interval '5 minutes', v_now - p_lo, c_o), date_bin(interval '5 minutes', v_now + p_hi_off, c_o),
                                                   interval '5 minutes') b(bs)
                WHERE i.provider = p_provider AND (i.id = ANY (p_idents) OR (p_idents IS NULL AND i.kind = 'fleet'))
            ) k
            WHERE k.obs > v_now - p_lo AND k.obs < v_now + p_hi_off AND (p_hi_abs IS NULL OR k.obs < p_hi_abs)
              AND NOT EXISTS (SELECT 1 FROM mb.plan p WHERE p.provider = p_provider AND p.ident = k.ident AND p.bucket = k.bs)
              AND (p_provider <> 'anthropic' OR NOT EXISTS (SELECT 1 FROM anthropic_usage_samples s WHERE s.user_id = k.user_id AND s.user_secret_id = k.ident AND s.bucket_start = k.bs))
              AND (p_provider <> 'codex' OR NOT EXISTS (SELECT 1 FROM codex_usage_samples s WHERE s.user_id = k.user_id AND s.provider_account_id = k.ident AND s.bucket_start = k.bs))
        ) c
    ) q
    WHERE q.seq <= p_items;
    GET DIAGNOSTICS v_n = ROW_COUNT;
    RETURN v_n;
END
$$;

-- ---- fixtures of identities ------------------------------------------------------------------------------------------------
-- mb.mk_identities(kind, tag, n_users, per_user, hist_hours, hist_end): users, tokens / accounts / aliases, gauge rows (fresh) and
-- hist_hours of five minute raw history ending at hist_end for every identity of both providers. Returns the number of identities
-- of one provider. Direct INSERTs: when the rollup triggers are installed they maintain the rollups, otherwise a pass builds them.
CREATE OR REPLACE FUNCTION mb.mk_identities(p_kind text, p_tag text, p_users int, p_per int, p_hours int, p_end timestamptz) RETURNS int
LANGUAGE plpgsql AS $$
DECLARE v_base int; v_cnt int;
BEGIN
    SELECT COALESCE(max(n), -1) + 1 INTO v_base FROM mb.ident;
    INSERT INTO users (id, email, password_hash)
    SELECT md5('mb-user-' || p_tag || u)::uuid, format('mb-%s-%s@e2e', p_tag, lpad(u::text, 4, '0')), 'x' FROM generate_series(1, p_users) u;
    INSERT INTO mb.ident (provider, n, id, user_id, alias_id, kind)
    SELECT pr.provider, v_base + (u - 1) * p_per + j, md5('mb-' || pr.provider || '-' || p_tag || '-' || ((u - 1) * p_per + j))::uuid,
           md5('mb-user-' || p_tag || u)::uuid, CASE WHEN pr.provider = 'codex' THEN md5('mb-alias-' || p_tag || '-' || ((u - 1) * p_per + j))::uuid END, p_kind
    FROM (VALUES ('anthropic'), ('codex')) pr(provider) CROSS JOIN generate_series(1, p_users) u CROSS JOIN generate_series(0, p_per - 1) j;
    GET DIAGNOSTICS v_cnt = ROW_COUNT;
    -- Claude tokens (enabled, enablement_rev 1) and their gauge rows
    INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, enablement_rev)
    SELECT i.id, i.user_id, 'anthropic_token', 'mb-a-' || i.n, false, '\x01'::bytea, 'master', 1
    FROM mb.ident i WHERE i.provider = 'anthropic' AND i.n >= v_base AND i.kind = p_kind;
    INSERT INTO anthropic_rate_limits (user_secret_id, user_id, five_hour_pct, five_hour_resets_at, seven_day_pct, seven_day_resets_at, source, synced_at, enablement_rev)
    SELECT i.id, i.user_id, 10, p_end + interval '2 hours', 20, p_end + interval '3 days', 'usage_endpoint', p_end, 1
    FROM mb.ident i WHERE i.provider = 'anthropic' AND i.n >= v_base AND i.kind = p_kind;
    -- Codex accounts at generation 1 / credential revision 1, one linked enabled alias each, and their gauge rows
    INSERT INTO codex_provider_account (id, user_id, provider_user_id, workspace_account_id, sealed_login, sealed_with, generation, credential_revision)
    SELECT i.id, i.user_id, 'mb-' || i.id::text, 'mb-' || i.id::text, '\x01'::bytea, 'master', 1, 1
    FROM mb.ident i WHERE i.provider = 'codex' AND i.n >= v_base AND i.kind = p_kind;
    INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, enablement_rev)
    SELECT i.alias_id, i.user_id, 'codex_auth', 'mb-c-' || i.n, false, '\x01'::bytea, 'master', 1
    FROM mb.ident i WHERE i.provider = 'codex' AND i.n >= v_base AND i.kind = p_kind;
    INSERT INTO codex_credential_state (user_secret_id, user_id, status, provider_account_id)
    SELECT i.alias_id, i.user_id, 'linked', i.id FROM mb.ident i WHERE i.provider = 'codex' AND i.n >= v_base AND i.kind = p_kind;
    INSERT INTO codex_account_rate_limits (user_id, provider_account_id, buckets, observed_generation, observed_credential_revision, last_success_at,
                                           last_attempt_at, attempt_status, enablement_sig)
    SELECT i.user_id, i.id, mb.cx_gauge(i.n, 0, p_end), 1, 1, p_end, p_end, 'ok', i.alias_id::text || ':1'
    FROM mb.ident i WHERE i.provider = 'codex' AND i.n >= v_base AND i.kind = p_kind;
    -- raw history, bucket by bucket ascending (index locality)
    INSERT INTO anthropic_usage_samples (user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, five_hour_resets_at, seven_day_pct, seven_day_resets_at)
    SELECT i.user_id, i.id, b.bs + ((i.n * 7 + b.k * 13) % 250 + 10) * interval '1 second', 1,
           CASE WHEN (i.n + b.k) % 10 = 0 THEN 'header_probe' ELSE 'usage_endpoint' END,
           ((i.n * 11 + b.k / 6 + b.k % 7) % 101)::smallint, b.bs + interval '3 hours', ((i.n * 7 + b.k / 12 + b.k % 5) % 101)::smallint, b.bs + interval '2 days'
    FROM mb.ident i
    CROSS JOIN LATERAL (SELECT k, p_end - k * interval '5 minutes' AS bs FROM generate_series(0, p_hours * 12 - 1) k) b
    WHERE i.provider = 'anthropic' AND i.n >= v_base AND i.kind = p_kind
    ORDER BY b.bs, i.user_id, i.id;
    INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
    SELECT i.user_id, i.id, b.bs + ((i.n * 11 + b.k * 17) % 250 + 10) * interval '1 second', 1, 1, mb.cx_stored(i.n, b.k, b.bs)
    FROM mb.ident i
    CROSS JOIN LATERAL (SELECT k, p_end - k * interval '5 minutes' AS bs FROM generate_series(0, p_hours * 12 - 1) k) b
    WHERE i.provider = 'codex' AND i.n >= v_base AND i.kind = p_kind
    ORDER BY b.bs, i.user_id, i.id;
    RETURN v_cnt / 2;
END
$$;

-- The worst-case chunk fixture: one user, one Codex account whose raw rows carry 17 buckets (two windows each), p_hours of history
-- ending at p_end. (A day chunk of it has 288 rows and 17 x 2 window keys per grain.)
CREATE OR REPLACE FUNCTION mb.mk_worst(p_hours int, p_end timestamptz) RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE v_u uuid := md5('mb-worst-user')::uuid; v_a uuid := md5('mb-worst-account')::uuid; v_s uuid := md5('mb-worst-alias')::uuid; v_n int;
BEGIN
    SELECT COALESCE(max(n), -1) + 1 INTO v_n FROM mb.ident;
    INSERT INTO users (id, email, password_hash) VALUES (v_u, 'mb-worst@e2e', 'x');
    INSERT INTO mb.ident (provider, n, id, user_id, alias_id, kind) VALUES ('codex', v_n, v_a, v_u, v_s, 'worst');
    INSERT INTO codex_provider_account (id, user_id, provider_user_id, workspace_account_id, sealed_login, sealed_with, generation, credential_revision)
    VALUES (v_a, v_u, 'mb-worst', 'mb-worst', '\x01'::bytea, 'master', 1, 1);
    INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, enablement_rev) VALUES (v_s, v_u, 'codex_auth', 'mb-worst', false, '\x01'::bytea, 'master', 1);
    INSERT INTO codex_credential_state (user_secret_id, user_id, status, provider_account_id) VALUES (v_s, v_u, 'linked', v_a);
    INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
    SELECT v_u, v_a, b.bs + interval '30 seconds', 1, 1, mb.cx_stored17(b.k, b.bs)
    FROM (SELECT k, p_end - k * interval '5 minutes' AS bs FROM generate_series(0, p_hours * 12 - 1) k) b ORDER BY b.bs;
    RETURN v_a;
END
$$;

-- A SET of worst-case Codex identities for the contended chunk-replacement sub-run: one user, p_n accounts (each with its alias, linked credential state
-- and a fresh gauge row, so the real copy statement's guard passes), every account carrying p_hours of five minute raw history ending at p_end whose rows
-- have 17 buckets (two windows each). kind = 'worst'; the user id derives from p_tag. Returns the number of accounts.
CREATE OR REPLACE FUNCTION mb.mk_worst_set(p_tag text, p_n int, p_hours int, p_end timestamptz) RETURNS int LANGUAGE plpgsql AS $$
DECLARE v_u uuid := md5('mb-worstset-user-' || p_tag)::uuid; v_base int;
BEGIN
    SELECT COALESCE(max(n), -1) + 1 INTO v_base FROM mb.ident;
    INSERT INTO users (id, email, password_hash) VALUES (v_u, 'mb-worstset-' || p_tag || '@e2e', 'x');
    INSERT INTO mb.ident (provider, n, id, user_id, alias_id, kind)
    SELECT 'codex', v_base + j, md5('mb-worstset-acct-' || p_tag || j)::uuid, v_u, md5('mb-worstset-alias-' || p_tag || j)::uuid, 'worst' FROM generate_series(0, p_n - 1) j;
    INSERT INTO codex_provider_account (id, user_id, provider_user_id, workspace_account_id, sealed_login, sealed_with, generation, credential_revision)
    SELECT i.id, i.user_id, 'mb-' || i.id::text, 'mb-' || i.id::text, '\x01'::bytea, 'master', 1, 1 FROM mb.ident i WHERE i.kind = 'worst' AND i.user_id = v_u;
    INSERT INTO user_secrets (id, user_id, kind, label, is_default, ciphertext, sealed_with, enablement_rev)
    SELECT i.alias_id, i.user_id, 'codex_auth', 'mb-w-' || i.n, false, '\x01'::bytea, 'master', 1 FROM mb.ident i WHERE i.kind = 'worst' AND i.user_id = v_u;
    INSERT INTO codex_credential_state (user_secret_id, user_id, status, provider_account_id)
    SELECT i.alias_id, i.user_id, 'linked', i.id FROM mb.ident i WHERE i.kind = 'worst' AND i.user_id = v_u;
    INSERT INTO codex_account_rate_limits (user_id, provider_account_id, buckets, observed_generation, observed_credential_revision, last_success_at,
                                           last_attempt_at, attempt_status, enablement_sig)
    SELECT i.user_id, i.id, mb.cx_gauge(i.n, 0, p_end), 1, 1, p_end, p_end, 'ok', i.alias_id::text || ':1' FROM mb.ident i WHERE i.kind = 'worst' AND i.user_id = v_u;
    INSERT INTO codex_usage_samples (user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
    SELECT i.user_id, i.id, b.bs + interval '30 seconds', 1, 1, mb.cx_stored17(b.k, b.bs)
    FROM mb.ident i CROSS JOIN LATERAL (SELECT k, p_end - k * interval '5 minutes' AS bs FROM generate_series(0, p_hours * 12 - 1) k) b
    WHERE i.kind = 'worst' AND i.user_id = v_u ORDER BY b.bs, i.id;
    RETURN p_n;
END
$$;

-- Settlement snapshots: mb.settled holds, for the runs whose fixture is deleted afterwards (the worst-case chunk sub-run), the bucket-row / payload-match
-- facts taken BEFORE the deletion; mb.v_res prefers them over the current data. A cascade run takes none: its unknown outcomes whose owner or identity
-- is gone are unresolved (class unknown_unresolved), because the copy may have committed before the delete removed the row.
CREATE TABLE IF NOT EXISTS mb.settled (
    run text NOT NULL, provider text NOT NULL, seq int NOT NULL, bucket_row boolean NOT NULL, payload_match boolean NOT NULL,
    PRIMARY KEY (run, provider, seq)
);

-- ---- results ---------------------------------------------------------------------------------------------------------------
-- mb.v_res: every executed copy joined to its plan row, with the outcome CLASS decided afterwards from the data:
--   insert        the copy returned 1 row
--   n0_conflict   it returned 0 rows and the (identity, bucket) row exists (a row that was there before it, since nothing is reused)
--   n0_guard      it returned 0 rows and no row exists for the bucket (the guard selected nothing)
--   unknown_committed / unknown_not_committed / unknown_unresolved   an UNKNOWN outcome: a deadline, a cancellation or a transport error
--                 (a non-PostgreSQL, non-deadline client error such as a lost reply; outcome 'transport'). The bucket row's FULL payload (Claude:
--                 observed_at, enablement_rev, source, both pcts and both resets; Codex: observed_at, observed_generation,
--                 observed_credential_revision, buckets = the independently computed projection mb.cx_expected) matches the copy's
--                 parameters (committed) or not (not committed). When no row matches AND the owner or the identity no longer exists
--                 AND no mb.settled snapshot was taken before it was deleted (a cascade run), the copy cannot be settled: its class is
--                 unknown_unresolved, never "not committed" (the row may have been committed and then deleted with its owner).
--   error         a server error with a known SQLSTATE (a *pgconn.PgError; sqlstate in its own column); setup = the untimed gauge write failed
CREATE OR REPLACE VIEW mb.v_res AS
SELECT r.run, r.provider, r.seq, r.kind, r.worker, r.started_us, r.lat_us, r.outcome, r.rowcount, r.sqlstate,
       p.user_id, p.ident, p.bucket, p.observed_at, COALESCE(st.bucket_row, x.bucket_row) AS bucket_row, COALESCE(st.payload_match, x.payload_match) AS payload_match,
       CASE WHEN r.outcome = 'ok' AND r.rowcount = 1 THEN 'insert'
            WHEN r.outcome = 'ok' AND COALESCE(st.bucket_row, x.bucket_row) THEN 'n0_conflict'
            WHEN r.outcome = 'ok' THEN 'n0_guard'
            WHEN r.outcome IN ('deadline', 'cancel', 'transport') AND COALESCE(st.payload_match, x.payload_match) THEN 'unknown_committed'
            WHEN r.outcome IN ('deadline', 'cancel', 'transport') AND st.run IS NULL AND x.gone THEN 'unknown_unresolved'
            WHEN r.outcome IN ('deadline', 'cancel', 'transport') THEN 'unknown_not_committed'
            ELSE r.outcome END AS class,
       r.gauge_rows
FROM mb.res r
JOIN mb.plan p ON p.run = r.run AND p.provider = r.provider AND p.seq = r.seq
LEFT JOIN mb.settled st ON st.run = r.run AND st.provider = r.provider AND st.seq = r.seq
CROSS JOIN LATERAL (
    SELECT CASE WHEN r.provider = 'anthropic'
                THEN EXISTS (SELECT 1 FROM anthropic_usage_samples s WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident AND s.bucket_start = p.bucket)
                ELSE EXISTS (SELECT 1 FROM codex_usage_samples s WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident AND s.bucket_start = p.bucket) END AS bucket_row,
           CASE WHEN r.provider = 'anthropic'
                THEN EXISTS (SELECT 1 FROM anthropic_usage_samples s WHERE s.user_id = p.user_id AND s.user_secret_id = p.ident AND s.bucket_start = p.bucket
                             AND s.observed_at = p.observed_at AND s.enablement_rev = p.a_rev AND s.source = p.a_source
                             AND s.five_hour_pct IS NOT DISTINCT FROM p.a_five AND s.five_hour_resets_at IS NOT DISTINCT FROM p.a_five_reset
                             AND s.seven_day_pct IS NOT DISTINCT FROM p.a_seven AND s.seven_day_resets_at IS NOT DISTINCT FROM p.a_seven_reset)
                ELSE EXISTS (SELECT 1 FROM codex_usage_samples s WHERE s.user_id = p.user_id AND s.provider_account_id = p.ident AND s.bucket_start = p.bucket
                             AND s.observed_at = p.observed_at AND s.observed_generation = p.c_gen AND s.observed_credential_revision = p.c_credrev
                             AND s.buckets = p.c_expected) END AS payload_match,
           -- the owner or the identity was deleted (an owner-delete cascade): no row can be found for a copy that was committed first
           (NOT EXISTS (SELECT 1 FROM users u WHERE u.id = p.user_id)
            OR CASE WHEN r.provider = 'anthropic'
                    THEN NOT EXISTS (SELECT 1 FROM user_secrets us WHERE us.id = p.ident AND us.user_id = p.user_id)
                    ELSE NOT EXISTS (SELECT 1 FROM codex_provider_account a WHERE a.id = p.ident AND a.user_id = p.user_id) END) AS gone
) x;

-- The retention batches of a run (loaded from the driver's TSV by maint_run.sh, one line per DeleteExpired* statement).
CREATE TABLE IF NOT EXISTS mb.ret (
    run text NOT NULL, started_us bigint NOT NULL, tbl text NOT NULL, cutoff timestamptz NOT NULL, rows bigint NOT NULL,
    dur_ms numeric NOT NULL, outcome text NOT NULL
);
ALTER TABLE mb.ret ADD COLUMN IF NOT EXISTS batch int;   -- the batch size the statement was given
