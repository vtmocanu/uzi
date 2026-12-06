#!/usr/bin/env bash
# Issue #4967 M1 prototype, round 2: the v2 candidates (v2.sql) for one tier set, correctness at SMALL scale.
# Non-normative prototype tooling; through proto.sh only; every psql carries -v ON_ERROR_STOP=1.
#
#   PROTO_DB=proto_small v2_validate.sh <H|HQ|6HQ>
#
# The database must be migrated and must NOT have a tier set installed. The script RESEEDS it at scale 0.02 (so the
# fixture expectations of compare.sql hold, whatever an earlier trigger path did) and therefore REFUSES the default
# database `proto` (the 0.5-scale seed) unless PROTO_V2_ALLOW_PROTO=1. Steps:
#   seed 0.02 -> install the tier set -> strict-mode negative control (the rollup is not ready: the v2 wrapper must RAISE, so a compare
#   at one clock must end in COMPARE FAIL) -> pass (both providers) -> VACUUM (ANALYZE) -> m0.assert_ready -> compare A
#   (the four default clocks, 336 comparisons, row order included) for v2<set> (mode range) and v2m<set> (mode ranges),
#   each preceded by m0.assert_ready -> drop. Logs: .uzi/scratch/4967-proto/v2v-<set>-<step>.log
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
SET="${1:?usage: v2_validate.sh <H|HQ|6HQ>}"
DB="${PROTO_DB:-proto}"
OUT="$ROOT/.uzi/scratch/4967-proto"
mkdir -p "$OUT"
if [ "$DB" = proto ] && [ "${PROTO_V2_ALLOW_PROTO:-0}" != 1 ]; then
  echo "v2_validate.sh: refusing the default database proto (set PROTO_DB=proto_small)" >&2
  exit 1
fi
PSQL=("$P" psql -d "$DB" -v ON_ERROR_STOP=1)
step() { printf '== v2 %s: %s\n' "$SET" "$*" >&2; }
log() { printf '%s/v2v-%s-%s.log' "$OUT" "$SET" "$1"; }

compare() { # <label> <mode> <candidate> [nows expect]
  local label="$1" mode="$2" cand="$3" extra=()
  [ "$#" -le 3 ] || extra=(-v "nows=$4" -v "expect=$5")
  (cd "$HERE" && cat oracle.sql bounds.sql templates.sql v2.sql compare.sql) |
    "$P" sample "v2v-$SET-$label" -- "${PSQL[@]}" -v "candidate=$cand" -v "tierset=$SET" -v "mode=$mode" "${extra[@]}" -f - >"$(log "compare-$label")" 2>&1
}

step "seed (scale 0.02) into database $DB"
"$P" diskcheck "v2v-$SET-seed" 1 0.1
"${PSQL[@]}" -v scale=0.02 -v now=2026-11-20T12:00:00Z -f - <"$HERE/seed.sql" >"$(log seed)" 2>&1

step "install"
"$P" diskcheck "v2v-$SET-install" 1.5 0.1
"${PSQL[@]}" -v action=install -v "tierset=$SET" -f - <"$HERE/rollup.sql" >"$(log install)" 2>&1

step "strict-mode negative control (rollup not ready: COMPARE FAIL expected)"
rc=0
compare strict range "v2$SET" 2026-11-20T12:00:00Z 84 || rc=$?
if [ "$rc" -eq 0 ] || ! grep -q 'COMPARE FAIL' "$(log compare-strict)" || ! grep -q 'object_not_in_prerequisite_state\|refusing the oracle fallback' "$(log compare-strict)"; then
  echo "v2_validate.sh: the strict-mode negative control did NOT fail as expected (rc=$rc)" >&2
  exit 1
fi
printf 'OK strict-mode negative control: psql rc=%s, %s\n' "$rc" "$(grep -c 'refusing the oracle fallback' "$(log compare-strict)") lines name the refusal" >&2

step "pass, vacuum, assert"
"$P" diskcheck "v2v-$SET-pass" 0.3 0.1
"${PSQL[@]}" -c "CALL m0r.pass('anthropic')" -c "CALL m0r.pass('codex')" >"$(log pass)" 2>&1
"${PSQL[@]}" -v action=vacuum -f - <"$HERE/rollup.sql" >"$(log vacuum)" 2>&1
"${PSQL[@]}" -Atc 'SELECT m0.assert_ready()' >/dev/null
"${PSQL[@]}" -Atc "SELECT provider || ' ready=' || ready || ' poisoned=' || poisoned FROM m0r.state ORDER BY 1" >&2

for mode in range ranges; do
  cand="v2$SET"
  [ "$mode" = range ] || cand="v2m$SET"
  step "compare A, $cand (mode $mode), default clocks"
  "$P" diskcheck "v2v-$SET-$cand" 0.2 0.1
  "${PSQL[@]}" -Atc 'SELECT m0.assert_ready()' >/dev/null
  compare "A-$cand" "$mode" "$cand"
  grep -E 'COMPARE (PASS|FAIL)' "$(log "compare-A-$cand")" >&2
done

step "drop"
"${PSQL[@]}" -v action=drop -f - <"$HERE/rollup.sql" >"$(log drop)" 2>&1
step "done"
