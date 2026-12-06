-- Issue #4967 M1 prototype (maintenance part): the gauge fixtures and the raw history of database proto_maint.
-- Non-normative prototype artifact; run on an EMPTY migrated database before the tier set is installed:
--   proto.sh psql -d proto_maint -v ON_ERROR_STOP=1 -v n_users=120 -v per_user=10 -v hist_hours=26 -f - < maint_fixture.sql
-- It applies maint_funcs.sql first (via the caller: cat maint_funcs.sql maint_fixture.sql | ...), then creates n_users users with
-- per_user Claude tokens and per_user Codex accounts each (n_users x per_user identities per provider), their gauge rows, and
-- hist_hours hours of five minute raw history ending 65 minutes before now (so every bucket of the copy admission window is free).
\set ON_ERROR_STOP on
SET statement_timeout = 0;
SELECT date_bin(interval '5 minutes', now() - interval '65 minutes', TIMESTAMPTZ '2000-01-01 00:00:00+00') AS mb_hist_end \gset
SELECT mb.mk_identities('fleet', 'f', :n_users, :per_user, :hist_hours, :'mb_hist_end'::timestamptz) AS identities_per_provider;
ANALYZE users; ANALYZE user_secrets; ANALYZE anthropic_usage_samples; ANALYZE codex_usage_samples;
ANALYZE anthropic_rate_limits; ANALYZE codex_account_rate_limits; ANALYZE codex_provider_account; ANALYZE codex_credential_state;
SELECT 'fixture' AS what, :'mb_hist_end' AS history_end,
       (SELECT count(*) FROM mb.ident WHERE provider = 'anthropic') AS claude_idents, (SELECT count(*) FROM mb.ident WHERE provider = 'codex') AS codex_idents,
       (SELECT count(*) FROM anthropic_usage_samples) AS claude_rows, (SELECT count(*) FROM codex_usage_samples) AS codex_rows,
       (SELECT count(DISTINCT user_id) FROM anthropic_usage_samples) AS users_with_history;
