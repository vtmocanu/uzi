#!/usr/bin/env bash
# Issue #4967 M1 prototype, round 2: drive the v2 statements (v2.sql, m2_timing.sql) on the 0.5-scale `proto` database.
# Non-normative prototype tooling; through proto.sh only; every psql carries -v ON_ERROR_STOP=1.
#
#   m2_run.sh load <set> <range|ranges> [oracle|keys|pair|pairk]
#                                             load the oracle statements, templates, v2.sql and m2_timing.sql and create the
#                                             v2<set> (range) or v2m<set> (ranges) functions; with the third argument keys / pair / pairk
#                                             (mode ranges) the round-3 outer-ranking candidates v3k<set> / v3p<set> / v3q<set>; the tier set must be installed
#   m2_run.sh cases <range|ranges>            m2.tcase (the eight timing cases x 2 zones, now 12:00:00Z) and m2.eq (14 equivalence cases)
#   m2_run.sh oracle                          cache the ORACLE result of every equivalence case (m2.o_*), skipping cached ones; stores the
#                                             data fingerprint (m2.data_fp) with the cache, refuses to extend a cache without one or with a
#                                             different one. Runs its own proto.sh diskcheck first (fail closed, as every heavy step here)
#   m2_run.sh check <cand>                    the equivalence check of the candidate's statements against the cached oracle (EQ lines;
#                                             non-zero exit on any difference, empty result or error, or when the data fingerprint of the
#                                             cache (FP lines, start and end) does not match). Runs its own diskcheck first
#   m2_run.sh calibrate [table]               order-capture calibration of the check: one cached oracle result re-materialised in the same,
#                                             the reversed and a random heap order (CALIBRATE lines); non-zero unless 'same' differs in 0
#                                             rows and 'reverse' / 'random' differ in nearly every row
#   m2_run.sh time <tag> <cand> <runs> <providers> <work_mem> <stmt_timeout> <temp_file_limit> <case:zone>...
#   m2_run.sh explain <cand> <case> <zone> <claude|codex> <work_mem> <temp_file_limit> <outfile>
# time: per case-zone one psql session (force_custom_plan, the statement PREPAREd from the candidate's core function text,
# one warm-up and <runs> timed runs, each one REPEATABLE READ READ ONLY transaction, \timing on, rows discarded with
# \o /dev/null), strict readiness (m0.require_ready = on, m0.assert_ready() at the start and the end). Output
# .uzi/scratch/4967-proto/m2-<tag>.tsv: one row per run: candidate case zone provider run ms; a failure is an ERR row, and the
# command exits NON-ZERO when any case-zone failed or produced fewer rows than (runs + 1) x providers. Runs its own diskcheck first, then a CHECKPOINT,
# a wait for autovacuum to be idle (at most 60 s, else it fails) and 5 s of quiet before the first run (timings recorded before this existed had none).
# Every heavy subcommand starts with a proto.sh diskcheck (est. 7.5 docker / 0.2 scratch GiB); a failed check tears the stack down (exit 3).
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
OUT="$ROOT/.uzi/scratch/4967-proto"
NOW="${M2_NOW:-2026-11-20T12:00:00Z}"
mkdir -p "$OUT"
sub="${1:?usage: m2_run.sh load|cases|oracle|check|calibrate|time|explain ...}"
shift
pq() { "$P" psql -d proto -v ON_ERROR_STOP=1 -X "$@"; }
dcheck() { "$P" diskcheck "m2run-$1" 7.5 0.2 || exit $?; }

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
    dcheck oracle
    pq -Atc 'SELECT m2.oracle_script()' >"$OUT/m2-oracle.sql" || exit 1
    { cat "$HERE/oracle.sql"; cat "$OUT/m2-oracle.sql"; } | pq -At -f - >"$OUT/m2-oracle.log" 2>&1 || { tail -5 "$OUT/m2-oracle.log" >&2; exit 1; }
    grep -c '^cached' "$OUT/m2-oracle.log" | sed 's/^/oracle results cached in this run: /' >&2
    grep -E '^(FP stored|end FP ok)' "$OUT/m2-oracle.log" >&2
    # both fingerprint lines must be there (the stored one at the start, the end check) and name the same digest
    [ "$(grep -E '^(FP stored|end FP ok)' "$OUT/m2-oracle.log" | awk '{ print ($1 == "FP" ? $3 : $4) }' | sort -u | wc -l)" -eq 1 ] &&
      [ "$(grep -cE '^(FP stored|end FP ok)' "$OUT/m2-oracle.log")" -eq 2 ] || { echo "oracle cache: data fingerprint lines missing or different" >&2; exit 1; }
    ;;
  check)
    cand="${1:?candidate}"
    dcheck check
    pq -Atc "SELECT m2.eq_script('$cand')" >"$OUT/m2-eq-$cand.sql" || exit 1
    out="$OUT/m2-eq-$cand.log"
    { cat "$HERE/oracle.sql"; cat "$OUT/m2-eq-$cand.sql"; } | pq -At -F ' ' -f - >"$out" 2>&1 || { echo "ERROR in the equivalence run of $cand:" >&2; grep -m3 -i 'error' "$out" >&2; exit 1; }
    grep -E '^(EQ|NEGCTL|start FP|end FP)' "$out"
    # EQ cand eid prov oracle_rows cand_rows only_oracle only_cand: both counts 0 and a non-empty oracle result
    n="$(grep -c '^EQ' "$out")"
    bad="$(grep '^EQ' "$out" | awk '$7 != 0 || $8 != 0 || $5 != $6 || $5 == 0 { b++ } END { print b + 0 }')"
    neg="$(grep '^NEGCTL' "$out" | awk '$(NF-1) + $NF > 0 { ok = 1 } END { print ok + 0 }')"
    fp="$(grep -cE '^(start|end) FP ok ' "$out")"
    echo "EQSUMMARY cand=$cand equivalence_checks=$n failing=$bad order_negative_control_detected=$neg fingerprint_checks=$fp $(grep -m1 '^start FP ok ' "$out" | cut -d' ' -f3-4)" >&2
    [ "$n" -eq 28 ] && [ "$bad" -eq 0 ] && [ "$neg" -eq 1 ] && [ "$fp" -eq 2 ]
    ;;
  time)
    tag="${1:?tag}"; cand="${2:?candidate}"; runs="${3:?runs}"; prov="${4:?providers}"; wm="${5:?work_mem}"; tmo="${6:?stmt timeout}"; tfl="${7:?temp_file_limit}"
    shift 7
    tsv="$OUT/m2-$tag.tsv"
    dcheck "time-$tag"
    # timing hygiene (dba S-c): flush dirty buffers and wait until no autovacuum worker runs, then a short quiet period, before the first run
    pq -c CHECKPOINT >/dev/null || { echo "m2_run.sh time: CHECKPOINT failed" >&2; exit 1; }
    for _ in $(seq 1 30); do
      [ "$(pq -Atc "SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'autovacuum worker'")" = 0 ] && break
      sleep 2
    done
    [ "$(pq -Atc "SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'autovacuum worker'")" = 0 ] || { echo "m2_run.sh time: an autovacuum worker is still running after 60 s" >&2; exit 1; }
    sleep 5
    nprov=2; [ "$prov" = both ] || nprov=1
    want=$(( (runs + 1) * nprov ))
    failed=0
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
      got="$(grep -c '^@@ ' "$log")"
      timed="$(awk -v c="$c" -v z="$z" -v cand="$cand" '$1 == cand && $2 == c && $3 == z' "$tsv" | wc -l)"
      if [ "$rc" -ne 0 ] || [ "$got" -ne "$want" ] || [ "$timed" -lt "$want" ]; then
        err="$(grep -m1 -E '^psql:.*ERROR|^ERROR' "$log" | tr '\t' ' ' | cut -c1-200)"
        printf 'ERR\t%s\t%s\t%s\trc=%s\t%s\n' "$cand" "$c" "$z" "$rc" "${err:-runs=$got timed=$timed want=$want}" >>"$tsv"
        echo "ERR $cand $c $z rc=$rc runs=$got timed=$timed want=$want: $err" >&2
        failed=1
      else
        echo "done $cand $c $z" >&2
      fi
    done
    exit "$failed"
    ;;
  calibrate)
    tbl="${1:-m2.o_admin90_utc_1200_codex}"
    dcheck calibrate
    out="$OUT/m2-calibrate.log"
    {
      printf 'SET client_min_messages = warning;\n'
      printf 'SELECT * FROM m2.calibrate(%s::regclass, %s);\n' "'$tbl'" "'same'"
      printf 'SELECT * FROM m2.calibrate(%s::regclass, %s);\n' "'$tbl'" "'reverse'"
      printf 'SELECT * FROM m2.calibrate(%s::regclass, %s);\n' "'$tbl'" "'random'"
    } | pq -At -F ' ' -f - >"$out" 2>&1 || { echo "calibration failed:" >&2; tail -3 "$out" >&2; exit 1; }
    grep -v '^SET$' "$out" | sed 's/^/CALIBRATE /'
    # what oracle_rows copy_rows only_oracle only_copy  (the 'what' is "<table> <mode>", so the mode is field 2)
    awk '
      { mode = $2; n = $3; only = $5; ocp = $6 }
      mode == "same" && only == 0 && ocp == 0 { ok_same = 1 }
      mode == "reverse" && only >= n - 1 && ocp >= n - 1 && n > 1 { ok_rev = 1 }
      mode == "random" && (n < 20 || (only >= n * 0.9 && ocp >= n * 0.9)) { ok_rnd = 1 }
      END { exit !(ok_same && ok_rev && ok_rnd) }' "$out"
    ;;
  explain)
    cand="${1:?}"; c="${2:?}"; z="${3:?}"; pv="${4:?}"; wm="${5:?}"; tfl="${6:?}"; outf="${7:?}"
    dcheck "explain-$cand-$c"
    { pq -At -c "SELECT m2.script('$cand', '$c', '$z', 0, '$wm', '0', '$tfl', '$pv')" \
        | grep -v '^\\o /dev/null' | grep -v '^\\timing' | sed -E 's/^EXECUTE /EXPLAIN (ANALYZE, BUFFERS) EXECUTE /'
    } | pq -f - >"$outf" 2>&1
    ;;
  *)
    echo "usage: m2_run.sh load|cases|oracle|check|calibrate|time|explain ..." >&2
    exit 1
    ;;
esac
