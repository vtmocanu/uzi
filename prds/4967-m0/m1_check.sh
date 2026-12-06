#!/usr/bin/env bash
# Issue #4967 M1 prototype: statement-text equivalence of a candidate's PREPAREd statements with the oracle's, per case:zone
#   m1_check.sh <candidate> <case:zone>...      prints CHECK lines (oracle rows, candidate rows, both EXCEPT ALL counts)
# Non-normative prototype tooling; through proto.sh only. Non-zero exit on any difference or error.
set -uo pipefail
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
P="$HERE/proto.sh"
CAND="${1:?candidate}"; shift
bad=0
"$P" diskcheck "m1-check-$CAND" 7.5 0.2 || exit $?   # fail closed (tears the stack down, exit 3); sessions run under proto.sh's default temp_file_limit
for cz in "$@"; do
  c="${cz%%:*}"; z="${cz#*:}"
  out="$({ cat "$HERE/oracle.sql"; "$P" psql -d proto -v ON_ERROR_STOP=1 -X -At -c "SELECT m1.check_script('$CAND', '$c', '$z')"; } | "$P" psql -d proto -v ON_ERROR_STOP=1 -X -At -F ' ' -f - 2>&1)" || { echo "ERROR $CAND $cz: $out" | head -5; bad=1; continue; }
  printf '%s\n' "$out" | grep '^CHECK'
  printf '%s\n' "$out" | grep '^CHECK' | awk '$8 != 0 || $9 != 0 || $6 == 0 { bad = 1 } END { exit bad }' || bad=1
done
exit "$bad"
