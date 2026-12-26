#!/usr/bin/env bash
# qodo-trigger.sh — ask Qodo to review a high-stakes PR's current head, at most once per head.
#
# Qodo reviews when a PR opens, reopens or becomes ready, not on later pushes
# (references/qodo.md). After a push, the lander posts `/agentic_review` once on the final
# head. This script posts it only when all of these hold:
#   - the PR head equals --expect-head, read once at the start and again right before posting;
#   - Qodo has not already reviewed that head (lib/qodo-review.sh);
#   - no human `/agentic_review` is pending for that head: newer than the PR's latest
#     force-push event, when that event moved the PR to this exact SHA. Otherwise (a
#     fast-forward push, or a later force push elsewhere followed by a fast-forward) only
#     the head commit's committer date is known; a human trigger newer than it cannot be tied
#     to this head, so the script reports QODO_TRIGGER=ambiguous and leaves it to the manual
#     path (references/qodo.md step 5);
#   - this state dir has not already posted one for that head (an atomic per-head marker).
# It does not detect a review in progress that a PR open started: run it after a push.
# Limits: a POST that lands but reports an error (the marker is then released), or two callers with
# different state dirs (separate clones) racing on one head, can cost one extra Qodo run. A push
# between the final head read and the POST can aim the review at another head while the marker
# records this one, and a SIGKILL between the marker and the POST leaves the marker: in both cases
# later calls for this head skip, so post by hand. The exact-head gate in watch-pr.sh
# --require-qodo and merge.sh stays the safeguard against a missing review.
#
# Usage: qodo-trigger.sh OWNER/REPO PR --expect-head SHA
# Prints one line: QODO_TRIGGER=posted|skipped|ambiguous|failed reason=<why> head=<sha>
# Exit: 0 posted or skipped; 2 usage; 3 head moved or a lookup failed (nothing posted);
#       4 the post failed (the marker is released so a later call can retry);
#       5 ambiguous: a human trigger may already cover this head (nothing posted).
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

# shellcheck disable=SC2016  # GraphQL and jq variables
pushed=$(gh api graphql -f 'query=query($o:String!,$r:String!,$n:Int!){repository(owner:$o,name:$r){pullRequest(number:$n){timelineItems(last:100,itemTypes:[HEAD_REF_FORCE_PUSHED_EVENT]){nodes{... on HeadRefForcePushedEvent{createdAt afterCommit{oid}}}}}}}' \
  -f "o=${REPO%/*}" -f "r=${REPO#*/}" -F "n=$PR" 2>/dev/null \
  | jq -r --arg h "$HEAD" '
      if (.errors // [] | length) != 0 then error("graphql") else . end
      | [.data.repository.pullRequest.timelineItems.nodes[] | select(.createdAt != null)]
      | (max_by(.createdAt) // null)
      | if . != null and .afterCommit.oid == $h then .createdAt else "" end') \
  || { say failed push_event_unreadable; exit 3; }
exact=1
since=$pushed
if [ -z "$since" ]; then
  exact=0
  since=$(gh api "repos/$REPO/commits/$HEAD" --jq .commit.committer.date 2>/dev/null) \
    || { say failed commit_unreadable; exit 3; }
fi
[[ $since =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]] || { say failed head_time_unreadable; exit 3; }
# shellcheck disable=SC2016  # jq variables
pending=$(jq -r --arg since "$since" '
  [.[] | select(.user.type != "Bot" and ((.user.login // "") | endswith("[bot]") | not))
   | select((.body // "" | gsub("^\\s+|\\s+$"; "")) == "/agentic_review")
   | select(.created_at > $since)] | length' <<<"$comments") || { say failed comments_unreadable; exit 3; }
if [ "$pending" != 0 ]; then
  [ "$exact" = 1 ] && { say skipped pending_trigger; exit 0; }
  say ambiguous pending_trigger_unproven; exit 5
fi

sd=$(state_dir) || { say failed state_unavailable; exit 3; }
mkdir -p "$sd/qodo-trigger" || { say failed state_unavailable; exit 3; }
marker="$sd/qodo-trigger/${REPO//\//_}-$PR-$HEAD"
atomic_mkdir "$marker" 2>/dev/null || { say skipped already_posted; exit 0; }
# One cleanup path: until the POST succeeds, every exit releases the marker exactly once, so a later
# call can retry. Signals only exit. SIGKILL cannot be trapped: a killed call leaves the marker and
# later calls report already_posted.
owned=1
trap '[ "$owned" = 1 ] && rmdir "$marker" 2>/dev/null; true' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
live=$(gh api "repos/$REPO/pulls/$PR" --jq .head.sha 2>/dev/null) || { say failed head_unreadable; exit 3; }
[ "$live" = "$HEAD" ] || { say failed "head_moved(live=$live)"; exit 3; }

if gh api -X POST "repos/$REPO/issues/$PR/comments" -f body=/agentic_review >/dev/null 2>&1; then
  owned=0
  say posted new_head
else
  say failed post_failed
  exit 4
fi
