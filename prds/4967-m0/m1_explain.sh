#!/usr/bin/env bash
# Issue #4967 M1 prototype: EXPLAIN (ANALYZE, BUFFERS) of one compared statement for a case:zone, in the timing environment
# (force_custom_plan, REPEATABLE READ READ ONLY, work_mem as given). Non-normative prototype tooling.
#   m1_explain.sh <candidate> <case> <zone> <claude|codex> <work_mem> <temp_file_limit> <outfile>
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
P="$HERE/proto.sh"
CAND="${1:?}"; C="${2:?}"; Z="${3:?}"; PV="${4:?}"; WM="${5:?}"; TFL="${6:?}"; OUTF="${7:?}"
"$P" diskcheck "m1-explain-$CAND-$C" 7.5 0.2 || exit $?   # fail closed (tears the stack down, exit 3)
{ cat "$HERE/oracle.sql"
  "$P" psql -d proto -v ON_ERROR_STOP=1 -X -At -c "SELECT m1.script('$CAND', '$C', '$Z', 0, '$WM', '0', '$TFL', NULL, '$PV')" \
    | grep -v '^\\o /dev/null' | grep -v '^\\timing' | sed -E 's/^EXECUTE /EXPLAIN (ANALYZE, BUFFERS) EXECUTE /'
} | "$P" psql -d proto -v ON_ERROR_STOP=1 -X -f - >"$OUTF" 2>&1
