#!/usr/bin/env bash
# Issue #4967 M1 prototype, round 3 follow-up: the full exactness pass A of the candidate AS INSTALLED on the 0.5-scale `proto` database.
# Non-normative prototype tooling; through proto.sh only; every psql carries -v ON_ERROR_STOP=1.
#
#   m4_passA.sh <candidate> [clock-index ...]     default candidate v3q6HQ (the functions m0.<candidate>_{owner,all}_{claude,codex} that are
#                                                 installed; nothing is reloaded or regenerated), default clocks 1 2 3 4 (the four default clocks of
#                                                 compare.sql: 12:00:00Z, 11:52:30Z, 09:37:30Z, 18:29:59Z)
#
# Per clock ONE psql session (compare.sql, -v nows=<clock> -v expect=84: 14 calendars x 3 zones x 2 providers = 84 comparisons, row order
# included, strict mode so a rollup that is not ready makes the wrapper RAISE), behind a proto.sh diskcheck (7.5 docker / 0.2 scratch GiB, fails
# closed) and wrapped in proto.sh sample. Before each session: the installed state is asserted and logged (rollup ready, not poisoned, the
# extended statistics and covering indexes present and valid, the md5 of the installed function bodies); after it: the readiness again.
# The script exits non-zero unless every requested clock reports "COMPARE PASS: 84 of 84 comparisons ran, 0 errors, 0 differing rows,
# 0 failed fixture expectations". The caller sets TMPDIR under the scratch directory. Logs: .uzi/scratch/4967-proto/m4-passA-<cand>-c<i>.log
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
OUT="$ROOT/.uzi/scratch/4967-proto"
CAND="${1:-v3q6HQ}"
[ "$#" -eq 0 ] || shift
CLOCKS=(x 2026-11-20T12:00:00Z 2026-11-20T11:52:30Z 2026-11-20T09:37:30Z 2026-11-20T18:29:59Z)
IDX=("$@")
[ "${#IDX[@]}" -gt 0 ] || IDX=(1 2 3 4)
PSQL=("$P" psql -d proto -v ON_ERROR_STOP=1 -X)
fail=0

state() { # <label>: the installed state, one line per fact
  "${PSQL[@]}" -At -F ' ' -c "SELECT 'state $1 ready', provider, ready, 'poisoned', poisoned FROM m0r.state ORDER BY provider" \
    -c "SELECT 'state $1 xs', count(*) FILTER (WHERE true), 'cov_valid', (SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'm0r' AND c.relname LIKE '%\_cov' AND i.indisvalid AND i.indisready) FROM pg_statistic_ext e JOIN pg_namespace n ON n.oid = e.stxnamespace WHERE n.nspname = 'm0r'" \
    -c "SELECT 'state $1 fn', p.proname, md5(p.prosrc) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'm0' AND p.proname ~ ('^$CAND' || '_') ORDER BY p.proname" \
    -c "SELECT m0.assert_ready()"
}

for i in "${IDX[@]}"; do
  case "$i" in 1 | 2 | 3 | 4) ;; *) echo "m4_passA.sh: clock index must be 1..4 (got $i)" >&2; exit 2 ;; esac
  now="${CLOCKS[$i]}"
  log="$OUT/m4-passA-$CAND-c$i.log"
  printf '== pass A %s clock %s (%s)\n' "$CAND" "$i" "$now" >&2
  "$P" diskcheck "m4-passA-$CAND-c$i" 7.5 0.2
  state "before-c$i" >"$OUT/m4-passA-$CAND-c$i.state-before.log"
  grep -q "^state before-c$i xs 6 cov_valid 6\$" "$OUT/m4-passA-$CAND-c$i.state-before.log" || { echo "m4_passA.sh: expected 6 extended statistics and 6 valid covering indexes (tier set 6HQ as installed)" >&2; exit 1; }
  grep -q ' ready anthropic t poisoned f$' "$OUT/m4-passA-$CAND-c$i.state-before.log" || { echo "m4_passA.sh: the anthropic rollup is not ready or is poisoned" >&2; exit 1; }
  grep -q ' ready codex t poisoned f$' "$OUT/m4-passA-$CAND-c$i.state-before.log" || { echo "m4_passA.sh: the codex rollup is not ready or is poisoned" >&2; exit 1; }
  rc=0
  { echo "SET temp_file_limit = '5GB';"; (cd "$HERE" && cat oracle.sql bounds.sql compare.sql); } |
    "$P" sample "m4-passA-$CAND-c$i" -- "${PSQL[@]}" -v "candidate=$CAND" -v "nows=$now" -v expect=84 -f - >"$log" 2>&1 || rc=$?
  state "after-c$i" >"$OUT/m4-passA-$CAND-c$i.state-after.log" || { echo "m4_passA.sh: the rollup was not ready after clock $i" >&2; fail=1; }
  if [ "$rc" -eq 0 ] && grep -q 'COMPARE PASS: 84 of 84 comparisons ran, 0 errors, 0 differing rows, 0 failed fixture expectations' "$log"; then
    grep -E 'COMPARE PASS' "$log" | sed 's/^psql:<stdin>:[0-9]*: //' >&2
  else
    echo "m4_passA.sh: clock $i ($now) FAILED (psql rc=$rc); see $log" >&2
    grep -E 'COMPARE FAIL|ERROR' "$log" | head -3 >&2 || true
    fail=1
  fi
done
exit "$fail"
