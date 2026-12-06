#!/usr/bin/env bash
# Issue #4967 M1 prototype, round 2: the v2 candidates (v2.sql) for one tier set, correctness at SMALL scale.
# Non-normative prototype tooling; through proto.sh only; every psql carries -v ON_ERROR_STOP=1.
#
#   PROTO_DB=proto_small v2_validate.sh <H|HQ|6HQ|6H30|6H30Q>
#   V2V_VARIANTS="range:oracle ranges:oracle ranges:keys ranges:pair"   (default "range:oracle ranges:oracle"; <mode>:<outer ranking>,
#                                                                         candidates v2<set>, v2m<set>, v3k<set>, v3p<set>, v3q<set>; round 3)
#
# The database must be migrated and must NOT have a tier set installed. The script RESEEDS it at scale 0.02 (so the
# fixture expectations of compare.sql hold, whatever an earlier trigger path did) and therefore REFUSES any database that is not a fresh
# small one: the default database `proto` by name (unless PROTO_V2_ALLOW_PROTO=1), and ANY database that already holds more than 100,000
# Claude sample rows (d1b_validate.sh's guard; unless PROTO_RESEED_LARGE=1), whatever its name. Steps:
#   seed 0.02 -> install the tier set -> strict-mode negative control (the rollup is not ready: the v2 wrapper must RAISE, so a compare
#   at one clock must end in COMPARE FAIL) -> pass (both providers) -> VACUUM (ANALYZE) -> m0.assert_ready -> compare A
#   (the four default clocks, 336 comparisons, row order included) for v2<set> (mode range) and v2m<set> (mode ranges),
#   each preceded by m0.assert_ready -> drop. Logs: .uzi/scratch/4967-proto/v2v-<set>-<step>.log
set -euo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
P="$HERE/proto.sh"
SET="${1:?usage: v2_validate.sh <H|HQ|6HQ|6H30|6H30Q>}"
VARIANTS="${V2V_VARIANTS:-range:oracle ranges:oracle}"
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

compare() { # <label> <mode> <rank> <candidate> [nows expect]
  local label="$1" mode="$2" rank="$3" cand="$4" extra=()
  [ "$#" -le 4 ] || extra=(-v "nows=$5" -v "expect=$6")
  (cd "$HERE" && cat oracle.sql bounds.sql templates.sql v2.sql compare.sql) |
    "$P" sample "v2v-$SET-$label" -- "${PSQL[@]}" -v "candidate=$cand" -v "tierset=$SET" -v "mode=$mode" -v "rank=$rank" "${extra[@]}" -f - >"$(log "compare-$label")" 2>&1
}

step "seed (scale 0.02) into database $DB"
big="$("${PSQL[@]}" -Atc "SELECT CASE WHEN to_regclass('anthropic_usage_samples') IS NULL THEN false ELSE (SELECT count(*) > 100000 FROM (SELECT 1 FROM anthropic_usage_samples LIMIT 100001) x) END")"
if [ "$big" != t ] && [ "$big" != f ]; then
  echo "v2_validate.sh: could not read the size of database $DB (got '$big'); refusing to reseed it" >&2
  exit 1
fi
if [ "$big" = t ] && [ "${PROTO_RESEED_LARGE:-0}" != 1 ]; then
  echo "v2_validate.sh: database $DB already holds a large seed; refusing to reseed it at 0.02 (use a small database such as proto_small, or PROTO_RESEED_LARGE=1)" >&2
  exit 1
fi
"$P" diskcheck "v2v-$SET-seed" 1 0.1
"${PSQL[@]}" -v scale=0.02 -v now=2026-11-20T12:00:00Z -f - <"$HERE/seed.sql" >"$(log seed)" 2>&1

step "install"
"$P" diskcheck "v2v-$SET-install" 1.5 0.1
"${PSQL[@]}" -v action=install -v "tierset=$SET" -f - <"$HERE/rollup.sql" >"$(log install)" 2>&1

step "strict-mode negative control (rollup not ready: COMPARE FAIL expected)"
rc=0
compare strict range oracle "v2$SET" 2026-11-20T12:00:00Z 84 || rc=$?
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

for variant in $VARIANTS; do
  mode="${variant%%:*}"; rank="${variant#*:}"
  case "$rank" in keys) cand="v3k$SET" ;; pair) cand="v3p$SET" ;; pairk) cand="v3q$SET" ;; *) if [ "$mode" = range ]; then cand="v2$SET"; else cand="v2m$SET"; fi ;; esac
  step "compare A, $cand (mode $mode, outer ranking $rank), default clocks"
  "$P" diskcheck "v2v-$SET-$cand" 0.2 0.1
  "${PSQL[@]}" -Atc 'SELECT m0.assert_ready()' >/dev/null
  compare "A-$cand" "$mode" "$rank" "$cand"
  grep -E 'COMPARE (PASS|FAIL)' "$(log "compare-A-$cand")" >&2
done

step "drop"
"${PSQL[@]}" -v action=drop -f - <"$HERE/rollup.sql" >"$(log drop)" 2>&1
step "done"
