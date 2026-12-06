#!/usr/bin/env bash
# Issue #4967 M1 prototype, round 2: one tier set on the 0.5-scale `proto` database, in phases. Non-normative prototype
# tooling; through proto.sh only (every heavy step behind a diskcheck and wrapped in proto.sh sample).
#
#   m2_tierset.sh build <H|HQ|6HQ>     install, pass both providers (temp_file_limit 1GB), VACUUM (ANALYZE), assert ready, load
#                                      the v2 (range) and v2m (ranges) functions
#   m2_tierset.sh measure <H|HQ|6HQ>   for v2 (range): cases, equivalence check, timing (tag R2-<set>-v2); for v2m (ranges): the same
#                                      (R2-<set>-v2m); then the extended-statistics lever (rollup.sql -v action=stats) and the v2m
#                                      timing again (R2-<set>-v2m-xs); then EXPLAIN (ANALYZE, BUFFERS) of admin 90d and 30d, UTC and
#                                      Asia/Kolkata, both providers, for v2m with the statistics (x-xs-v2m<set>-*.txt)
#   m2_tierset.sh drop                 drop the tier set (rollup.sql -v action=drop) and CHECKPOINT
# The caller sets TMPDIR under the scratch directory. Logs and TSVs are under .uzi/scratch/4967-proto/.
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
R="$HERE/m2_run.sh"
O="$ROOT/.uzi/scratch/4967-proto"
sub="${1:?usage: m2_tierset.sh build|measure|drop [set]}"
SET="${2:-}"
pq() { "$P" psql -d proto -v ON_ERROR_STOP=1 "$@"; }
step() { printf '== r2 %s: %s\n' "${SET:-}" "$*" >&2; }
die() { echo "m2_tierset.sh: $*" >&2; exit 1; }
# timing <tag> <cand> <phase> [md]: one timed pass of the eight cases x two zones. Refuses a TSV of the same tag that exists (never removes
# a previous one), keeps the status of the sampled command (a failed case-zone, a missing run or an ERR row fails the step), then makes the
# report (m1_report.py fails closed too).
timing() {
  local tag="$1" cand="$2" phase="$3" rc=0
  [ ! -e "$O/m2-$tag.tsv" ] || die "$O/m2-$tag.tsv already exists (a previous run of tag $tag): move it away or use another tag"
  "$P" diskcheck "$phase" 7.5 0.2 || exit $?
  # shellcheck disable=SC2086
  "$P" sample "$phase" -- "$R" time "$tag" "$cand" 5 both 4MB 600s 5GB $CZ >"$O/m2-$tag.out" 2>&1 || rc=$?
  grep -E '^ERR' "$O/m2-$tag.out" >&2 || true
  [ "$rc" -eq 0 ] || die "timing $tag failed (rc=$rc, see $O/m2-$tag.out)"
  python3 -I "$HERE/m1_report.py" "$O/m2-$tag.tsv" >"$O/m2-$tag.md" || die "report of $tag failed"
  cut -d'|' -f2-12 "$O/m2-$tag.md" | grep -E 'admin|candidate' >&2 || true
}
# the eight timing cases x UTC and Asia/Kolkata
CZ=""
for c in owner0002-7d owner0002-30d owner0002-90d owner0001-all admin-7d admin-30d admin-90d admin-all; do
  for z in UTC Asia/Kolkata; do CZ="$CZ $c:$z"; done
done

case "$sub" in
  build)
    [ -n "$SET" ] || die "tier set required"
    step "diskcheck, install"
    "$P" diskcheck "r2-$SET-build" 1.5 0.1 || exit $?
    pq -v action=install -v "tierset=$SET" -f - <"$HERE/rollup.sql" >"$O/m2-install-$SET.log" 2>&1 || die "install failed"
    step "pass (both providers)"
    "$P" sample "r2-$SET-build" -- "$P" psql -d proto -v ON_ERROR_STOP=1 -c "SET temp_file_limit='1GB'" -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" >"$O/m2-pass-$SET.log" 2>&1 || die "pass failed (see $O/m2-pass-$SET.log)"
    grep -E 'm0r.pass' "$O/m2-pass-$SET.log" | sed 's/^NOTICE:  //' >&2
    step "VACUUM (ANALYZE)"
    "$P" sample "r2-$SET-vacuum" -- "$P" psql -d proto -v ON_ERROR_STOP=1 -v action=vacuum -f - <"$HERE/rollup.sql" >"$O/m2-vacuum-$SET.log" 2>&1 || die "vacuum failed"
    step "load v2 and v2m, assert ready"
    "$R" load "$SET" range || die "load range failed"
    "$R" load "$SET" ranges || die "load ranges failed"
    pq -Atc 'SELECT m0.assert_ready()' >/dev/null || die "rollup not ready"
    pq -Atc "SELECT provider || ' ready=' || ready || ' poisoned=' || poisoned FROM m0r.state ORDER BY 1" >&2
    pq -Atc "SELECT 'rollup rows ' || relname || ' ' || n_live_tup FROM pg_stat_user_tables WHERE schemaname = 'm0r' ORDER BY relname" >&2
    pq -Atc "SELECT 'rollup size ' || pg_size_pretty(sum(pg_total_relation_size(c.oid))) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'm0r' AND c.relkind = 'r'" >&2
    ;;
  measure)
    [ -n "$SET" ] || die "tier set required"
    for mode in range ranges; do
      cand="v2$SET"; tag="R2-$SET-v2"
      if [ "$mode" = ranges ]; then cand="v2m$SET"; tag="R2-$SET-v2m"; fi
      step "$cand: cases, equivalence"
      "$R" cases "$mode" >/dev/null 2>&1 || die "cases failed"
      "$P" diskcheck "r2-$SET-eq-$mode" 7.5 0.2 || exit $?
      rc=0
      "$P" sample "r2-$SET-eq-$mode" -- "$R" check "$cand" >"$O/m2-eq-$cand.out" 2>&1 || rc=$?
      grep -E 'EQSUMMARY|NEGCTL|ERROR|FP ok' "$O/m2-eq-$cand.out" >&2 || true
      [ "$rc" -eq 0 ] || die "equivalence check of $cand failed (rc=$rc, see $O/m2-eq-$cand.out)"
      step "$cand: timing ($tag)"
      timing "$tag" "$cand" "r2-$SET-time-$mode"
    done
    step "extended statistics, v2m timing again"
    "$P" sample "r2-$SET-stats" -- "$P" psql -d proto -v ON_ERROR_STOP=1 -v action=stats -f - <"$HERE/rollup.sql" >"$O/m2-stats-$SET.log" 2>&1 || die "stats failed"
    cand="v2m$SET"; tag="R2-$SET-v2m-xs"
    timing "$tag" "$cand" "r2-$SET-time-xs"
    step "EXPLAIN (ANALYZE, BUFFERS)"
    "$P" diskcheck "r2-$SET-explain" 7.5 0.2 || exit $?
    for cz in admin-90d:UTC admin-90d:Asia/Kolkata admin-30d:UTC admin-30d:Asia/Kolkata; do
      c="${cz%%:*}"; z="${cz#*:}"
      for pv in claude codex; do
        "$R" explain "$cand" "$c" "$z" "$pv" 4MB 2GB "$O/x-xs-$cand-$c-${z//\//_}-$pv.txt" || die "explain failed"
      done
    done
    grep -H 'Execution Time' "$O"/x-xs-"$cand"-*.txt | sed 's/.*x-xs-//' >&2
    ;;
  drop)
    step "drop"
    pq -v action=drop -f - <"$HERE/rollup.sql" >"$O/m2-drop.log" 2>&1 || die "drop failed"
    pq -c CHECKPOINT >/dev/null || die "checkpoint failed"
    step "dropped, checkpoint done"
    ;;
  *)
    die "usage: m2_tierset.sh build|measure|drop [set]"
    ;;
esac
