#!/usr/bin/env bash
# qodo-trigger.sh — ask Qodo to review a high-stakes PR's current head, at most once per head.
#
# Qodo reviews when a PR opens, reopens or becomes ready, not on later pushes
# (references/qodo.md). After a push, the lander posts `/agentic_review` once on the final
# head. This script posts it only when all of these hold:
#   - the PR head still equals --expect-head;
#   - Qodo has not already reviewed that head (lib/qodo-review.sh);
#   - no human `/agentic_review` is newer than the head commit's committer date
#     (a trigger is already pending for this head);
#   - this state dir has not already posted one for that head (an atomic per-head marker).
#
# Usage: qodo-trigger.sh OWNER/REPO PR --expect-head SHA
# Prints one line: QODO_TRIGGER=posted|skipped|failed reason=<why> head=<sha>
# Exit: 0 posted or skipped; 2 usage; 3 head moved or a lookup failed (nothing posted);
#       4 the post failed (the marker is removed so a later call can retry).
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=lib/state.sh
. "$HERE/lib/state.sh"
# shellcheck source=lib/qodo-review.sh
. "$HERE/lib/qodo-review.sh"

usage() { echo "usage: qodo-trigger.sh OWNER/REPO PR --expect-head SHA" >&2; exit 2; }
[ $# -eq 4 ] && [ "$3" = --expect-head ] || usage
REPO=$1; PR=$2; HEAD=$4
[[ $REPO =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || usage
[[ $PR =~ ^[1-9][0-9]*$ ]] || usage
[[ $HEAD =~ ^[0-9a-f]{40}$ ]] || usage

say() { echo "QODO_TRIGGER=$1 reason=$2 head=$HEAD"; }

live=$(gh api "repos/$REPO/pulls/$PR" --jq .head.sha 2>/dev/null) || { say failed head_unreadable; exit 3; }
[ "$live" = "$HEAD" ] || { say failed "head_moved(live=$live)"; exit 3; }

comments=$(gh api --paginate "repos/$REPO/issues/$PR/comments?per_page=100" --jq '.[]' 2>/dev/null | jq -s .) \
  || { say failed comments_unreadable; exit 3; }

reviewed=$(qodo_head_review_id "$REPO" "$HEAD" <<<"$comments") || { say failed review_unreadable; exit 3; }
[ -z "$reviewed" ] || { say skipped "reviewed(c$reviewed)"; exit 0; }

committed=$(gh api "repos/$REPO/commits/$HEAD" --jq .commit.committer.date 2>/dev/null) \
  || { say failed commit_unreadable; exit 3; }
[[ $committed =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] || { say failed commit_unreadable; exit 3; }
# shellcheck disable=SC2016  # jq variables
pending=$(jq -r --arg since "$committed" '
  [.[] | select(.user.type != "Bot" and ((.user.login // "") | endswith("[bot]") | not))
   | select((.body // "" | gsub("^\\s+|\\s+$"; "")) == "/agentic_review")
   | select(.created_at > $since)] | length' <<<"$comments") || { say failed comments_unreadable; exit 3; }
[ "$pending" = 0 ] || { say skipped pending_trigger; exit 0; }

sd=$(state_dir) || { say failed state_unavailable; exit 3; }
mkdir -p "$sd/qodo-trigger" || { say failed state_unavailable; exit 3; }
marker="$sd/qodo-trigger/${REPO//\//_}-$PR-$HEAD"
atomic_mkdir "$marker" 2>/dev/null || { say skipped already_posted; exit 0; }

if gh api -X POST "repos/$REPO/issues/$PR/comments" -f body=/agentic_review >/dev/null 2>&1; then
  say posted new_head
else
  rmdir "$marker" 2>/dev/null || true
  say failed post_failed
  exit 4
fi
