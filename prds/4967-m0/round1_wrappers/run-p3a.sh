#!/usr/bin/env bash
# Round 1 (issue #4967 m1) ad-hoc phase wrapper, copied unchanged from the scratch directory it ran from (run from the repository root).
# Only these three comment lines were added: the unquoted expansions below are as run; shellcheck is silenced for them, not fixed.
# shellcheck disable=SC2086,SC2206,SC2034
set -u
PP=prds/4967-m0; S=.uzi/scratch/4967-proto; P=$PP/proto.sh
$PP/m1_explain.sh oracle admin-90d UTC claude 4MB 2GB $S/m1-P3-claude-explain-before.log; echo explain_before rc=$?
echo "CREATE INDEX start $(date -u +%T)"
printf "SET temp_file_limit = '5GB';\nSET maintenance_work_mem = '64MB';\n\\\\timing on\nCREATE INDEX m1_l4_claude_cov ON anthropic_usage_samples (user_id, user_secret_id, bucket_start) INCLUDE (five_hour_pct, seven_day_pct);\nSELECT pg_size_pretty(pg_relation_size('m1_l4_claude_cov')) AS idx, pg_size_pretty(pg_relation_size('anthropic_usage_samples_pkey')) AS pkey;\n" | $P psql -d proto -v ON_ERROR_STOP=1 -X -f -; echo create rc=$?
$PP/m1_time.sh P3-l4claude oracle 5 claude 4MB - 600000 5GB admin-90d:UTC
$PP/m1_explain.sh oracle admin-90d UTC claude 4MB 5GB $S/m1-P3-claude-explain-after.log; echo explain_after rc=$?
$P psql -d proto -v ON_ERROR_STOP=1 -X -c "DROP INDEX m1_l4_claude_cov"; echo drop rc=$?
