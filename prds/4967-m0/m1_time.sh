#!/usr/bin/env bash
# Issue #4967 M1 prototype (0.5-scale measurement): time the compared STATEMENTS for a list of case:zone pairs.
# Non-normative prototype tooling; through proto.sh only; every psql carries -v ON_ERROR_STOP=1.
#
#   m1_time.sh <tag> <candidate> <runs> <providers> <work_mem> <local_work_mem|-> <stmt_timeout> <temp_file_limit> <case:zone>...
#
#   tag           label of the measurement (log and TSV names)
#   candidate     oracle | H | HQ | 6HQ | lever1 (the candidate functions / rollup must be installed first)
#   runs          timed runs per case after one warm-up (5)
#   providers     both | claude | codex
#   work_mem      session work_mem (4MB, the route's)
#   local_work_mem  SET LOCAL work_mem inside the transaction (restored at COMMIT), or - for none
#   case:zone     e.g. admin-90d:UTC; cases are those of m1.build_cases
# Per case-zone one psql session: SET plan_cache_mode = force_custom_plan, the statement PREPAREd from the candidate's
# text (m1.prep) or the oracle's, then the warm-up and the timed runs, each one REPEATABLE READ READ ONLY transaction;
# \timing on, all rows fetched to the client (\o /dev/null). Output: .uzi/scratch/4967-proto/m1-<tag>.tsv with one row
# per run: candidate case zone provider run ms; failures are rows of kind ERR (psql exit status and the ERROR text).
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
OUT="$ROOT/.uzi/scratch/4967-proto"
TAG="${1:?tag}"; CAND="${2:?candidate}"; RUNS="${3:?runs}"; PROV="${4:?providers}"; WM="${5:?work_mem}"; LWM="${6:?local wm or -}"
TMO="${7:?stmt timeout}"; TFL="${8:?temp_file_limit}"; shift 8
TSV="$OUT/m1-$TAG.tsv"
"$P" diskcheck "m1-time-$TAG" 7.5 0.2 || exit $?   # fail closed (tears the stack down, exit 3); the cap is the temp_file_limit of the script
[ "$LWM" != "-" ] || LWM=""
for cz in "$@"; do
  c="${cz%%:*}"; z="${cz#*:}"
  safe="${z//\//_}"
  scr="$OUT/m1-$TAG-$CAND-$c-$safe.sql"
  log="$OUT/m1-$TAG-$CAND-$c-$safe.log"
  "$P" psql -d proto -v ON_ERROR_STOP=1 -X -At \
     -c "SELECT m1.script('$CAND', '$c', '$z', $RUNS, '$WM', '$TMO', '$TFL', NULLIF('$LWM', ''), '$PROV')" >"$scr" || { echo "script generation failed for $cz" >&2; exit 1; }
  rc=0
  { cat "$HERE/oracle.sql"; cat "$scr"; } | "$P" psql -d proto -v ON_ERROR_STOP=1 -X -f - >"$log" 2>&1 || rc=$?
  awk -v cand="$CAND" '
    /^@@ / { c = $3; z = $4; pv = $5; r = $6; pend = 1; next }
    /^Time: / && pend { printf "%s\t%s\t%s\t%s\t%s\t%s\n", cand, c, z, pv, r, $2; pend = 0 }
  ' "$log" >>"$TSV"
  if [ "$rc" -ne 0 ]; then
    err="$(grep -m1 -E '^psql:.*ERROR|^ERROR' "$log" | tr '\t' ' ' | cut -c1-200)"
    printf 'ERR\t%s\t%s\t%s\trc=%s\t%s\n' "$CAND" "$c" "$z" "$rc" "$err" >>"$TSV"
    echo "ERR $CAND $c $z rc=$rc: $err" >&2
  else
    echo "done $CAND $c $z" >&2
  fi
done
