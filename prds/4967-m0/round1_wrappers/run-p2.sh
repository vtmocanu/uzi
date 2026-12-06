#!/usr/bin/env bash
# Round 1 (issue #4967 m1) ad-hoc phase wrapper, copied unchanged from the scratch directory it ran from (run from the repository root).
# Only these three comment lines were added: the unquoted expansions below are as run; shellcheck is silenced for them, not fixed.
# shellcheck disable=SC2086,SC2206,SC2034
# usage: run-p2.sh <tierset>
set -u
SET=$1
PP=prds/4967-m0; S=.uzi/scratch/4967-proto; P=$PP/proto.sh
Q=($P psql -d proto -v ON_ERROR_STOP=1 -X)
echo "INSTALL start $(date -u +%T)"
{ echo "SET temp_file_limit = '1GB';"; cat $PP/rollup.sql; } | "${Q[@]}" -v action=install -v tierset=$SET -f - > $S/m1-P2-$SET-install.log 2>&1; echo install rc=$?
echo "PASS start $(date -u +%T)"
"${Q[@]}" -c "SET temp_file_limit = '1GB'" -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" > $S/m1-P2-$SET-pass.log 2>&1; echo pass rc=$?
echo "PASS end $(date -u +%T)"
"${Q[@]}" -Atc "SELECT provider || ' ready=' || ready || ' poisoned=' || poisoned || ' generation=' || generation FROM m0r.state ORDER BY 1"
for t in $("${Q[@]}" -Atc "select name from m0r.tier order by secs desc"); do "${Q[@]}" -Atc "select 'rows_'||'$t', (select count(*) from m0r.anthropic_$t) as anthropic, (select count(*) from m0r.codex_$t) as codex"; done
"${Q[@]}" -Atc "select pg_size_pretty(sum(pg_total_relation_size(c.oid))) from pg_class c join pg_namespace n on n.oid=c.relnamespace where n.nspname='m0r' and c.relkind='r'"
