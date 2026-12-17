#!/usr/bin/env bash
# Create a uzi run, retrying ONLY the label-sync rejections, then print its JSON.
#
# A label added on the forge reaches uzi's issue cache on the next poller sync, so a
# create right after labelling can be refused with "not marked as uzi's work" (or, for
# an issue filed moments ago, "issue not found on this repo's board"). Those refusals
# create nothing, so retrying them is safe. Every other error stops at once: a generic
# failure is never turned into repeated create attempts.
#
# stdout carries only uzi's --json document; uzi's stderr (the version-skew warning, the
# refusal text) stays on stderr, so `create-run.sh … | jq` is safe.
#
# After a successful create it claims the run for this session on the lander's board
# (claims.sh claim run-<id> --repo <owner/repo> --note '#<issue>'), so a run is owned from
# the moment it exists, not from its approval: a lander whose session restarts finds it with
# rearm.sh. The claim never changes the create result: stdout is still uzi's JSON and the exit
# is still 0. Claim output goes to stderr; a missing run id or repo, or a refused claim, prints
# CLAIM_FAILED run-<id>: <reason> on stderr (claim it by hand). The run is never re-created.
#
# Usage: create-run.sh <repo-id> <issue> [extra `uzi run create` flags...]
#   e.g. create-run.sh "$REPO_ID" 1909 --mr-rework
# Env: UZI_BIN (default uzi), CREATE_RETRY_SECS (default 90: one default poll interval
#   plus sync margin), CREATE_RETRY_INTERVAL (default 15), CREATE_RUN_CLAIM (default 1; 0 skips
#   the claim, e.g. when another lander will own the run), CREATE_RUN_CLAIMS (claims.sh path).
# Exit: 0 created; otherwise uzi's own exit code from the last attempt. When the retry
#   window runs out on a label-sync refusal, stderr ends with RETRY_EXHAUSTED.
set -u
REPO="${1:?usage: create-run.sh <repo-id> <issue> [uzi run create flags...]}"
ISSUE="${2:?usage: create-run.sh <repo-id> <issue> [uzi run create flags...]}"
shift 2
UZI="${UZI_BIN:-uzi}"
LIMIT="${CREATE_RETRY_SECS:-90}"
INT="${CREATE_RETRY_INTERVAL:-15}"

CLAIMS="${CREATE_RUN_CLAIMS:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../../uzi-lander/scripts" 2>/dev/null && pwd)/claims.sh}"

# claim_run <create-json>: best effort; every outcome goes to stderr, never stdout.
claim_run() {
  [ "${CREATE_RUN_CLAIM:-1}" = 0 ] && { echo "claim skipped (CREATE_RUN_CLAIM=0)" >&2; return 0; }
  local id path
  id="$(jq -r '(.run // .) | .id // empty | strings' <<<"$1" 2>/dev/null)"
  if ! [[ "$id" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]]; then
    echo "CLAIM_FAILED run-?: create returned no usable run id" >&2; return 0
  fi
  path="$(jq -r '(.run // .) | .repo_path // empty | strings' <<<"$1" 2>/dev/null)"
  if [ -z "$path" ]; then
    path="$("$UZI" repo list --json 2>/dev/null | jq -r --arg r "$REPO" \
      '[.[] | select(.id == $r or .path_with_namespace == $r) | .path_with_namespace] | if length == 1 then .[0] else empty end' 2>/dev/null)"
  fi
  if ! [[ "$path" =~ ^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$ ]]; then
    echo "CLAIM_FAILED run-$id: repo path unresolved for $REPO" >&2; return 0
  fi
  if [ ! -x "$CLAIMS" ] && [ ! -f "$CLAIMS" ]; then
    echo "CLAIM_FAILED run-$id: claims.sh not found at $CLAIMS" >&2; return 0
  fi
  bash "$CLAIMS" claim "run-$id" --repo "$path" --note "#$ISSUE" >&2 \
    || echo "CLAIM_FAILED run-$id: claims.sh claim refused" >&2
  return 0
}

err="$(mktemp)"
trap 'rm -f "$err"' EXIT
start=$SECONDS
while :; do
  rc=0
  out="$("$UZI" run create --repo "$REPO" --issue "$ISSUE" ${1+"$@"} --json 2>"$err")" || rc=$?
  cat "$err" >&2
  if [ "$rc" -eq 0 ]; then
    printf '%s\n' "$out"
    claim_run "$out"
    exit 0
  fi
  if ! grep -q -F -e "not marked as uzi's work" -e "issue not found on this repo's board" "$err"; then
    exit "$rc"
  fi
  if [ $((SECONDS - start + INT)) -gt "$LIMIT" ]; then
    echo "RETRY_EXHAUSTED after $((SECONDS - start))s: uzi still refuses; check the label on the forge" >&2
    exit "$rc"
  fi
  echo "label not synced yet; retrying in ${INT}s" >&2
  sleep "$INT"
done
