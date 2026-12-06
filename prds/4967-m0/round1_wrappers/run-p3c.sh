#!/usr/bin/env bash
# Round 1 (issue #4967 m1) ad-hoc phase wrapper, copied unchanged from the scratch directory it ran from (run from the repository root).
# Only these three comment lines were added: the unquoted expansions below are as run; shellcheck is silenced for them, not fixed.
# shellcheck disable=SC2086,SC2206,SC2034
set -u
PP=prds/4967-m0; S=.uzi/scratch/4967-proto; P=$PP/proto.sh
echo "BUILD start $(date -u +%T)"
(cd $PP && { echo "SET temp_file_limit = '5GB';"; cat oracle.sql bounds.sql templates.sql m1_lever2.sql; }) | $P psql -d proto -v ON_ERROR_STOP=1 -v from=2026-11-13T00:00:00Z -X -q -f - 2>&1 | grep -v 'NOTICE\|DETAIL\|cascades'; echo build rc=${PIPESTATUS[1]}
echo "BUILD end $(date -u +%T)"
$PP/m1_check.sh lever2 admin-7d:UTC admin-7d:Asia/Kolkata; echo check rc=$?
$PP/m1_time.sh P3-l2 lever2 5 both 4MB - 600000 5GB admin-7d:UTC admin-7d:Asia/Kolkata
$PP/m1_time.sh P3-l2 oracle 5 both 4MB - 600000 5GB admin-7d:Asia/Kolkata
$PP/m1_explain.sh lever2 admin-7d UTC codex 4MB 5GB $S/m1-P3-l2-explain.log; echo explain rc=$?
$P psql -d proto -v ON_ERROR_STOP=1 -X -c "DROP TABLE m1.codex_win" -c "DROP FUNCTION m0.lever2_owner_codex(uuid, timestamptz, timestamptz, timestamptz, timestamptz[], timestamptz[])" -c "DROP FUNCTION m0.lever2_all_codex(timestamptz, timestamptz, timestamptz, timestamptz[], timestamptz[])"; echo drop rc=$?
