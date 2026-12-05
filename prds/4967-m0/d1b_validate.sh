#!/usr/bin/env bash
# Issue #4967 M1 prototype (part D1b): one tier set end to end at small scale. Non-normative prototype tooling.
#
#   d1b_validate.sh <H|HQ|6HQ>      needs the owned stack (proto.sh create / dbs / migrate proto); reseeds `proto`
#   d1b_validate.sh lever1          the lever-1 candidate over a fresh seed (no rollup)
#
# Steps (every one through proto.sh; logs in .uzi/scratch/4967-proto/d1b-<name>-<step>.log):
#   seed 0.02 -> rollup install -> pass (both providers) -> m0r.verify -> compare A (clock 12:00:00)
#   -> trigger_path.sql -> compare B (off-grid clock 12:37:12) -> rollup drop
# The segmenter tiling test (segtest.sql) runs once at the start. Any failing step stops the script.
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
SET="${1:?usage: d1b_validate.sh <H|HQ|6HQ|lever1>}"
OUT="$ROOT/.uzi/scratch/4967-proto"
mkdir -p "$OUT"
NOW_A="${NOW_A:-2026-11-20T12:00:00Z}"
NOW_B="${NOW_B:-2026-11-20T12:37:12Z}"

step() { printf '== %s: %s\n' "$SET" "$*" >&2; }
log() { printf '%s/d1b-%s-%s.log' "$OUT" "$SET" "$1"; }

compare() { # <label> <clock>
  local cand="$SET" files=(oracle.sql bounds.sql templates.sql)
  if [ "$SET" = lever1 ]; then files+=(lever1.sql); else files+=(candidate.sql); fi
  files+=(compare.sql)
  (cd "$HERE" && cat "${files[@]}") |
    "$P" sample "compare-$SET-$1" -- "$P" psql -d proto -v "now=$2" -v "candidate=$cand" -v "tierset=$SET" -f - >"$(log "compare-$1")" 2>&1
  grep -E 'COMPARE (PASS|FAIL)' "$(log "compare-$1")" >&2
}

step "seed (scale 0.02)"
"$P" diskcheck "d1b-$SET-seed" 1 0.1
"$P" psql -d proto -v scale=0.02 -v now=2026-11-20T12:00:00Z -f - <"$HERE/seed.sql" >"$(log seed)" 2>&1

step "segmenter tiling test"
(cd "$HERE" && cat bounds.sql templates.sql segtest.sql) | "$P" psql -d proto -f - >"$(log segtest)" 2>&1
grep 'SEGMENTER PASS' "$(log segtest)" >&2

if [ "$SET" != lever1 ]; then
  step "rollup install, pass, verify"
  "$P" psql -d proto -v action=install -v "tierset=$SET" -f - <"$HERE/rollup.sql" >"$(log install)" 2>&1
  "$P" diskcheck "d1b-$SET-pass" 0.3 0.1
  "$P" psql -d proto -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" >"$(log pass)" 2>&1
  "$P" psql -d proto -Atc "SELECT provider || ' ready=' || ready || ' poisoned=' || poisoned || ' generation=' || generation FROM m0r.state ORDER BY 1" >&2
  "$P" psql -d proto -c 'SELECT * FROM m0r.verify()' 2>&1 | tee "$(log verify)" >&2
fi

step "compare A (clock $NOW_A)"
"$P" diskcheck "d1b-$SET-compareA" 0.2 0.1
compare A "$NOW_A"

if [ "$SET" != lever1 ]; then
  step "trigger path"
  "$P" diskcheck "d1b-$SET-trigger" 0.2 0.1
  "$P" psql -d proto -f - <"$HERE/trigger_path.sql" >"$(log trigger)" 2>&1
  grep -E 'TRIGGER PATH PASS|OK ' "$(log trigger)" | sed 's/^psql:<stdin>:[0-9]*: NOTICE:  //' >&2

  step "compare B (off-grid clock $NOW_B)"
  compare B "$NOW_B"

  step "rollup drop"
  "$P" psql -d proto -v action=drop -f - <"$HERE/rollup.sql" >"$(log drop)" 2>&1
fi
step "done"
