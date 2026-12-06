#!/usr/bin/env bash
# Issue #4967 M1 prototype (part D1b): one tier set end to end at small scale. Non-normative prototype tooling.
#
#   d1b_validate.sh <H|HQ|6HQ>      needs the owned stack (proto.sh create / dbs / migrate <db>); RESEEDS the database
#   d1b_validate.sh lever1          the lever-1 candidate over a fresh seed (no rollup)
# The database is $PROTO_DB (default proto). It is reseeded at scale 0.02, so the script REFUSES a database that
# already holds more than 100,000 Claude sample rows (the 0.5-scale `proto`) unless PROTO_RESEED_LARGE=1. To validate
# changes without touching the large database, create a small one: proto.sh dbs proto_small; proto.sh migrate proto_small;
# PROTO_DB=proto_small d1b_validate.sh HQ.
#
# Steps (every one through proto.sh; logs in .uzi/scratch/4967-proto/d1b-<name>-<step>.log):
#   seed 0.02 -> rollup install -> pass (both providers) -> m0r.verify -> compare A (the four default clocks of
#   compare.sql: 12:00:00, 11:52:30, 09:37:30, 18:29:59; 3 zones x 14 calendars x 2 providers each = 336 comparisons)
#   -> trigger_path.sql -> compare B (clocks 12:37:12 and 13:07:12, the latter after the last trigger-path row;
#   -v relaxed=1 because the trigger path deletes four fleet identities; 168 comparisons) -> rollup drop
# The rollup state is asserted ready and not poisoned (m0.assert_ready) after the pass, before compare A, and before and
# after compare B; every compare runs in strict mode (compare.sql sets m0.require_ready), so a wrapper that would fall
# back to the oracle raises. After the pass and after the trigger path every m0r table is VACUUM (ANALYZE)d
# (rollup.sql -v action=vacuum).
# The segmenter tiling test (segtest.sql) runs once at the start. Any failing step stops the script. Every psql
# call carries -v ON_ERROR_STOP=1 (compare.sql refuses to run without it).
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
SET="${1:?usage: d1b_validate.sh <H|HQ|6HQ|lever1>}"
OUT="$ROOT/.uzi/scratch/4967-proto"
mkdir -p "$OUT"
NOWS_B="${NOWS_B:-2026-11-20T12:37:12Z,2026-11-20T13:07:12Z}"
EXPECT_B="${EXPECT_B:-168}"   # 2 clocks x 3 zones x 14 calendars x 2 providers
DB="${PROTO_DB:-proto}"
PSQL=("$P" psql -d "$DB" -v ON_ERROR_STOP=1)

assert_ready() { "${PSQL[@]}" -Atc 'SELECT m0.assert_ready()' >/dev/null && printf '== %s: rollup state asserted ready and not poisoned (%s)\n' "$SET" "$*" >&2; }

step() { printf '== %s: %s\n' "$SET" "$*" >&2; }
log() { printf '%s/d1b-%s-%s.log' "$OUT" "$SET" "$1"; }

compare() { # <label> [<nows> <expect> <relaxed>]; no clocks = the harness defaults
  local cand="$SET" files=(oracle.sql bounds.sql templates.sql) extra=()
  if [ "$SET" = lever1 ]; then files+=(lever1.sql); else files+=(candidate.sql); fi
  files+=(compare.sql)
  if [ "$#" -gt 1 ]; then extra=(-v "nows=$2" -v "expect=$3" -v "relaxed=$4"); fi
  (cd "$HERE" && cat "${files[@]}") |
    "$P" sample "compare-$SET-$1" -- "${PSQL[@]}" -v "candidate=$cand" -v "tierset=$SET" "${extra[@]}" -f - >"$(log "compare-$1")" 2>&1
  grep -E 'COMPARE (PASS|FAIL)' "$(log "compare-$1")" >&2
}

step "seed (scale 0.02) into database $DB"
big="$("${PSQL[@]}" -Atc "SELECT CASE WHEN to_regclass('anthropic_usage_samples') IS NULL THEN false ELSE (SELECT count(*) > 100000 FROM (SELECT 1 FROM anthropic_usage_samples LIMIT 100001) x) END")"
if [ "$big" = t ] && [ "${PROTO_RESEED_LARGE:-0}" != 1 ]; then
  echo "d1b_validate.sh: database $DB already holds a large seed; refusing to reseed it at 0.02 (set PROTO_DB to a small database, or PROTO_RESEED_LARGE=1)" >&2
  exit 1
fi
"$P" diskcheck "d1b-$SET-seed" 1 0.1
"${PSQL[@]}" -v scale=0.02 -v now=2026-11-20T12:00:00Z -f - <"$HERE/seed.sql" >"$(log seed)" 2>&1

step "segmenter tiling test"
(cd "$HERE" && cat bounds.sql templates.sql segtest.sql) | "${PSQL[@]}" -f - >"$(log segtest)" 2>&1
grep 'SEGMENTER PASS' "$(log segtest)" >&2

if [ "$SET" != lever1 ]; then
  step "rollup install, pass, verify"
  "${PSQL[@]}" -v action=install -v "tierset=$SET" -f - <"$HERE/rollup.sql" >"$(log install)" 2>&1
  "$P" diskcheck "d1b-$SET-pass" 0.3 0.1
  "${PSQL[@]}" -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" >"$(log pass)" 2>&1
  "${PSQL[@]}" -Atc "SELECT provider || ' ready=' || ready || ' poisoned=' || poisoned || ' generation=' || generation FROM m0r.state ORDER BY 1" >&2
  # m0r.verify() is the heavy statement here: behind its own diskcheck and with an explicit temp-file cap (PGOPTIONS is passed on by proto.sh psql)
  "$P" diskcheck "d1b-$SET-verify" 0.3 0.1
  PGOPTIONS="-c temp_file_limit=5GB" "${PSQL[@]}" -c 'SELECT * FROM m0r.verify()' 2>&1 | tee "$(log verify)" >&2
  "${PSQL[@]}" -v action=vacuum -f - <"$HERE/rollup.sql" >"$(log vacuum)" 2>&1
  assert_ready "after the pass"
fi

step "compare A (default clocks)"
"$P" diskcheck "d1b-$SET-compareA" 0.2 0.1
[ "$SET" = lever1 ] || assert_ready "before compare A"
compare A

if [ "$SET" != lever1 ]; then
  step "trigger path"
  "$P" diskcheck "d1b-$SET-trigger" 0.2 0.1
  "${PSQL[@]}" -f - <"$HERE/trigger_path.sql" >"$(log trigger)" 2>&1
  grep -E 'TRIGGER PATH PASS|OK ' "$(log trigger)" | sed 's/^psql:<stdin>:[0-9]*: NOTICE:  //' >&2
  "${PSQL[@]}" -v action=vacuum -f - <"$HERE/rollup.sql" >"$(log vacuum-after-trigger)" 2>&1

  step "compare B (clocks $NOWS_B, relaxed)"
  "$P" diskcheck "d1b-$SET-compareB" 0.2 0.1
  assert_ready "before compare B"
  compare B "$NOWS_B" "$EXPECT_B" 1
  assert_ready "after compare B"

  step "rollup drop"
  "${PSQL[@]}" -v action=drop -f - <"$HERE/rollup.sql" >"$(log drop)" 2>&1
fi
step "done"
