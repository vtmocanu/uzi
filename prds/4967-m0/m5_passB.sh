#!/usr/bin/env bash
# Issue #4967 M1 prototype, maintenance part: the full exactness pass B of the candidate AS INSTALLED on the 0.5-scale `proto` database, run AFTER the
# maintenance measurements of part C (three backdated trigger-path days, retention batches, the evid-0003 owner-delete cascade; maint_run.sh c-*).
# Derived from m4_passA.sh: ONE clock (default 2026-11-23T12:37:12Z, off the 5 minute grid and after the last trigger-path row), -v relaxed=1 (the
# cascade deleted a fleet owner and retention deleted the oldest rows: the admin identity minimum and the truncated check are relaxed, every other
# expectation and every comparison stays), nothing reloaded or regenerated.
# Non-normative prototype tooling; through proto.sh only; every psql carries -v ON_ERROR_STOP=1.
#
#   m5_passB.sh [candidate] [clock]     default candidate v3q6HQ, default clock 2026-11-23T12:37:12Z
#
# ONE psql session (compare.sql, -v nows=<clock> -v expect=84 -v relaxed=1: 14 calendars x 3 zones x 2 providers = 84 comparisons, row order
# included, strict mode so a rollup that is not ready makes the wrapper RAISE), behind a proto.sh diskcheck (7.5 docker / 0.2 scratch GiB, fails
# closed) and wrapped in proto.sh sample. Before each session: the installed state is asserted and logged (rollup ready, not poisoned, the
# extended statistics and covering indexes present and valid, the md5 of the installed function bodies); after it: the readiness again.
# The script exits non-zero unless every requested clock reports "COMPARE PASS: 84 of 84 comparisons ran, 0 errors, 0 differing rows,
# 0 failed fixture expectations". The caller sets TMPDIR under the scratch directory. Logs: .uzi/scratch/4967-proto/m5-passB-<cand>-c<i>.log
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
OUT="$ROOT/.uzi/scratch/4967-proto"
CAND="${1:-v3q6HQ}"
CLOCK="${2:-2026-11-23T12:37:12Z}"
CLOCKS=(x "$CLOCK")
IDX=(1)
PSQL=("$P" psql -d proto -v ON_ERROR_STOP=1 -X)
fail=0

state() { # <label>: the installed state, one line per fact
  "${PSQL[@]}" -At -F ' ' -c "SELECT 'state $1 ready', provider, ready, 'poisoned', poisoned FROM m0r.state ORDER BY provider" \
    -c "SELECT 'state $1 xs', count(*) FILTER (WHERE true), 'cov_valid', (SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'm0r' AND c.relname LIKE '%\_cov' AND i.indisvalid AND i.indisready) FROM pg_statistic_ext e JOIN pg_namespace n ON n.oid = e.stxnamespace WHERE n.nspname = 'm0r'" \
    -c "SELECT 'state $1 fn', p.proname, md5(p.prosrc) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'm0' AND p.proname ~ ('^$CAND' || '_') ORDER BY p.proname" \
    -c "SELECT m0.assert_ready()"
}

for i in "${IDX[@]}"; do
  now="${CLOCKS[$i]}"
  log="$OUT/m5-passB-$CAND-c$i.log"
  printf '== pass B %s clock %s (%s)\n' "$CAND" "$i" "$now" >&2
  "$P" diskcheck "m5-passB-$CAND-c$i" 7.5 0.2
  state "before-c$i" >"$OUT/m5-passB-$CAND-c$i.state-before.log"
  grep -q "^state before-c$i xs 6 cov_valid 6\$" "$OUT/m5-passB-$CAND-c$i.state-before.log" || { echo "m5_passB.sh: expected 6 extended statistics and 6 valid covering indexes (tier set 6HQ as installed)" >&2; exit 1; }
  grep -q ' ready anthropic t poisoned f$' "$OUT/m5-passB-$CAND-c$i.state-before.log" || { echo "m5_passB.sh: the anthropic rollup is not ready or is poisoned" >&2; exit 1; }
  grep -q ' ready codex t poisoned f$' "$OUT/m5-passB-$CAND-c$i.state-before.log" || { echo "m5_passB.sh: the codex rollup is not ready or is poisoned" >&2; exit 1; }
  rc=0
  { echo "SET temp_file_limit = '5GB';"; (cd "$HERE" && cat oracle.sql bounds.sql compare.sql); } |
    "$P" sample "m5-passB-$CAND-c$i" -- "${PSQL[@]}" -v "candidate=$CAND" -v "nows=$now" -v expect=84 -v relaxed=1 -f - >"$log" 2>&1 || rc=$?
  state "after-c$i" >"$OUT/m5-passB-$CAND-c$i.state-after.log" || { echo "m5_passB.sh: the rollup was not ready after clock $i" >&2; fail=1; }
  if [ "$rc" -eq 0 ] && grep -q 'COMPARE PASS: 84 of 84 comparisons ran, 0 errors, 0 differing rows, 0 failed fixture expectations' "$log"; then
    grep -E 'COMPARE PASS' "$log" | sed 's/^psql:<stdin>:[0-9]*: //' >&2
  else
    echo "m5_passB.sh: clock $i ($now) FAILED (psql rc=$rc); see $log" >&2
    grep -E 'COMPARE FAIL|ERROR' "$log" | head -3 >&2 || true
    fail=1
  fi
done
exit "$fail"
