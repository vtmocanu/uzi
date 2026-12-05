#!/usr/bin/env bash
# Issue #4967 M1 prototype (part D1b): one tier set end to end at small scale. Non-normative prototype tooling.
#
#   d1b_validate.sh <H|HQ|6HQ>      needs the owned stack (proto.sh create / dbs / migrate proto); reseeds `proto`
#   d1b_validate.sh lever1          the lever-1 candidate over a fresh seed (no rollup)
#
# Steps (every one through proto.sh; logs in .uzi/scratch/4967-proto/d1b-<name>-<step>.log):
#   seed 0.02 -> rollup install -> pass (both providers) -> m0r.verify -> compare A (the four default clocks of
#   compare.sql: 12:00:00, 11:52:30, 09:37:30, 18:29:59; 3 zones x 14 calendars x 2 providers each = 336 comparisons)
#   -> trigger_path.sql -> compare B (clocks 12:37:12 and 13:07:12, the latter after the last trigger-path row;
#   -v relaxed=1 because the trigger path deletes four fleet identities; 168 comparisons) -> rollup drop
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
PSQL=("$P" psql -d proto -v ON_ERROR_STOP=1)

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

step "seed (scale 0.02)"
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
  "${PSQL[@]}" -c 'SELECT * FROM m0r.verify()' 2>&1 | tee "$(log verify)" >&2
fi

step "compare A (default clocks)"
"$P" diskcheck "d1b-$SET-compareA" 0.2 0.1
compare A

if [ "$SET" != lever1 ]; then
  step "trigger path"
  "$P" diskcheck "d1b-$SET-trigger" 0.2 0.1
  "${PSQL[@]}" -f - <"$HERE/trigger_path.sql" >"$(log trigger)" 2>&1
  grep -E 'TRIGGER PATH PASS|OK ' "$(log trigger)" | sed 's/^psql:<stdin>:[0-9]*: NOTICE:  //' >&2

  step "compare B (clocks $NOWS_B, relaxed)"
  compare B "$NOWS_B" "$EXPECT_B" 1

  step "rollup drop"
  "${PSQL[@]}" -v action=drop -f - <"$HERE/rollup.sql" >"$(log drop)" 2>&1
fi
step "done"
