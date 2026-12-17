#!/usr/bin/env bash
# rearm.sh — after a session restart or compaction, list what this session owns and what
# each item needs now. A restart kills the background pollers; nothing else notices that a
# claimed run then sits at its plan gate unwatched. Run this first, before any wait.
#
# Usage: rearm.sh OWNER/REPO
#
# Print-only: it never launches a poller, approves, claims or changes anything. Relaunch
# each REARM line through a verified completion route ("Waiting, uniformly"), after
# reconciling any observer that still runs.
#
# Against this session's claims for OWNER/REPO (claims.sh list --json, owner_uuid = whoami):
#   GATE     a claimed run, or a run on a claimed PR (owned-gates.sh --owner-only), waiting
#            for a person per lib/owner-gate.jq: act on it now
#   REARM    a claimed run still working: the watch-run.sh line to relaunch. No plan
#            watermark is passed (any later gate is a new one), except for a plan gate whose
#            lead is re-planning (is_revising): its newest plan_revising seq, so only the revised plan stops it
#   NEXT     a claimed run that ended, or a claimed PR: re-snapshot with takeover.sh
#   ORPHANED a claim under this session's name whose owner uuid the registry reports dead
#            (a restart that changed identity): confirm, then claim it again (no --force;
#            claims.sh takes over a dead claim and refuses a live successor)
# then RESULT=none|items|unknown COUNT=<n>.
#
# Exit codes: 0 nothing owned, 1 at least one line, 2 usage, 3 unknown (a failed or
# malformed lookup). Never reads a failed lookup as "none".
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CLAIMS="${REARM_CLAIMS:-$HERE/claims.sh}"
OWNED_GATES="${REARM_OWNED_GATES:-$HERE/owned-gates.sh}"
WATCH_RUN="$(cd "$HERE/../../uzi-watcher/scripts" 2>/dev/null && pwd)/watch-run.sh"
TAKEOVER="$HERE/takeover.sh"
# The lander step-1 stop set plus awaiting_followup, which watch-run.sh does not stop on by itself.
STOPS=completed,failed,cancelled,awaiting_approval,awaiting_input,paused,awaiting_followup

[ $# -eq 1 ] && [ -n "$1" ] || { sed -n '2,25p' "$0" >&2; exit 2; }
repo="$1"
broken() { echo "rearm: $*" >&2; echo "RESULT=unknown"; exit 3; }

who="$("$CLAIMS" whoami 2>/dev/null)" || broken "claims.sh whoami failed"
me="$(sed -n 's/^SESSION_UUID=//p' <<<"$who")"
name="$(sed -n 's/^SESSION_NAME=//p' <<<"$who")"
[ -n "$me" ] || broken "claims.sh whoami gave no SESSION_UUID"
claims="$("$CLAIMS" list --json 2>/dev/null)" || broken "claims.sh list failed"
jq -e 'type == "array" and all(.[]; (.key | type) == "string")' >/dev/null 2>&1 <<<"$claims" \
  || broken "claims list is not a JSON array of keyed claims"
# shellcheck disable=SC2016  # a jq fragment, expanded by jq
in_repo='((.repo // $repo) == $repo)'
mine="$(jq -r --arg me "$me" --arg repo "$repo" ".[] | select(.owner_uuid == \$me and $in_repo) | .key" <<<"$claims")"
orphans="$(jq -r --arg me "$me" --arg n "$name" --arg repo "$repo" \
  ".[] | select(\$n != \"\" and .owner == \$n and .owner_uuid != \$me and .live == \"dead\" and $in_repo) | \"\(.key)\t\(.owner_uuid // \"-\")\"" <<<"$claims")"

lines=()
have_pr=false
while IFS= read -r key; do
  [ -n "$key" ] || continue
  case "$key" in
    run-*)
      id="${key#run-}"
      run="$(uzi run get "$id" --json 2>/dev/null)" || broken "uzi run get $id failed"
      # A plan gate whose lead is re-planning: watch for the REVISED plan, or the poller stops
      # at once on the old gate. The watermark is the newest plan_revising marker (the server
      # derives is_revising from it), not the newest plan: a revised plan landing between the
      # two reads would otherwise be its own watermark and go unseen.
      seq=''
      if jq -e '.status == "awaiting_approval" and .is_revising == true' >/dev/null 2>&1 <<<"$run"; then
        logs="$(uzi run logs "$id" --json 2>/dev/null)" || broken "uzi run logs $id failed"
        seq="$(jq -rs '[.[] | select(.kind == "plan_revising") | .seq | numbers] | max // empty' <<<"$logs" 2>/dev/null)" \
          || broken "uzi run logs $id: not JSON"
        [ -n "$seq" ] || broken "uzi run logs $id: re-planning but no plan_revising marker"
      fi
      line="$(jq -r -L "$HERE/lib" --arg k "$key" --arg id "$id" --arg w "$WATCH_RUN" --arg t "$TAKEOVER" \
        --arg repo "$repo" --arg stops "$STOPS" --arg seq "$seq" '
        include "owner-gate";
        if (.id | type) != "string" or (.status | type) != "string" then error("run without id/status")
        elif .id != $id then error("run id does not match its claim") else . end
        | .status as $s
        | if owner_gate then
            "GATE key=\($k) run=\(.id) status=\($s) since=\(.status_since // "-") cause=\(.recovery_wait_cause // .hold_reason // "-"): act on it now"
          elif ($s == "completed" or $s == "failed" or $s == "cancelled") then
            "NEXT key=\($k) run=\(.id) status=\($s): " + (@sh "\($t) \(.id) --repo \($repo)")
          else
            (if ((.budget_total_seconds | type) == "number" and (.budget_used_seconds | type) == "number"
                 and .budget_total_seconds > .budget_used_seconds)
             then (((.budget_total_seconds - .budget_used_seconds) / 60) | ceil) else 240 end) as $max
            | "REARM key=\($k) run=\(.id) status=\($s): " + (@sh "\($w) \(.id) \($stops) 60 \($max)")
              + (if $seq == "" then "" else " " + ($seq | @sh) end)
          end' <<<"$run" 2>/dev/null)" || broken "uzi run get $id: no id/status, or an id that is not $id"
      lines+=("$line") ;;
    '#'*)
      have_pr=true
      lines+=("NEXT key=$key: $(printf '%q ' "$TAKEOVER" "${key#\#}" --repo "$repo" | sed 's/ $//')") ;;
  esac
done <<<"$mine"

if [ "$have_pr" = true ]; then
  rc=0
  gates="$("$OWNED_GATES" --owner-only "$repo" 2>/dev/null)" || rc=$?
  case "$rc" in 0|1) ;; *) broken "owned-gates.sh --owner-only rc=$rc" ;; esac
  # Runs on a claimed PR; run-<ID> claims were classified above.
  while IFS= read -r l; do lines+=("$l: act on it now"); done < <(grep '^GATE key=#' <<<"$gates" || true)
fi

while IFS=$'\t' read -r key old; do
  [ -n "$key" ] || continue
  lines+=("ORPHANED key=$key old_owner_uuid=$old: confirm it is yours, then $(printf '%q ' "$CLAIMS" claim "$key" --repo "$repo" | sed 's/ $//')")
done <<<"$orphans"

n=${#lines[@]}
[ "$n" -gt 0 ] && printf '%s\n' "${lines[@]}"
if [ "$n" -gt 0 ]; then echo "RESULT=items COUNT=$n"; exit 1; fi
echo "RESULT=none COUNT=0"
