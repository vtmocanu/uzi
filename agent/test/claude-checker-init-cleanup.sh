#!/usr/bin/env bash
# claude-checker-init-cleanup.sh <T> <NAME>
#
# Host-side cleanup after a probe run whose container was started as
#
#   T=$(mktemp -d "$W/.uzi/scratch/probe-tmp.XXXXXX"); mkdir "$T/work"
#   NAME="cdr-probe-$(basename "$T")"; CID="$T/cid"
#   timeout -k 30 1500 docker run --rm --init --name "$NAME" --cidfile "$CID" ...
#   bash agent/test/claude-checker-init-cleanup.sh "$T" "$NAME"
#
# It removes the probe temp dir <T> only once it has proven that no container
# the probe started is still alive, and it removes at most the one container
# the host itself recorded as the probe's own.
#
# Ownership evidence is the host-recorded pair: the NAME argument (which must
# be exactly cdr-probe-<basename of T>) and the full 64-hex container ID the
# docker client wrote to <T>/cid. Nothing else is ever removed.
#
# Contract (every failure: exit 1, <T> kept, exactly one stderr line prefixed
# "claude-checker-init-cleanup: ", docker output never echoed, no `docker rm`
# issued on a failure path before the single permitted one):
#   1. Validate inputs before any docker call. <T> is an existing, non-symlink
#      directory that is a direct child of <repo>/.uzi/scratch named
#      probe-tmp.<chars>; the repo root derives from this script's location,
#      never from git. <NAME> equals cdr-probe-<basename of T>. <T>/cid, when
#      present, is a regular non-symlink file holding exactly 64 lowercase hex
#      digits, with at most one trailing newline tolerated (the docker client
#      writes none). A present-but-malformed cid is "recorded ID invalid": not
#      a failure by itself, it only forbids removing a remaining container.
#   2. Query `docker ps -a --no-trunc` by anchored name and, only with a valid
#      recorded ID, by id. Every query must exit 0 within the timeout and every
#      output line must be "<64 lowercase hex> <name>" with one space. A reply
#      over 64 KiB fails, and a NUL byte reads as '?', so it never passes.
#      Anything else fails. The remaining set is the distinct union of lines.
#   3. Nothing remains: chmod the tree writable (the CLI leaves
#      .uzi-claude-config read-only), remove <T>, exit 0.
#   4. Exactly one distinct line remains, its ID equals the valid recorded ID
#      and its name equals NAME: `docker rm -f <full id>`, re-run the step 2
#      queries (all must succeed and be empty), then remove <T>, exit 0.
#   5. Anything else (query error, timeout, malformed line, container with no
#      valid recorded ID, more than one distinct line, ID or name mismatch,
#      rm failure, container still present afterwards) fails.
#
# Every docker call runs as `timeout -k 5 <secs> docker ...` with secs=30.
# UZI_PROBE_CLEANUP_TIMEOUT_SECS (a positive integer) replaces it only when
# UZI_PROBE_CLEANUP_TESTONLY=1, so a stray variable cannot shorten production
# waits; it exists for agent/test/claude-checker-init-cleanup.test.ts.
set -euo pipefail
set -E
export LC_ALL=C

PREFIX='claude-checker-init-cleanup'

fail() {
  printf '%s: %s\n' "$PREFIX" "$1" >&2
  exit 1
}
trap 'printf "%s: unexpected error\n" "$PREFIX" >&2; exit 1' ERR

# ---- 1. inputs -------------------------------------------------------------
(($# == 2)) || fail "expected exactly two arguments: <T> <NAME>"
t_arg=$1
name=$2
[[ -n $t_arg && -n $name ]] || fail "empty argument"

secs=30
if [[ ${UZI_PROBE_CLEANUP_TESTONLY:-} == 1 && -n ${UZI_PROBE_CLEANUP_TIMEOUT_SECS+x} ]]; then
  [[ $UZI_PROBE_CLEANUP_TIMEOUT_SECS =~ ^[1-9][0-9]{0,4}$ ]] || fail "invalid test-only timeout override"
  secs=$UZI_PROBE_CLEANUP_TIMEOUT_SECS
fi

repo=$(realpath -e -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." 2>/dev/null) || fail "cannot resolve repo root"
scratch=$(realpath -e -- "$repo/.uzi/scratch" 2>/dev/null) || fail "scratch dir missing"

[[ $t_arg != */ ]] || fail "T has a trailing slash"
[[ ! -L $t_arg ]] || fail "T is a symlink"
[[ -d $t_arg ]] || fail "T is not a directory"
T=$(realpath -e -- "$t_arg" 2>/dev/null) || fail "cannot resolve T"
base=${T##*/}
[[ ${T%/*} == "$scratch" ]] || fail "T is not a direct child of the scratch dir"
[[ $base =~ ^probe-tmp\.[A-Za-z0-9._-]+$ ]] || fail "T has an unexpected name"
[[ $name == "cdr-probe-$base" ]] || fail "NAME does not match T"

cid_valid=0
recorded_id=''
cid_path="$T/cid"
if [[ -e $cid_path || -L $cid_path ]] && [[ -f $cid_path && ! -L $cid_path ]]; then
  # NUL bytes become '?' so they stay malformed; the trailing x protects the
  # newlines that command substitution would strip; one trailing newline is
  # tolerated, a second one makes the content malformed. An unreadable file
  # yields empty content, so it is "recorded ID invalid" like an empty one: the
  # ERR trap and errexit are dropped inside the substitution so a failed read
  # neither prints a second line nor aborts before the name query.
  content=$(
    trap - ERR
    set +e
    head -c 200 -- "$cid_path" 2>/dev/null | tr '\0' '?'
    printf x
  )
  content=${content%x}
  content=${content%$'\n'}
  if [[ $content =~ ^[0-9a-f]{64}$ ]]; then
    cid_valid=1
    recorded_id=$content
  fi
fi

# ---- 2. queries ------------------------------------------------------------
name_re=${name//./\\.}
line_re='^[0-9a-f]{64} [^[:space:]]+$'
# A real reply is at most a few rows of about 100 bytes; anything past this is refused, never parsed.
MAX_PS_BYTES=65536
LINES=()
declare -A SEEN=()

query() {
  local filter=$1 raw rc out line
  local -a rows=()
  # The raw output keeps its record boundaries: command substitution would strip trailing newlines (so a blank-only
  # reply would read as "nothing remains") and silently drop NUL bytes. A NUL becomes '?', which no well-formed row
  # can contain (an id is hex, NAME is [A-Za-z0-9._-]), so any row carrying one fails as malformed or as a name
  # mismatch. The read is capped one byte past MAX_PS_BYTES so an oversized reply is refused, and the exit status
  # travels after a final sentinel newline, past anything docker printed.
  raw=$(
    trap - ERR
    set +e -o pipefail
    timeout -k 5 "$secs" docker ps -a --no-trunc --filter "$filter" --format '{{.ID}} {{.Names}}' 2>/dev/null \
      | head -c "$((MAX_PS_BYTES + 1))" | tr '\0' '?'
    printf '\n%s' "$?"
  )
  rc=${raw##*$'\n'}
  out=${raw%$'\n'*}
  [[ $rc == 0 ]] || fail "docker ps failed or timed out"
  ((${#out} <= MAX_PS_BYTES)) || fail "docker ps output too large"
  # Empty output means no container. Otherwise one trailing newline ends the last row; every row, including any
  # blank one left by an extra newline, must be "<64 lowercase hex> <name>".
  [[ -z $out ]] && return 0
  out=${out%$'\n'}
  mapfile -t rows <<<"$out"
  for line in "${rows[@]}"; do
    [[ $line =~ $line_re ]] || fail "malformed docker ps output"
    if [[ -z ${SEEN[$line]+x} ]]; then
      SEEN[$line]=1
      LINES+=("$line")
    fi
  done
}

run_queries() {
  LINES=()
  SEEN=()
  query "name=^${name_re}\$"
  if ((cid_valid)); then
    query "id=$recorded_id"
  fi
}

remove_t() {
  chmod -R u+rwX -- "${T:?}" 2>/dev/null || fail "could not make probe dir writable"
  rm -rf -- "${T:?}" 2>/dev/null || fail "could not remove probe dir"
  [[ ! -e $T ]] || fail "probe dir still present"
}

# ---- 3-5. decide -----------------------------------------------------------
run_queries
if ((${#LINES[@]} == 0)); then
  remove_t
  exit 0
fi

((${#LINES[@]} == 1)) || fail "more than one container remains"
((cid_valid)) || fail "container remains without a valid recorded id"
read -r line_id line_name <<<"${LINES[0]}"
[[ $line_id == "$recorded_id" ]] || fail "remaining container id differs from the recorded id"
[[ $line_name == "$name" ]] || fail "remaining container name differs from NAME"

rm_rc=0
timeout -k 5 "$secs" docker rm -f "$recorded_id" >/dev/null 2>&1 || rm_rc=$?
((rm_rc == 0)) || fail "docker rm failed or timed out"

run_queries
((${#LINES[@]} == 0)) || fail "container still present after removal"
remove_t
exit 0
