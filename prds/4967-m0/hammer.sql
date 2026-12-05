-- Issue #4967 M1 prototype (part D1b): the concurrency smoke. Non-normative prototype artifact.
--
-- Run four copies of this file in parallel against proto_poison (a tier set installed, rollup.sql, and the
-- poison.sql user present) together with a pass and a repair:
--   for w in 1 2 3 4; do proto.sh psql -d proto_poison -v ON_ERROR_STOP=1 -f - < hammer.sql & done
--   proto.sh psql -d proto_poison -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" \
--       -c "CALL m0r.repair('anthropic')" -c "CALL m0r.repair('codex')" & wait
--   proto.sh psql -d proto_poison -c 'SELECT * FROM m0r.verify()'      -- every count must be 0
-- Each iteration is one INSERT transaction (both providers) and one DELETE transaction (both providers): the
-- advisory chunk locks are taken in key order inside ONE statement, never across statements, so a transaction that
-- inserted and then deleted in the same chunk would upgrade its shared lock to exclusive and can deadlock with a peer
-- doing the same (PostgreSQL aborts one of them with 40P01; nothing is corrupted). No product path does that.
DO $$
DECLARE i int; b timestamptz; b2 timestamptz;
BEGIN
 FOR i IN 1..150 LOOP
   b := TIMESTAMPTZ '2026-11-01 00:00:00+00' + (floor(random()*72))::int * interval '5 minutes';
   INSERT INTO anthropic_usage_samples(user_id, user_secret_id, observed_at, enablement_rev, source, five_hour_pct, seven_day_pct)
     VALUES ('00000000-0000-4000-8000-0000000000a1','00000000-0000-4000-8000-0000000000c1', b + interval '17 seconds', 1,'usage_endpoint', (random()*100)::int, (random()*100)::int)
     ON CONFLICT DO NOTHING;
   INSERT INTO codex_usage_samples(user_id, provider_account_id, observed_at, observed_generation, observed_credential_revision, buckets)
     VALUES ('00000000-0000-4000-8000-0000000000a1','00000000-0000-4000-8000-0000000000b1', b + interval '9 seconds', 1, 1,
       jsonb_build_array(jsonb_build_object('id','h' || (i % 3), 's1', jsonb_build_object('p', (random()*100)::int, 'w', 18000, 'rd', random() < 0.3))))
     ON CONFLICT DO NOTHING;
   COMMIT;
   IF random() < 0.5 THEN
     b2 := TIMESTAMPTZ '2026-11-01 00:00:00+00' + (floor(random()*70))::int * interval '5 minutes';
     DELETE FROM anthropic_usage_samples WHERE user_id='00000000-0000-4000-8000-0000000000a1' AND bucket_start >= b2 AND bucket_start < b2 + interval '15 minutes';
     DELETE FROM codex_usage_samples WHERE user_id='00000000-0000-4000-8000-0000000000a1' AND bucket_start >= b2 + interval '5 minutes' AND bucket_start < b2 + interval '20 minutes';
   END IF;
   COMMIT;
 END LOOP;
END $$;
