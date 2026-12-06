#!/usr/bin/env bash
# Issue #4967 M1 prototype, round 2: drive the v2 statements (v2.sql, m2_timing.sql) on the 0.5-scale `proto` database.
# Non-normative prototype tooling; through proto.sh only; every psql carries -v ON_ERROR_STOP=1.
#
#   m2_run.sh load <set> <range|ranges> [oracle|keys|pair|pairk]
#                                             load the oracle statements, templates, v2.sql and m2_timing.sql and create the
#                                             v2<set> (range) or v2m<set> (ranges) functions; with the third argument keys / pair / pairk
#                                             (mode ranges) the round-3 outer-ranking candidates v3k<set> / v3p<set> / v3q<set>; the tier set must be installed
#   m2_run.sh cases <range|ranges>            m2.tcase (the eight timing cases x 2 zones, now 12:00:00Z) and m2.eq (14 equivalence cases)
#   m2_run.sh oracle                          cache the ORACLE result of every equivalence case (m2.o_*), skipping cached ones
#   m2_run.sh check <cand>                    the equivalence check of the candidate's statements against the cached oracle (EQ lines;
#                                             non-zero exit on any difference, empty result or error)
#   m2_run.sh time <tag> <cand> <runs> <providers> <work_mem> <stmt_timeout> <temp_file_limit> <case:zone>...
#   m2_run.sh explain <cand> <case> <zone> <claude|codex> <work_mem> <temp_file_limit> <outfile>
# time: per case-zone one psql session (force_custom_plan, the statement PREPAREd from the candidate's core function text,
# one warm-up and <runs> timed runs, each one REPEATABLE READ READ ONLY transaction, \timing on, rows discarded with
# \o /dev/null), strict readiness (m0.require_ready = on, m0.assert_ready() at the start and the end). Output
# .uzi/scratch/4967-proto/m2-<tag>.tsv: one row per run: candidate case zone provider run ms; a failure is an ERR row.
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
OUT="$ROOT/.uzi/scratch/4967-proto"
NOW="${M2_NOW:-2026-11-20T12:00:00Z}"
mkdir -p "$OUT"
sub="${1:?usage: m2_run.sh load|cases|oracle|check|time|explain ...}"
shift
pq() { "$P" psql -d proto -v ON_ERROR_STOP=1 -X "$@"; }

case "$sub" in
  load)
    set_="${1:?tier set}"; mode="${2:?range|ranges}"; rank="${3:-oracle}"
    (cd "$HERE" && cat oracle.sql bounds.sql templates.sql m1_timing.sql v2.sql m2_timing.sql) |
      pq -v "tierset=$set_" -v "mode=$mode" -v "rank=$rank" -f - >"$OUT/m2-load-$set_-$mode-$rank.log" 2>&1 || { tail -5 "$OUT/m2-load-$set_-$mode-$rank.log" >&2; exit 1; }
    grep -E 'NOTICE.*candidate' "$OUT/m2-load-$set_-$mode-$rank.log" | sed 's/^psql:<stdin>:[0-9]*: //' >&2
    ;;
  cases)
    mode="${1:?range|ranges}"
    pq -c "SELECT m2.build_cases('$NOW', '$mode')" -c "SELECT m2.build_eq('$mode')" -c "SELECT count(*) AS cases FROM m2.tcase" -c "SELECT count(*) AS eq FROM m2.eq" >&2
    ;;
  oracle)
    pq -Atc 'SELECT m2.oracle_script()' >"$OUT/m2-oracle.sql" || exit 1
    { cat "$HERE/oracle.sql"; cat "$OUT/m2-oracle.sql"; } | pq -f - >"$OUT/m2-oracle.log" 2>&1 || { tail -5 "$OUT/m2-oracle.log" >&2; exit 1; }
    grep -c '^cached' "$OUT/m2-oracle.log" | sed 's/^/oracle results cached in this run: /' >&2
    ;;
  check)
    cand="${1:?candidate}"
    pq -Atc "SELECT m2.eq_script('$cand')" >"$OUT/m2-eq-$cand.sql" || exit 1
    out="$OUT/m2-eq-$cand.log"
    { cat "$HERE/oracle.sql"; cat "$OUT/m2-eq-$cand.sql"; } | pq -At -F ' ' -f - >"$out" 2>&1 || { echo "ERROR in the equivalence run of $cand:" >&2; grep -m3 -i 'error' "$out" >&2; exit 1; }
    grep -E '^(EQ|NEGCTL)' "$out"
    # EQ cand eid prov oracle_rows cand_rows only_oracle only_cand: both counts 0 and a non-empty oracle result
    n="$(grep -c '^EQ' "$out")"
    bad="$(grep '^EQ' "$out" | awk '$7 != 0 || $8 != 0 || $5 != $6 || $5 == 0 { b++ } END { print b + 0 }')"
    neg="$(grep '^NEGCTL' "$out" | awk '$(NF-1) + $NF > 0 { ok = 1 } END { print ok + 0 }')"
    echo "EQSUMMARY cand=$cand equivalence_checks=$n failing=$bad order_negative_control_detected=$neg" >&2
    [ "$n" -eq 28 ] && [ "$bad" -eq 0 ] && [ "$neg" -eq 1 ]
    ;;
  time)
    tag="${1:?tag}"; cand="${2:?candidate}"; runs="${3:?runs}"; prov="${4:?providers}"; wm="${5:?work_mem}"; tmo="${6:?stmt timeout}"; tfl="${7:?temp_file_limit}"
    shift 7
    tsv="$OUT/m2-$tag.tsv"
    for cz in "$@"; do
      c="${cz%%:*}"; z="${cz#*:}"
      safe="${z//\//_}"
      scr="$OUT/m2-$tag-$cand-$c-$safe.sql"
      log="$OUT/m2-$tag-$cand-$c-$safe.log"
      pq -At -c "SELECT m2.script('$cand', '$c', '$z', $runs, '$wm', '$tmo', '$tfl', '$prov')" >"$scr" || { echo "script generation failed for $cz" >&2; exit 1; }
      rc=0
      pq -f - <"$scr" >"$log" 2>&1 || rc=$?
      awk -v cand="$cand" '
        /^@@ / { c = $3; z = $4; pv = $5; r = $6; pend = 1; next }
        /^Time: / && pend { printf "%s\t%s\t%s\t%s\t%s\t%s\n", cand, c, z, pv, r, $2; pend = 0 }
      ' "$log" >>"$tsv"
      if [ "$rc" -ne 0 ]; then
        err="$(grep -m1 -E '^psql:.*ERROR|^ERROR' "$log" | tr '\t' ' ' | cut -c1-200)"
        printf 'ERR\t%s\t%s\t%s\trc=%s\t%s\n' "$cand" "$c" "$z" "$rc" "$err" >>"$tsv"
        echo "ERR $cand $c $z rc=$rc: $err" >&2
      else
        echo "done $cand $c $z" >&2
      fi
    done
    ;;
  explain)
    cand="${1:?}"; c="${2:?}"; z="${3:?}"; pv="${4:?}"; wm="${5:?}"; tfl="${6:?}"; outf="${7:?}"
    { pq -At -c "SELECT m2.script('$cand', '$c', '$z', 0, '$wm', '0', '$tfl', '$pv')" \
        | grep -v '^\\o /dev/null' | grep -v '^\\timing' | sed -E 's/^EXECUTE /EXPLAIN (ANALYZE, BUFFERS) EXECUTE /'
    } | pq -f - >"$outf" 2>&1
    ;;
  *)
    echo "usage: m2_run.sh load|cases|oracle|check|time|explain ..." >&2
    exit 1
    ;;
esac
