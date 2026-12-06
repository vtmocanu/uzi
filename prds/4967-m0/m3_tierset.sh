#!/usr/bin/env bash
# Issue #4967 M1 prototype, round 3: the phases of one tier set / candidate on the 0.5-scale `proto` database. Non-normative prototype
# tooling; through proto.sh only (every heavy step behind a diskcheck and wrapped in proto.sh sample). The caller sets TMPDIR under the
# scratch directory. Logs, TSVs and EXPLAIN files are under .uzi/scratch/4967-proto/.
#
#   m3_tierset.sh build <set>                    install (6HQ, 6H30, 6H30Q, ...), pass both providers (temp_file_limit 1GB), VACUUM (ANALYZE),
#                                                load v2m<set> (rank oracle), v3k<set> (rank keys), v3p<set> (rank pair), v3q<set> (rank pairk), assert ready, build the
#                                                cases (m2.tcase, m2.eq) for the installed set
#   m3_tierset.sh oracle                         cache the oracle results of the 14 equivalence cases (once per database)
#   m3_tierset.sh stats                          extended statistics on the installed tier tables (rollup.sql -v action=stats), ANALYZE
#   m3_tierset.sh cover                          covering secondary indexes (rollup.sql -v action=cover), then VACUUM (ANALYZE)
#   m3_tierset.sh uncover                        drop the covering indexes
#   m3_tierset.sh eq <cand>                      statement equivalence against the cached oracle (14 cases x 2 providers, content AND order)
#   m3_tierset.sh time <tag> <cand>              the eight cases x UTC, Asia/Kolkata, 1 warm-up + 5 runs, work_mem 4MB (tag R3-...; TSV m2-<tag>.tsv)
#   m3_tierset.sh explain <tag> <cand> [cases]   EXPLAIN (ANALYZE, BUFFERS) of admin 90d and 30d (or the listed case:zone pairs), both providers
#   m3_tierset.sh best <set> <cand-prefix>       finalise the installed candidate (e.g. best 6HQ v3q): drop every other candidate function, write the
#                                                statement texts to prds/4967-m0/r3_best_statements.sql, VACUUM (ANALYZE), assert ready, CHECKPOINT
#   m3_tierset.sh drop                           drop the tier set and CHECKPOINT
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
R="$HERE/m2_run.sh"
O="$ROOT/.uzi/scratch/4967-proto"
sub="${1:?usage: m3_tierset.sh build|oracle|stats|cover|uncover|eq|time|explain|best|drop ...}"
shift
pq() { "$P" psql -d proto -v ON_ERROR_STOP=1 "$@"; }
step() { printf '== r3 %s\n' "$*" >&2; }
die() { echo "m3_tierset.sh: $*" >&2; exit 1; }
CZ=""
for c in owner0002-7d owner0002-30d owner0002-90d owner0001-all admin-7d admin-30d admin-90d admin-all; do
  for z in UTC Asia/Kolkata; do CZ="$CZ $c:$z"; done
done

case "$sub" in
  build)
    SET="${1:?tier set}"
    step "$SET: diskcheck, install"
    "$P" diskcheck "r3-$SET-build" 1.5 0.1 || exit $?
    pq -v action=install -v "tierset=$SET" -f - <"$HERE/rollup.sql" >"$O/m3-install-$SET.log" 2>&1 || die "install failed"
    step "$SET: pass (both providers)"
    "$P" sample "r3-$SET-build" -- "$P" psql -d proto -v ON_ERROR_STOP=1 -c "SET temp_file_limit='1GB'" -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" >"$O/m3-pass-$SET.log" 2>&1 || die "pass failed (see $O/m3-pass-$SET.log)"
    grep -E 'm0r.pass' "$O/m3-pass-$SET.log" | sed 's/^NOTICE:  //' >&2
    step "$SET: VACUUM (ANALYZE)"
    "$P" sample "r3-$SET-vacuum" -- "$P" psql -d proto -v ON_ERROR_STOP=1 -v action=vacuum -f - <"$HERE/rollup.sql" >"$O/m3-vacuum-$SET.log" 2>&1 || die "vacuum failed"
    step "$SET: load v2m, v3k, v3p; assert ready; cases"
    "$R" load "$SET" ranges oracle || die "load oracle-ranking failed"
    "$R" load "$SET" ranges keys || die "load keys failed"
    "$R" load "$SET" ranges pair || die "load pair failed"
    "$R" load "$SET" ranges pairk || die "load pairk failed"
    pq -Atc 'SELECT m0.assert_ready()' >/dev/null || die "rollup not ready"
    "$R" cases ranges >/dev/null 2>&1 || die "cases failed"
    pq -Atc "SELECT provider || ' ready=' || ready || ' poisoned=' || poisoned FROM m0r.state ORDER BY 1" >&2
    pq -Atc "SELECT 'rollup rows ' || relname || ' ' || n_live_tup FROM pg_stat_user_tables WHERE schemaname = 'm0r' ORDER BY relname" >&2
    pq -Atc "SELECT 'rollup size ' || pg_size_pretty(sum(pg_total_relation_size(c.oid))) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'm0r' AND c.relkind = 'r'" >&2
    ;;
  oracle)
    step "oracle cache: diskcheck"
    "$P" diskcheck r3-oracle-cache 7.5 0.2 || exit $?
    "$P" sample r3-oracle-cache -- "$R" oracle || die "oracle cache failed"
    ;;
  stats)
    "$P" sample r3-stats -- "$P" psql -d proto -v ON_ERROR_STOP=1 -v action=stats -f - <"$HERE/rollup.sql" >"$O/m3-stats.log" 2>&1 || die "stats failed"
    tail -3 "$O/m3-stats.log" >&2
    ;;
  cover)
    "$P" diskcheck r3-cover 4.5 0.1 || exit $?
    "$P" sample r3-cover -- "$P" psql -d proto -v ON_ERROR_STOP=1 -v action=cover -f - <"$HERE/rollup.sql" >"$O/m3-cover.log" 2>&1 || die "cover failed"
    "$P" sample r3-cover-vacuum -- "$P" psql -d proto -v ON_ERROR_STOP=1 -v action=vacuum -f - <"$HERE/rollup.sql" >"$O/m3-cover-vacuum.log" 2>&1 || die "vacuum failed"
    pq -Atc "SELECT 'index ' || indexrelid::regclass || ' ' || pg_size_pretty(pg_relation_size(indexrelid)) FROM pg_stat_user_indexes WHERE schemaname = 'm0r' ORDER BY 1" >&2
    pq -Atc "SELECT 'allvisible ' || c.relname || ' ' || c.relallvisible || '/' || c.relpages FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'm0r' AND c.relkind = 'r' ORDER BY 1" >&2
    ;;
  uncover)
    pq -v action=uncover -f - <"$HERE/rollup.sql" >"$O/m3-uncover.log" 2>&1 || die "uncover failed"
    tail -2 "$O/m3-uncover.log" >&2
    ;;
  eq)
    cand="${1:?candidate}"
    "$P" diskcheck "r3-eq-$cand" 7.5 0.2 || exit $?
    rc=0
    "$P" sample "r3-eq-$cand" -- "$R" check "$cand" >"$O/m3-eq-$cand.out" 2>&1 || rc=$?
    grep -E 'EQSUMMARY|NEGCTL|ERROR|FP ok' "$O/m3-eq-$cand.out" >&2 || true
    [ "$rc" -eq 0 ] || die "equivalence check of $cand failed (rc=$rc, see $O/m3-eq-$cand.out)"
    ;;
  time)
    tag="${1:?tag}"; cand="${2:?candidate}"
    [ ! -e "$O/m2-$tag.tsv" ] || die "$O/m2-$tag.tsv already exists (a previous run of tag $tag): move it away or use another tag"
    "$P" diskcheck "r3-time-$tag" 7.5 0.2 || exit $?
    rc=0
    # shellcheck disable=SC2086
    "$P" sample "r3-time-$tag" -- "$R" time "$tag" "$cand" 5 both 4MB 600s 5GB $CZ >"$O/m3-$tag.out" 2>&1 || rc=$?
    grep -E '^ERR' "$O/m3-$tag.out" >&2 || true
    [ "$rc" -eq 0 ] || die "timing $tag failed (rc=$rc, see $O/m3-$tag.out)"
    python3 -I "$HERE/m1_report.py" "$O/m2-$tag.tsv" >"$O/m3-$tag.md" || die "report failed"
    cut -d'|' -f2-12 "$O/m3-$tag.md" | grep -E 'admin|candidate' >&2 || true
    ;;
  explain)
    tag="${1:?tag}"; cand="${2:?candidate}"; shift 2
    list="${*:-admin-90d:UTC admin-90d:Asia/Kolkata admin-30d:UTC admin-30d:Asia/Kolkata}"
    "$P" diskcheck "r3-explain-$tag" 7.5 0.2 || exit $?
    for cz in $list; do
      c="${cz%%:*}"; z="${cz#*:}"
      for pv in claude codex; do
        "$R" explain "$cand" "$c" "$z" "$pv" 4MB 2GB "$O/x3-$tag-$c-${z//\//_}-$pv.txt" || die "explain failed"
      done
    done
    grep -H 'Execution Time' "$O"/x3-"$tag"-*.txt | sed 's/.*x3-//' >&2
    ;;
  best)
    SET="${1:?tier set}"; PFX="${2:?candidate prefix, e.g. v3q}"
    CAND="$PFX$SET"
    out="$HERE/r3_best_statements.sql"
    step "best: drop the other candidate functions, keep $CAND"
    pq -c "DO \$\$ DECLARE r record; BEGIN FOR r IN SELECT p.oid::regprocedure AS f FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'm0' AND p.proname ~ '^(v2|v2m|v3k|v3p|v3q)(H|HQ|6HQ|6H30|6H30Q)_' AND p.proname !~ ('^' || '$CAND' || '_') LOOP EXECUTE 'DROP FUNCTION ' || r.f; END LOOP; END \$\$" || die "drop of the other candidates failed"
    pq -Atc "SELECT string_agg(p.proname, ' ' ORDER BY p.proname) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'm0' AND p.proname ~ '^(v2|v2m|v3k|v3p|v3q)(H|HQ|6HQ|6H30|6H30Q)_'" >&2
    # shellcheck disable=SC2016
    {
      printf -- '-- Issue #4967 round 3: the statement texts of the installed candidate %s (tier set %s, extended statistics, covering indexes). Generated by
' "$CAND" "$SET"
      printf -- '-- m3_tierset.sh best (m2.to_stmt over m0.%s_core_*); non-normative prototype artifact. Parameters are $n in the order of the core function arguments:
' "$CAND"
      printf -- '-- [owner: p_user,] p_now, p_from, p_outside, p_starts, then per tier i = 1..n p_a<i>s, p_a<i>e, and the raw segments p_a0s, p_a0e (mode ranges).
'
      for sc in owner all; do
        for pv in claude codex; do
          printf '\n-- %s / %s: (%s)\n' "$sc" "$pv" "$(pq -Atc "SELECT pg_get_function_arguments(p.oid) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'm0' AND p.proname = '${CAND}_core_${sc}_${pv}'")"
          pq -Atc "SELECT m2.to_stmt('$CAND', '$sc', '$pv')"
          printf ';\n'
        done
      done
    } >"$out" || die "writing $out failed"
    "$P" sample r3-best-vacuum -- "$P" psql -d proto -v ON_ERROR_STOP=1 -v action=vacuum -f - <"$HERE/rollup.sql" >"$O/m3-best-vacuum.log" 2>&1 || die "vacuum failed"
    pq -Atc 'SELECT m0.assert_ready()' >/dev/null || die "rollup not ready"
    pq -c CHECKPOINT >/dev/null || die "checkpoint failed"
    wc -l "$out" >&2
    ;;
  drop)
    pq -v action=drop -f - <"$HERE/rollup.sql" >"$O/m3-drop.log" 2>&1 || die "drop failed"
    pq -c CHECKPOINT >/dev/null || die "checkpoint failed"
    step "dropped, checkpoint done"
    ;;
  *)
    die "usage: m3_tierset.sh build|oracle|stats|cover|uncover|eq|time|explain|best|drop ..."
    ;;
esac
