-- Issue #4967 M1 prototype (part D1b): the rollup tiers, their maintenance triggers and the backfill/repair pass.
-- Non-normative prototype artifact; prototype database only (it rejects UPDATE on the sample tables).
--
--   psql ... -v action=install -v tierset=HQ -f rollup.sql     build one tier set (drops any earlier m0r first)
--   psql ... -v action=drop -f rollup.sql                      DROP SCHEMA m0r CASCADE (takes the triggers with it)
--   psql ... -v action=vacuum -f rollup.sql                    VACUUM (ANALYZE) every m0r table (after each pass / trigger work)
--   psql ... -v action=stats -f rollup.sql                     CREATE STATISTICS (ndistinct, dependencies) on (user, identity) of
--                                                              every m0r tier table, then ANALYZE them (round 2 lever, see README)
--   psql ... -v action=cover -f rollup.sql                     round 3: one covering secondary index per tier table (key = the leading
--                                                              pair + grain_start, INCLUDE = every column the readers use); run
--                                                              action=vacuum afterwards so the visibility map is set (index-only scans)
--   psql ... -v action=uncover -f rollup.sql                   drop those indexes
-- Always run with -v ON_ERROR_STOP=1.
--
-- Tier sets (every tier divides the 1-day lock chunk and shares the date_bin origin 2000-01-01 00:00:00+00):
--   H = 1h      HQ = 1h + 15m      6HQ = 6h + 1h + 15m
--   round 3:  6H30 = 6h + 1h + 30m      6H30Q = 6h + 1h + 30m + 15m (the 15m tier only serves :15/:45 zone offsets such as Asia/Kathmandu)
--
-- Per provider and tier one table, m0r.anthropic_<tier> and m0r.codex_<tier> (tier names 6h, 1h, 15m), keyed by
-- (user, identity, grain_start[, window key]). State: m0r.state(provider, ready, poisoned, generation).
--
-- Maintenance (statement-level triggers on the two sample tables, all fail closed unless READ COMMITTED):
--   INSERT   AFTER INSERT REFERENCING NEW TABLE: shared advisory locks on the distinct (user, identity, 1-day
--            chunk) keys in key order, then one grouped increment upsert per tier in tier-rank order, rows in one
--            total order (user, identity, grain, window key).
--   DELETE   AFTER DELETE REFERENCING OLD TABLE: users whose users row is already gone in this transaction are
--            skipped (the FK cascade removes their rollup rows); EXCLUSIVE advisory locks on the chunks in key
--            order; FOR UPDATE on the affected rollup rows in the total order; then a NEW statement (a fresh
--            READ COMMITTED snapshot) recomputes the affected grains from the remaining raw rows by upsert and
--            deletes the keys that reach zero.
--   UPDATE   rejected for any change (prototype only).
--   TRUNCATE the sample table's rollups are deleted.
-- Conversion of a Codex window follows the reader's rules (m0r.codex_windows); a value the reader would reject
-- (or an id outside 1..99 bytes) contributes nothing and sets the provider's state to ready=false, poisoned=true,
-- generation+1 in the same transaction, with a NOTICE. It never raises.
--
-- Backfill and repair: CALL m0r.pass('anthropic'|'codex') (a procedure: one transaction per 1-day chunk) and
-- CALL m0r.repair(provider) = ready=false, generation+1, then the pass. m0r.verify() recomputes every rollup
-- from raw and counts the differences in both directions.
--
-- Lock key: advisory xact lock (class 1970959728 = 0x757A7570 "uzup", distinct from every *LockClass in
-- api/internal/store, HistoryRetentionLockClass = 0x757A6872 included, key = hashtext(user, identity, chunk)).
\set ON_ERROR_STOP on
\if :{?action}
\else
  \set action install
\endif
SELECT (:'action' = 'drop') AS m0r_is_drop, (:'action' = 'install') AS m0r_is_install,
       (:'action' = 'vacuum') AS m0r_is_vacuum, (:'action' = 'stats') AS m0r_is_stats,
       (:'action' = 'cover') AS m0r_is_cover, (:'action' = 'uncover') AS m0r_is_uncover \gset
\if :m0r_is_drop
  DROP SCHEMA IF EXISTS m0r CASCADE;
  SELECT count(*) AS m0r_triggers_left FROM pg_trigger WHERE tgname LIKE 'm0r\_%';
  \echo 'm0r dropped'
\elif :m0r_is_vacuum
  -- VACUUM (ANALYZE) of every m0r table (statistics and visibility for the readers; run after each pass and after any
  -- trigger work). VACUUM cannot run in a function or a transaction block, hence \gexec at the top level.
  SELECT format('VACUUM (ANALYZE) %s', c.oid::regclass) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname = 'm0r' AND c.relkind = 'r' ORDER BY c.relname \gexec
  SELECT count(*) AS m0r_tables_analyzed FROM pg_stat_user_tables WHERE schemaname = 'm0r' AND last_analyze IS NOT NULL;
  \echo 'm0r vacuumed'
\elif :m0r_is_stats
  -- The per-pair range reads of the v2 statements are estimated as if user and identity were independent (about 50 times
  -- too few rows), which makes the planner sort for the per-pair aggregation instead of hashing. Extended statistics on
  -- the pair (user, identity) give it the pair's real row count. Idempotent.
  SELECT format('CREATE STATISTICS IF NOT EXISTS m0r.%I (ndistinct, dependencies) ON user_id, %I FROM m0r.%I',
                c.relname || '_pair_st', CASE WHEN c.relname LIKE 'anthropic\_%' THEN 'user_secret_id' ELSE 'provider_account_id' END, c.relname)
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname = 'm0r' AND c.relkind = 'r' AND c.relname ~ '^(anthropic|codex)_' ORDER BY c.relname \gexec
  SELECT format('ANALYZE m0r.%I', c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname = 'm0r' AND c.relkind = 'r' AND c.relname ~ '^(anthropic|codex)_' ORDER BY c.relname \gexec
  SELECT count(*) AS m0r_statistics_objects FROM pg_statistic_ext e JOIN pg_namespace n ON n.oid = e.stxnamespace WHERE n.nspname = 'm0r';
  \echo 'm0r extended statistics created and analyzed'
\elif :m0r_is_cover
  -- Covering secondary indexes (round 3): the per-pair range reads become index-only scans when the visibility map is set.
  SELECT format('CREATE INDEX IF NOT EXISTS %I ON m0r.%I (user_id, %I, grain_start) INCLUDE (%s)', c.relname || '_cov', c.relname,
                CASE WHEN c.relname LIKE 'anthropic\_%' THEN 'user_secret_id' ELSE 'provider_account_id' END,
                CASE WHEN c.relname LIKE 'anthropic\_%' THEN 'samples, five_n, five_max, seven_n, seven_max'
                     ELSE 'window_id, slot, window_seconds_null, window_seconds, samples, reported, max_used, approx' END)
    FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
   WHERE n.nspname = 'm0r' AND c.relkind = 'r' AND c.relname ~ '^(anthropic|codex)_' ORDER BY c.relname \gexec
  SELECT count(*) AS m0r_covering_indexes FROM pg_indexes WHERE schemaname = 'm0r' AND indexname LIKE '%\_cov';
  \echo 'm0r covering indexes created'
\elif :m0r_is_uncover
  SELECT format('DROP INDEX IF EXISTS m0r.%I', indexname) FROM pg_indexes WHERE schemaname = 'm0r' AND indexname LIKE '%\_cov' ORDER BY indexname \gexec
  SELECT count(*) AS m0r_covering_indexes FROM pg_indexes WHERE schemaname = 'm0r' AND indexname LIKE '%\_cov';
  \echo 'm0r covering indexes dropped'
\elif :m0r_is_install

DROP SCHEMA IF EXISTS m0r CASCADE;
CREATE SCHEMA m0r;

CREATE TABLE m0r.config (tierset text NOT NULL);
CREATE TABLE m0r.tier (name text PRIMARY KEY, secs int NOT NULL UNIQUE, rank int NOT NULL UNIQUE);
CREATE TABLE m0r.state (
    provider   text PRIMARY KEY CHECK (provider IN ('anthropic', 'codex')),
    ready      boolean NOT NULL,
    poisoned   boolean NOT NULL,
    generation bigint  NOT NULL
);
-- The generated statements of the pass, one row per statement (installed with the tier set).
CREATE TABLE m0r.pass_sql (provider text NOT NULL, kind text NOT NULL, rank int NOT NULL, sql text NOT NULL,
                           PRIMARY KEY (provider, kind, rank));

-- ---- key and conversion helpers -----------------------------------------------------------------------------

CREATE FUNCTION m0r.chunk_key(p_user uuid, p_ident uuid, p_chunk timestamptz) RETURNS int
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT hashtext(p_user::text || p_ident::text || (extract(epoch FROM p_chunk))::bigint::text)
$$;

-- The origin of the 1-day LOCK chunk (distinct from the tier grains' date_bin origin 2000-01-01 00:00:00+00). The triggers and
-- the pass read it through this function, so a maintenance benchmark can move the chunk boundary (m0r.set_chunk_shift);
-- an IMMUTABLE SQL function with a constant body is inlined, so the call costs nothing at run time. The shift must be a
-- multiple of the largest tier (a grain may never straddle two chunks: the pass rebuilds a chunk's grains from that chunk's
-- raw rows only). Moving it changes every lock key: do it only while no writer and no pass runs (the benchmark does).
CREATE FUNCTION m0r.chunk_origin() RETURNS timestamptz LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
SELECT TIMESTAMPTZ '2000-01-01 00:00:00+00'
$$;

-- True when (t)::numeric::bigint cannot raise: NULL passes, the text must be a valid numeric, and round(n) must
-- be a bigint (a NaN or an infinity is not).
CREATE FUNCTION m0r.bigint_ok(t text) RETURNS boolean
LANGUAGE sql STABLE PARALLEL SAFE AS $$
SELECT CASE WHEN t IS NULL THEN true
            WHEN NOT pg_input_is_valid(t, 'numeric') THEN false
            ELSE round(t::numeric) BETWEEN -9223372036854775808::numeric AND 9223372036854775807::numeric END
$$;

CREATE TYPE m0r.codex_win_t AS (user_id uuid, ident uuid, bucket_start timestamptz, wid text, slot smallint,
                                w_null boolean, w bigint, p numeric, rd boolean, ok boolean);

-- The reader's window expansion (oracle cw CTE: keys and casts, and its filter jsonb_typeof(id) = 'string' AND
-- jsonb_typeof(window) = 'object'), with every cast guarded by the same text's validity. slot 1 = s1 (primary),
-- 2 = s2 (secondary). ok = false means the reader would raise on this window (or the id is outside 1..99 bytes);
-- its other columns are then NULL.
CREATE FUNCTION m0r.codex_windows(p_buckets jsonb)
RETURNS TABLE (wid text, slot smallint, w_null boolean, w bigint, p numeric, rd boolean, ok boolean)
LANGUAGE sql STABLE PARALLEL SAFE AS $$
SELECT t.wid, win.slot, t.w_txt IS NULL,
       CASE WHEN f.ok THEN t.w_txt::numeric::bigint END,
       CASE WHEN f.ok THEN t.p_txt::numeric END,
       CASE WHEN f.ok THEN COALESCE(t.rd_txt::boolean, false) END,
       f.ok
FROM jsonb_array_elements(p_buckets) AS b(v)
CROSS JOIN LATERAL (VALUES (1::smallint, b.v -> 's1'), (2::smallint, b.v -> 's2')) AS win(slot, j)
CROSS JOIN LATERAL (SELECT b.v ->> 'id' AS wid, win.j ->> 'w' AS w_txt, win.j ->> 'p' AS p_txt, win.j ->> 'rd' AS rd_txt) t
CROSS JOIN LATERAL (SELECT octet_length(t.wid) BETWEEN 1 AND 99
                           AND m0r.bigint_ok(t.w_txt)
                           AND (t.p_txt IS NULL OR pg_input_is_valid(t.p_txt, 'numeric'))
                           AND (t.rd_txt IS NULL OR pg_input_is_valid(t.rd_txt, 'boolean')) AS ok) f
WHERE jsonb_typeof(b.v -> 'id') = 'string' AND jsonb_typeof(win.j) = 'object'
$$;

-- ---- fixed trigger functions --------------------------------------------------------------------------------

CREATE FUNCTION m0r.trg_no_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'm0r: the provider usage sample tables take no UPDATE (prototype)' USING ERRCODE = 'feature_not_supported';
END
$$;

-- Marks one provider poisoned in the caller's transaction (ready=false, poisoned=true, generation+1).
CREATE FUNCTION m0r.poison(p_provider text, p_why text) RETURNS void LANGUAGE plpgsql AS $$
BEGIN
    UPDATE m0r.state SET ready = false, poisoned = true, generation = generation + 1 WHERE provider = p_provider;
    RAISE NOTICE 'm0r: % rollup poisoned (%): ready=false, generation+1', p_provider, p_why;
END
$$;

-- ---- the generator ------------------------------------------------------------------------------------------
-- install(tierset) creates the tier tables, the generated trigger functions, the triggers, the state rows, the
-- pass statements and m0r.verify(). Everything it creates lives in m0r (DROP SCHEMA m0r CASCADE removes the
-- triggers with the functions they call).
CREATE FUNCTION m0r.install(p_set text) RETURNS text LANGUAGE plpgsql AS $install$
DECLARE
    c_origin  constant text := 'TIMESTAMPTZ ''2000-01-01 00:00:00+00''';
    c_corigin constant text := 'm0r.chunk_origin()';
    c_class   constant text := '1970959728';
    c_iso     constant text :=
        $iso$IF current_setting('transaction_isolation') <> 'read committed' THEN
        RAISE EXCEPTION 'm0r: rollup maintenance requires READ COMMITTED, got %', current_setting('transaction_isolation')
            USING ERRCODE = 'feature_not_supported';
    END IF;$iso$;
    t record;
    v_ins_a text := ''; v_ups_a text := ''; v_lock_a text := ''; v_rec_a text := ''; v_trunc_a text := '';
    v_ins_c text := ''; v_lock_c text := ''; v_rec_c text := ''; v_trunc_c text := '';
    v_pass_a text; v_pass_c text; v_verify text := ''; v_s text; v_n text; v_w text;
    v_cols_a constant text := 'samples, five_n, five_max, seven_n, seven_max';
    v_cols_c constant text := 'samples, reported, max_used, approx';
BEGIN
    IF NOT EXISTS (SELECT 1 FROM m0r.tiers_of(p_set)) THEN
        RAISE EXCEPTION 'unknown tier set % (want H, HQ, 6HQ, 6H30 or 6H30Q)', p_set;
    END IF;
    INSERT INTO m0r.config VALUES (p_set);
    INSERT INTO m0r.tier SELECT * FROM m0r.tiers_of(p_set);
    INSERT INTO m0r.state VALUES ('anthropic', false, false, 0), ('codex', false, false, 0);

    FOR t IN SELECT * FROM m0r.tier ORDER BY rank LOOP
        v_n := t.name;
        v_w := format('interval ''%s seconds''', t.secs);
        -- ---- tables
        EXECUTE format($ddl$CREATE TABLE m0r.anthropic_%1$s (
            user_id        uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
            user_secret_id uuid        NOT NULL,
            grain_start    timestamptz NOT NULL,
            samples        int         NOT NULL CHECK (samples > 0),
            five_n         int         NOT NULL,
            five_max       smallint    NOT NULL,
            seven_n        int         NOT NULL,
            seven_max      smallint    NOT NULL,
            CONSTRAINT anthropic_%1$s_pk PRIMARY KEY (user_id, user_secret_id, grain_start)
        ) WITH (fillfactor = 80)$ddl$, v_n);
        EXECUTE format($ddl$CREATE TABLE m0r.codex_%1$s (
            user_id             uuid        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
            provider_account_id uuid        NOT NULL,
            grain_start         timestamptz NOT NULL,
            window_id           text COLLATE "C" NOT NULL CHECK (octet_length(window_id) BETWEEN 1 AND 99),
            slot                smallint    NOT NULL CHECK (slot IN (1, 2)),
            window_seconds_null boolean     NOT NULL,
            window_seconds      bigint      NOT NULL,
            samples             int         NOT NULL CHECK (samples > 0),
            reported            int         NOT NULL CHECK (reported BETWEEN 0 AND samples),
            max_used            numeric,
            approx              boolean     NOT NULL,
            CONSTRAINT codex_%1$s_pk PRIMARY KEY (user_id, provider_account_id, grain_start, window_id, slot, window_seconds_null, window_seconds),
            CONSTRAINT codex_%1$s_w CHECK (NOT window_seconds_null OR window_seconds = 0),
            CONSTRAINT codex_%1$s_max CHECK ((reported = 0) = (max_used IS NULL))
        ) WITH (fillfactor = 80)$ddl$, v_n);

        -- ---- Claude: insert (increment upsert from the transition table)
        v_ins_a := v_ins_a || format($s$
    INSERT INTO m0r.anthropic_%1$s AS t (user_id, user_secret_id, grain_start, samples, five_n, five_max, seven_n, seven_max)
    SELECT g.user_id, g.user_secret_id, g.grain_start, g.samples, g.five_n, g.five_max, g.seven_n, g.seven_max
    FROM (SELECT n.user_id, n.user_secret_id, date_bin(%2$s, n.bucket_start, %3$s) AS grain_start,
                 count(*)::int AS samples, count(n.five_hour_pct)::int AS five_n,
                 COALESCE(max(n.five_hour_pct), 0)::smallint AS five_max,
                 count(n.seven_day_pct)::int AS seven_n, COALESCE(max(n.seven_day_pct), 0)::smallint AS seven_max
          FROM new_rows n GROUP BY 1, 2, 3 ORDER BY 1, 2, 3) g
    ON CONFLICT ON CONSTRAINT anthropic_%1$s_pk DO UPDATE
        SET samples = t.samples + excluded.samples, five_n = t.five_n + excluded.five_n,
            five_max = GREATEST(t.five_max, excluded.five_max), seven_n = t.seven_n + excluded.seven_n,
            seven_max = GREATEST(t.seven_max, excluded.seven_max);
$s$, v_n, v_w, c_origin);

        -- ---- Claude: delete (FOR UPDATE in the total order, then the recompute statement)
        v_lock_a := v_lock_a || format($s$
    PERFORM 1 FROM m0r.anthropic_%1$s t
    WHERE (t.user_id, t.user_secret_id, t.grain_start) IN
          (SELECT o.user_id, o.user_secret_id, date_bin(%2$s, o.bucket_start, %3$s)
           FROM old_rows o WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id))
    ORDER BY t.user_id, t.user_secret_id, t.grain_start FOR UPDATE;
$s$, v_n, v_w, c_origin);
        v_rec_a := v_rec_a || format($s$
    WITH aff AS (SELECT DISTINCT o.user_id, o.user_secret_id, date_bin(%2$s, o.bucket_start, %3$s) AS grain_start
                 FROM old_rows o WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id)),
    agg AS (SELECT a.user_id, a.user_secret_id, a.grain_start,
                   count(*)::int AS samples, count(s.five_hour_pct)::int AS five_n,
                   COALESCE(max(s.five_hour_pct), 0)::smallint AS five_max,
                   count(s.seven_day_pct)::int AS seven_n, COALESCE(max(s.seven_day_pct), 0)::smallint AS seven_max
            FROM aff a
            JOIN anthropic_usage_samples s ON s.user_id = a.user_id AND s.user_secret_id = a.user_secret_id
                 AND s.bucket_start >= a.grain_start AND s.bucket_start < a.grain_start + %2$s
            GROUP BY a.user_id, a.user_secret_id, a.grain_start),
    up AS (INSERT INTO m0r.anthropic_%1$s AS t (user_id, user_secret_id, grain_start, samples, five_n, five_max, seven_n, seven_max)
           SELECT g.user_id, g.user_secret_id, g.grain_start, g.samples, g.five_n, g.five_max, g.seven_n, g.seven_max
           FROM agg g ORDER BY g.user_id, g.user_secret_id, g.grain_start
           ON CONFLICT ON CONSTRAINT anthropic_%1$s_pk DO UPDATE
               SET samples = excluded.samples, five_n = excluded.five_n, five_max = excluded.five_max,
                   seven_n = excluded.seven_n, seven_max = excluded.seven_max
               WHERE (t.samples, t.five_n, t.five_max, t.seven_n, t.seven_max)
                     IS DISTINCT FROM (excluded.samples, excluded.five_n, excluded.five_max, excluded.seven_n, excluded.seven_max)
           RETURNING 1)
    DELETE FROM m0r.anthropic_%1$s t USING aff a
    WHERE t.user_id = a.user_id AND t.user_secret_id = a.user_secret_id AND t.grain_start = a.grain_start
      AND NOT EXISTS (SELECT 1 FROM agg g WHERE g.user_id = a.user_id AND g.user_secret_id = a.user_secret_id
                                              AND g.grain_start = a.grain_start);
$s$, v_n, v_w, c_origin);
        v_trunc_a := v_trunc_a || format(E'\n    DELETE FROM m0r.anthropic_%s;', v_n);

        -- ---- Claude: the pass statement for one chunk ($1 user, $2 identity, $3 chunk start)
        INSERT INTO m0r.pass_sql VALUES ('anthropic', 'rebuild', t.rank, format($s$
WITH agg AS (SELECT date_bin(%2$s, s.bucket_start, %3$s) AS grain_start,
                    count(*)::int AS samples, count(s.five_hour_pct)::int AS five_n,
                    COALESCE(max(s.five_hour_pct), 0)::smallint AS five_max,
                    count(s.seven_day_pct)::int AS seven_n, COALESCE(max(s.seven_day_pct), 0)::smallint AS seven_max
             FROM anthropic_usage_samples s
             WHERE s.user_id = $1::uuid AND s.user_secret_id = $2::uuid
               AND s.bucket_start >= $3::timestamptz AND s.bucket_start < $3::timestamptz + interval '24 hours'
             GROUP BY 1),
up AS (INSERT INTO m0r.anthropic_%1$s AS t (user_id, user_secret_id, grain_start, samples, five_n, five_max, seven_n, seven_max)
       SELECT $1::uuid, $2::uuid, a.grain_start, a.samples, a.five_n, a.five_max, a.seven_n, a.seven_max
       FROM agg a ORDER BY a.grain_start
       ON CONFLICT ON CONSTRAINT anthropic_%1$s_pk DO UPDATE
           SET samples = excluded.samples, five_n = excluded.five_n, five_max = excluded.five_max,
               seven_n = excluded.seven_n, seven_max = excluded.seven_max
           WHERE (t.samples, t.five_n, t.five_max, t.seven_n, t.seven_max)
                 IS DISTINCT FROM (excluded.samples, excluded.five_n, excluded.five_max, excluded.seven_n, excluded.seven_max)
       RETURNING 1)
DELETE FROM m0r.anthropic_%1$s t
WHERE t.user_id = $1::uuid AND t.user_secret_id = $2::uuid
  AND t.grain_start >= $3::timestamptz AND t.grain_start < $3::timestamptz + interval '24 hours'
  AND NOT EXISTS (SELECT 1 FROM agg a WHERE a.grain_start = t.grain_start)
$s$, v_n, v_w, c_origin));

        v_verify := v_verify || format($s$
    SELECT 'anthropic'::text, %1$L::text,
           (SELECT count(*) FROM (SELECT s.user_id, s.user_secret_id, date_bin(%2$s, s.bucket_start, %3$s) AS g,
                   count(*)::int, count(s.five_hour_pct)::int, COALESCE(max(s.five_hour_pct), 0)::smallint,
                   count(s.seven_day_pct)::int, COALESCE(max(s.seven_day_pct), 0)::smallint
                   FROM anthropic_usage_samples s GROUP BY 1, 2, 3
                 EXCEPT ALL SELECT user_id, user_secret_id, grain_start, samples, five_n, five_max, seven_n, seven_max
                   FROM m0r.anthropic_%1$s) d),
           (SELECT count(*) FROM (SELECT user_id, user_secret_id, grain_start, samples, five_n, five_max, seven_n, seven_max
                   FROM m0r.anthropic_%1$s
                 EXCEPT ALL SELECT s.user_id, s.user_secret_id, date_bin(%2$s, s.bucket_start, %3$s),
                   count(*)::int, count(s.five_hour_pct)::int, COALESCE(max(s.five_hour_pct), 0)::smallint,
                   count(s.seven_day_pct)::int, COALESCE(max(s.seven_day_pct), 0)::smallint
                   FROM anthropic_usage_samples s GROUP BY 1, 2, 3) d)
    UNION ALL
$s$, v_n, v_w, c_origin);

        -- ---- Codex: insert (one expansion into v_w, then one increment upsert per tier from the array)
        v_ins_c := v_ins_c || format($s$
    INSERT INTO m0r.codex_%1$s AS t (user_id, provider_account_id, grain_start, window_id, slot, window_seconds_null,
                                      window_seconds, samples, reported, max_used, approx)
    SELECT g.user_id, g.ident, g.grain_start, g.wid, g.slot, g.w_null, g.window_seconds, g.samples, g.reported, g.max_used, g.approx
    FROM (SELECT x.user_id, x.ident, date_bin(%2$s, x.bucket_start, %3$s) AS grain_start, x.wid, x.slot, x.w_null,
                 COALESCE(x.w, 0) AS window_seconds, count(*)::int AS samples, count(x.p)::int AS reported,
                 max(x.p) AS max_used, COALESCE(bool_or(x.rd), false) AS approx
          FROM unnest(v_w) x WHERE x.ok
          GROUP BY 1, 2, 3, 4, 5, 6, 7) g
    ORDER BY g.user_id, g.ident, g.grain_start, g.wid COLLATE "C", g.slot, g.w_null, g.window_seconds
    ON CONFLICT ON CONSTRAINT codex_%1$s_pk DO UPDATE
        SET samples = t.samples + excluded.samples, reported = t.reported + excluded.reported,
            max_used = GREATEST(t.max_used, excluded.max_used), approx = t.approx OR excluded.approx;
$s$, v_n, v_w, c_origin);

        v_lock_c := v_lock_c || format($s$
    PERFORM 1 FROM m0r.codex_%1$s t
    WHERE (t.user_id, t.provider_account_id, t.grain_start) IN
          (SELECT o.user_id, o.provider_account_id, date_bin(%2$s, o.bucket_start, %3$s)
           FROM old_rows o WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id))
    ORDER BY t.user_id, t.provider_account_id, t.grain_start, t.window_id, t.slot, t.window_seconds_null, t.window_seconds
    FOR UPDATE;
$s$, v_n, v_w, c_origin);
        v_rec_c := v_rec_c || format($s$
    WITH aff AS (SELECT DISTINCT o.user_id, o.provider_account_id AS ident, date_bin(%2$s, o.bucket_start, %3$s) AS grain_start
                 FROM old_rows o WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id)),
    agg AS (SELECT a.user_id, a.ident, a.grain_start, x.wid, x.slot, x.w_null, COALESCE(x.w, 0) AS window_seconds,
                   count(*)::int AS samples, count(x.p)::int AS reported, max(x.p) AS max_used,
                   COALESCE(bool_or(x.rd), false) AS approx
            FROM aff a
            JOIN codex_usage_samples s ON s.user_id = a.user_id AND s.provider_account_id = a.ident
                 AND s.bucket_start >= a.grain_start AND s.bucket_start < a.grain_start + %2$s
            CROSS JOIN LATERAL m0r.codex_windows(s.buckets) x
            WHERE x.ok
            GROUP BY a.user_id, a.ident, a.grain_start, x.wid, x.slot, x.w_null, COALESCE(x.w, 0)),
    up AS (INSERT INTO m0r.codex_%1$s AS t (user_id, provider_account_id, grain_start, window_id, slot, window_seconds_null,
                                             window_seconds, samples, reported, max_used, approx)
           SELECT g.user_id, g.ident, g.grain_start, g.wid, g.slot, g.w_null, g.window_seconds, g.samples, g.reported, g.max_used, g.approx
           FROM agg g ORDER BY g.user_id, g.ident, g.grain_start, g.wid COLLATE "C", g.slot, g.w_null, g.window_seconds
           ON CONFLICT ON CONSTRAINT codex_%1$s_pk DO UPDATE
               SET samples = excluded.samples, reported = excluded.reported, max_used = excluded.max_used, approx = excluded.approx
               WHERE (t.samples, t.reported, t.max_used, t.approx)
                     IS DISTINCT FROM (excluded.samples, excluded.reported, excluded.max_used, excluded.approx)
           RETURNING 1)
    DELETE FROM m0r.codex_%1$s t USING aff a
    WHERE t.user_id = a.user_id AND t.provider_account_id = a.ident AND t.grain_start = a.grain_start
      AND NOT EXISTS (SELECT 1 FROM agg g WHERE g.user_id = t.user_id AND g.ident = t.provider_account_id
                                              AND g.grain_start = t.grain_start AND g.wid = t.window_id
                                              AND g.slot = t.slot AND g.w_null = t.window_seconds_null
                                              AND g.window_seconds = t.window_seconds);
$s$, v_n, v_w, c_origin);
        v_trunc_c := v_trunc_c || format(E'\n    DELETE FROM m0r.codex_%s;', v_n);

        INSERT INTO m0r.pass_sql VALUES ('codex', 'rebuild', t.rank, format($s$
WITH agg AS (SELECT date_bin(%2$s, s.bucket_start, %3$s) AS grain_start, x.wid, x.slot, x.w_null,
                    COALESCE(x.w, 0) AS window_seconds, count(*)::int AS samples, count(x.p)::int AS reported,
                    max(x.p) AS max_used, COALESCE(bool_or(x.rd), false) AS approx
             FROM codex_usage_samples s
             CROSS JOIN LATERAL m0r.codex_windows(s.buckets) x
             WHERE s.user_id = $1::uuid AND s.provider_account_id = $2::uuid
               AND s.bucket_start >= $3::timestamptz AND s.bucket_start < $3::timestamptz + interval '24 hours'
               AND x.ok
             GROUP BY 1, 2, 3, 4, 5),
up AS (INSERT INTO m0r.codex_%1$s AS t (user_id, provider_account_id, grain_start, window_id, slot, window_seconds_null,
                                         window_seconds, samples, reported, max_used, approx)
       SELECT $1::uuid, $2::uuid, a.grain_start, a.wid, a.slot, a.w_null, a.window_seconds, a.samples, a.reported, a.max_used, a.approx
       FROM agg a ORDER BY a.grain_start, a.wid COLLATE "C", a.slot, a.w_null, a.window_seconds
       ON CONFLICT ON CONSTRAINT codex_%1$s_pk DO UPDATE
           SET samples = excluded.samples, reported = excluded.reported, max_used = excluded.max_used, approx = excluded.approx
           WHERE (t.samples, t.reported, t.max_used, t.approx)
                 IS DISTINCT FROM (excluded.samples, excluded.reported, excluded.max_used, excluded.approx)
       RETURNING 1)
DELETE FROM m0r.codex_%1$s t
WHERE t.user_id = $1::uuid AND t.provider_account_id = $2::uuid
  AND t.grain_start >= $3::timestamptz AND t.grain_start < $3::timestamptz + interval '24 hours'
  AND NOT EXISTS (SELECT 1 FROM agg a WHERE a.grain_start = t.grain_start AND a.wid = t.window_id AND a.slot = t.slot
                                          AND a.w_null = t.window_seconds_null AND a.window_seconds = t.window_seconds)
$s$, v_n, v_w, c_origin));

        v_verify := v_verify || format($s$
    SELECT 'codex'::text, %1$L::text,
           (SELECT count(*) FROM (SELECT s.user_id, s.provider_account_id, date_bin(%2$s, s.bucket_start, %3$s) AS g,
                   x.wid::text COLLATE "C", x.slot, x.w_null, COALESCE(x.w, 0), count(*)::int, count(x.p)::int, max(x.p),
                   COALESCE(bool_or(x.rd), false)
                   FROM codex_usage_samples s CROSS JOIN LATERAL m0r.codex_windows(s.buckets) x WHERE x.ok
                   GROUP BY 1, 2, 3, 4, 5, 6, 7
                 EXCEPT ALL SELECT user_id, provider_account_id, grain_start, window_id, slot, window_seconds_null,
                   window_seconds, samples, reported, max_used, approx FROM m0r.codex_%1$s) d),
           (SELECT count(*) FROM (SELECT user_id, provider_account_id, grain_start, window_id, slot, window_seconds_null,
                   window_seconds, samples, reported, max_used, approx FROM m0r.codex_%1$s
                 EXCEPT ALL SELECT s.user_id, s.provider_account_id, date_bin(%2$s, s.bucket_start, %3$s),
                   x.wid::text COLLATE "C", x.slot, x.w_null, COALESCE(x.w, 0), count(*)::int, count(x.p)::int, max(x.p),
                   COALESCE(bool_or(x.rd), false)
                   FROM codex_usage_samples s CROSS JOIN LATERAL m0r.codex_windows(s.buckets) x WHERE x.ok
                   GROUP BY 1, 2, 3, 4, 5, 6, 7) d)
    UNION ALL
$s$, v_n, v_w, c_origin);
    END LOOP;

    -- the poison check of one chunk of raw rows (Claude has no convertible value: always 0)
    INSERT INTO m0r.pass_sql VALUES
        ('anthropic', 'check', 0, 'SELECT 0::bigint'),
        ('codex', 'check', 0, $s$
SELECT count(*) FROM codex_usage_samples s CROSS JOIN LATERAL m0r.codex_windows(s.buckets) x
WHERE s.user_id = $1::uuid AND s.provider_account_id = $2::uuid
  AND s.bucket_start >= $3::timestamptz AND s.bucket_start < $3::timestamptz + interval '24 hours' AND NOT x.ok
$s$);

    -- ---- Claude trigger functions
    EXECUTE format($f$CREATE FUNCTION m0r.trg_ins_anthropic() RETURNS trigger LANGUAGE plpgsql AS $b$
DECLARE r record;
BEGIN
    %1$s
    FOR r IN SELECT DISTINCT m0r.chunk_key(n.user_id, n.user_secret_id, date_bin(interval '1 day', n.bucket_start, %3$s)) AS k
             FROM new_rows n ORDER BY 1 LOOP
        PERFORM pg_advisory_xact_lock_shared(%2$s, r.k);
    END LOOP;%4$s
    RETURN NULL;
END
$b$$f$, c_iso, c_class, c_corigin, v_ins_a);
    EXECUTE format($f$CREATE FUNCTION m0r.trg_del_anthropic() RETURNS trigger LANGUAGE plpgsql AS $b$
DECLARE r record;
BEGIN
    %1$s
    FOR r IN SELECT DISTINCT m0r.chunk_key(o.user_id, o.user_secret_id, date_bin(interval '1 day', o.bucket_start, %3$s)) AS k
             FROM old_rows o WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id) ORDER BY 1 LOOP
        PERFORM pg_advisory_xact_lock(%2$s, r.k);
    END LOOP;%4$s
    -- A NEW statement from here: each plpgsql statement of a VOLATILE function takes a fresh READ COMMITTED snapshot,
    -- taken after the locks above are held.%5$s
    RETURN NULL;
END
$b$$f$, c_iso, c_class, c_corigin, v_lock_a, v_rec_a);
    EXECUTE format($f$CREATE FUNCTION m0r.trg_trunc_anthropic() RETURNS trigger LANGUAGE plpgsql AS $b$
BEGIN%1$s
    RETURN NULL;
END
$b$$f$, v_trunc_a);

    -- ---- Codex trigger functions
    EXECUTE format($f$CREATE FUNCTION m0r.trg_ins_codex() RETURNS trigger LANGUAGE plpgsql AS $b$
DECLARE r record; v_w m0r.codex_win_t[]; v_bad boolean;
BEGIN
    %1$s
    FOR r IN SELECT DISTINCT m0r.chunk_key(n.user_id, n.provider_account_id, date_bin(interval '1 day', n.bucket_start, %3$s)) AS k
             FROM new_rows n ORDER BY 1 LOOP
        PERFORM pg_advisory_xact_lock_shared(%2$s, r.k);
    END LOOP;
    SELECT array_agg(ROW(n.user_id, n.provider_account_id, n.bucket_start, x.wid, x.slot, x.w_null, x.w, x.p, x.rd, x.ok)::m0r.codex_win_t),
           COALESCE(bool_or(NOT x.ok), false)
      INTO v_w, v_bad
      FROM new_rows n CROSS JOIN LATERAL m0r.codex_windows(n.buckets) x;
    IF v_bad THEN
        PERFORM m0r.poison('codex', 'a window value the reader rejects, or an id outside 1..99 bytes');
    END IF;%4$s
    RETURN NULL;
END
$b$$f$, c_iso, c_class, c_corigin, v_ins_c);
    EXECUTE format($f$CREATE FUNCTION m0r.trg_del_codex() RETURNS trigger LANGUAGE plpgsql AS $b$
DECLARE r record;
BEGIN
    %1$s
    FOR r IN SELECT DISTINCT m0r.chunk_key(o.user_id, o.provider_account_id, date_bin(interval '1 day', o.bucket_start, %3$s)) AS k
             FROM old_rows o WHERE EXISTS (SELECT 1 FROM users u WHERE u.id = o.user_id) ORDER BY 1 LOOP
        PERFORM pg_advisory_xact_lock(%2$s, r.k);
    END LOOP;%4$s
    -- A NEW statement from here: each plpgsql statement of a VOLATILE function takes a fresh READ COMMITTED snapshot,
    -- taken after the locks above are held.%5$s
    RETURN NULL;
END
$b$$f$, c_iso, c_class, c_corigin, v_lock_c, v_rec_c);
    EXECUTE format($f$CREATE FUNCTION m0r.trg_trunc_codex() RETURNS trigger LANGUAGE plpgsql AS $b$
BEGIN%1$s
    RETURN NULL;
END
$b$$f$, v_trunc_c);

    -- ---- triggers on the sample tables
    CREATE TRIGGER m0r_ins AFTER INSERT ON anthropic_usage_samples REFERENCING NEW TABLE AS new_rows
        FOR EACH STATEMENT EXECUTE FUNCTION m0r.trg_ins_anthropic();
    CREATE TRIGGER m0r_del AFTER DELETE ON anthropic_usage_samples REFERENCING OLD TABLE AS old_rows
        FOR EACH STATEMENT EXECUTE FUNCTION m0r.trg_del_anthropic();
    CREATE TRIGGER m0r_trunc AFTER TRUNCATE ON anthropic_usage_samples
        FOR EACH STATEMENT EXECUTE FUNCTION m0r.trg_trunc_anthropic();
    CREATE TRIGGER m0r_noupd BEFORE UPDATE ON anthropic_usage_samples
        FOR EACH ROW EXECUTE FUNCTION m0r.trg_no_update();
    CREATE TRIGGER m0r_ins AFTER INSERT ON codex_usage_samples REFERENCING NEW TABLE AS new_rows
        FOR EACH STATEMENT EXECUTE FUNCTION m0r.trg_ins_codex();
    CREATE TRIGGER m0r_del AFTER DELETE ON codex_usage_samples REFERENCING OLD TABLE AS old_rows
        FOR EACH STATEMENT EXECUTE FUNCTION m0r.trg_del_codex();
    CREATE TRIGGER m0r_trunc AFTER TRUNCATE ON codex_usage_samples
        FOR EACH STATEMENT EXECUTE FUNCTION m0r.trg_trunc_codex();
    CREATE TRIGGER m0r_noupd BEFORE UPDATE ON codex_usage_samples
        FOR EACH ROW EXECUTE FUNCTION m0r.trg_no_update();

    -- ---- verify: recompute every rollup from raw, count the differences both ways
    EXECUTE format($f$CREATE FUNCTION m0r.verify()
RETURNS TABLE (provider text, tier text, only_raw bigint, only_rollup bigint) LANGUAGE sql STABLE AS $b$%s
    SELECT NULL::text, NULL::text, NULL::bigint, NULL::bigint WHERE false
$b$$f$, v_verify);

    RETURN format('installed tier set %s: %s', p_set, (SELECT string_agg(name, ' + ' ORDER BY rank) FROM m0r.tier));
END
$install$;

CREATE FUNCTION m0r.tiers_of(p_set text) RETURNS TABLE (name text, secs int, rank int)
LANGUAGE sql IMMUTABLE AS $$
SELECT t.name, t.secs, (row_number() OVER (ORDER BY t.secs DESC))::int
FROM (VALUES ('6h', 21600, '{6HQ,6H30,6H30Q}'::text[]), ('1h', 3600, '{H,HQ,6HQ,6H30,6H30Q}'), ('30m', 1800, '{6H30,6H30Q}'),
             ('15m', 900, '{HQ,6HQ,6H30Q}')) t(name, secs, sets)
WHERE p_set = ANY (t.sets)
$$;

-- ---- the pass (backfill and repair) -------------------------------------------------------------------------
-- 1. capture the provider's generation; 2. enumerate the chunk keys (user, identity, 1-day chunk) from raw UNION
-- rollup into a temp table; 3. per chunk, in its own transaction: FOR KEY SHARE on the owner (no row: skip, and raw
-- rows of a missing owner are poison), the EXCLUSIVE chunk advisory lock, then fresh-snapshot statements that
-- replace the chunk's rollup rows from raw and delete the chunk keys they did not produce; 4. flip
-- ready=true, poisoned=false by compare-and-set on the captured generation, only when no poison was found. A
-- poison found sets the state like the triggers do. The caller must not be inside a transaction block.
CREATE PROCEDURE m0r.pass(p_provider text, p_from timestamptz DEFAULT NULL, p_idents uuid[] DEFAULT NULL) LANGUAGE plpgsql AS $pass$
DECLARE
    c_origin constant text := 'm0r.chunk_origin()';
    v_gen bigint; v_n int; v_i int; v_rec record; v_sql record; v_bad bigint; v_poison boolean := false;
    v_tbl text; v_ident text; v_cnt int; v_t0 timestamptz := clock_timestamp(); v_missing int := 0; v_q text;
    v_partial boolean := p_from IS NOT NULL OR p_idents IS NOT NULL; v_wr text := 'true'; v_wg text := 'true';
BEGIN
    IF p_provider NOT IN ('anthropic', 'codex') THEN RAISE EXCEPTION 'unknown provider %', p_provider; END IF;
    IF p_from IS NOT NULL AND p_from <> date_bin(interval '1 day', p_from, m0r.chunk_origin()) THEN
        RAISE EXCEPTION 'm0r.pass: p_from % is not the start of a lock chunk', p_from;
    END IF;
    v_tbl := CASE p_provider WHEN 'anthropic' THEN 'anthropic_usage_samples' ELSE 'codex_usage_samples' END;
    v_ident := CASE p_provider WHEN 'anthropic' THEN 'user_secret_id' ELSE 'provider_account_id' END;
    -- A partial pass (benchmark / targeted replacement): only the chunks at or after p_from and/or of the listed identities.
    -- It never flips the provider's state: only a full pass proves every chunk.
    IF p_from IS NOT NULL THEN
        v_wr := v_wr || format(' AND bucket_start >= %L::timestamptz', p_from);
        v_wg := v_wg || format(' AND grain_start >= %L::timestamptz', p_from);
    END IF;
    IF p_idents IS NOT NULL THEN
        v_wr := v_wr || format(' AND %I = ANY (%L::uuid[])', v_ident, p_idents::text);
        v_wg := v_wg || format(' AND %I = ANY (%L::uuid[])', v_ident, p_idents::text);
    END IF;
    SELECT generation INTO STRICT v_gen FROM m0r.state WHERE provider = p_provider;
    COMMIT;

    DROP TABLE IF EXISTS pg_temp.m0r_chunks;
    v_q := format('SELECT DISTINCT user_id, %1$I AS ident, date_bin(interval ''1 day'', bucket_start, %2$s) AS chunk FROM %3$I WHERE %4$s',
                  v_ident, c_origin, v_tbl, v_wr);
    FOR v_sql IN SELECT name FROM m0r.tier ORDER BY rank LOOP
        v_q := v_q || format(' UNION SELECT user_id, %1$I, date_bin(interval ''1 day'', grain_start, %2$s) FROM m0r.%3$I WHERE %4$s',
                             v_ident, c_origin, p_provider || '_' || v_sql.name, v_wg);
    END LOOP;
    EXECUTE format('CREATE TEMP TABLE m0r_chunks AS SELECT (row_number() OVER (ORDER BY user_id, ident, chunk))::int AS id, user_id, ident, chunk FROM (%s) c', v_q);
    CREATE UNIQUE INDEX ON pg_temp.m0r_chunks (id);
    SELECT count(*) INTO v_n FROM pg_temp.m0r_chunks;
    COMMIT;

    FOR v_i IN 1..v_n LOOP
        -- Each chunk is its own transaction (the COMMIT before the loop and at the end of every iteration starts the
        -- next one). The statements below rely on a fresh snapshot per statement taken after the chunk lock is held,
        -- which only READ COMMITTED gives: fail closed (before anything is read or written) when a session default
        -- such as default_transaction_isolation made the chunk transaction REPEATABLE READ or SERIALIZABLE.
        IF current_setting('transaction_isolation') <> 'read committed' THEN
            RAISE EXCEPTION 'm0r.pass requires READ COMMITTED chunk transactions, got %', current_setting('transaction_isolation')
                USING ERRCODE = 'feature_not_supported';
        END IF;
        SELECT * INTO STRICT v_rec FROM pg_temp.m0r_chunks WHERE id = v_i;
        PERFORM 1 FROM users WHERE id = v_rec.user_id FOR KEY SHARE;
        IF NOT FOUND THEN
            -- no owner: raw rows of a missing owner are poison, a rollup-only key has nothing to maintain
            EXECUTE format('SELECT count(*) FROM %I s WHERE s.user_id = $1 AND s.%I = $2 AND s.bucket_start >= $3 AND s.bucket_start < $3 + interval ''24 hours''', v_tbl, v_ident)
                INTO v_cnt USING v_rec.user_id, v_rec.ident, v_rec.chunk;
            IF v_cnt > 0 THEN
                v_poison := true;
                RAISE NOTICE 'm0r.pass(%): % raw rows of a missing owner in chunk %', p_provider, v_cnt, v_rec.chunk;
            END IF;
            v_missing := v_missing + 1;
            COMMIT;
            CONTINUE;
        END IF;
        PERFORM pg_advisory_xact_lock(1970959728, m0r.chunk_key(v_rec.user_id, v_rec.ident, v_rec.chunk));
        FOR v_sql IN SELECT kind, sql FROM m0r.pass_sql WHERE provider = p_provider ORDER BY (kind <> 'check'), rank LOOP
            IF v_sql.kind = 'check' THEN
                EXECUTE v_sql.sql INTO v_bad USING v_rec.user_id, v_rec.ident, v_rec.chunk;
                IF v_bad > 0 THEN
                    v_poison := true;
                    RAISE NOTICE 'm0r.pass(%): % window values the reader rejects in chunk % (they contribute nothing)', p_provider, v_bad, v_rec.chunk;
                END IF;
            ELSE
                EXECUTE v_sql.sql USING v_rec.user_id, v_rec.ident, v_rec.chunk;
            END IF;
        END LOOP;
        COMMIT;
    END LOOP;

    IF v_poison THEN
        PERFORM m0r.poison(p_provider, 'found by the pass');
    ELSIF v_partial THEN
        RAISE NOTICE 'm0r.pass(%): a partial pass does not change the state', p_provider;
    ELSE
        UPDATE m0r.state SET ready = true, poisoned = false WHERE provider = p_provider AND generation = v_gen;
        GET DIAGNOSTICS v_cnt = ROW_COUNT;
        IF v_cnt = 0 THEN
            RAISE NOTICE 'm0r.pass(%): the generation moved during the pass; not flipping ready', p_provider;
        END IF;
    END IF;
    DROP TABLE pg_temp.m0r_chunks;
    COMMIT;
    RAISE NOTICE 'm0r.pass(%): % chunks (% without an owner) in %, poison=%', p_provider, v_n, v_missing,
        clock_timestamp() - v_t0, v_poison;
END
$pass$;

-- Repair: ready=false, generation+1, then the pass.
CREATE PROCEDURE m0r.repair(p_provider text) LANGUAGE plpgsql AS $$
BEGIN
    UPDATE m0r.state SET ready = false, generation = generation + 1 WHERE provider = p_provider;
    COMMIT;
    CALL m0r.pass(p_provider);
END
$$;

-- Moves the lock-chunk boundary to origin + p_shift (a multiple of the largest tier, below 1 day). Quiescent use only (see
-- m0r.chunk_origin). Returns the new origin.
CREATE FUNCTION m0r.set_chunk_shift(p_shift interval) RETURNS timestamptz LANGUAGE plpgsql AS $f$
DECLARE
    v_secs bigint := extract(epoch FROM p_shift)::bigint; v_big int;
BEGIN
    SELECT max(secs) INTO STRICT v_big FROM m0r.tier;
    IF p_shift < interval '0' OR p_shift >= interval '1 day' OR v_secs % v_big <> 0 THEN
        RAISE EXCEPTION 'm0r.set_chunk_shift: % is not a multiple of the largest tier (% s) within one day', p_shift, v_big;
    END IF;
    EXECUTE format($d$CREATE OR REPLACE FUNCTION m0r.chunk_origin() RETURNS timestamptz LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $b$
SELECT TIMESTAMPTZ '2000-01-01 00:00:00+00' + interval '%s seconds' $b$$d$, v_secs);
    RETURN m0r.chunk_origin();
END
$f$;

SELECT m0r.install(:'tierset') AS installed;
SELECT provider, ready, poisoned, generation FROM m0r.state ORDER BY provider;
\else
  \echo 'rollup.sql: -v action=install|drop|vacuum|stats|cover|uncover (and -v tierset=H|HQ|6HQ|6H30|6H30Q for install)'
  SELECT 1/0;
\endif
