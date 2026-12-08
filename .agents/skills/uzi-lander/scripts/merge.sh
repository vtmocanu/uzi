#!/usr/bin/env bash
# merge.sh: the guarded merge, re-check the head and helper lanes at the last moment,
# admin-merge past the ruleset, then CONFIRM it merged and print the merge SHA for the
# post-merge watch. The decision to merge is the caller's; this is only the mechanics.
#
# Usage: merge.sh OWNER/REPO PR [--expect-head SHA] [--expect-closes N[,N...]|none] [--method squash|merge] [--no-admin] [--no-delete-branch] [--no-rework-check] [--main-ci-gate] [--tower-go] [--confirm-only]
# OWNER/REPO also accepts a github.com/ or https://github.com/ prefix.
#   --expect-head   reviewed full SHA or unique hex prefix (7+); resolve prefixes on the forge
#                   before comparing; a different current head refuses (exit 8)
#                   so a push that landed after your last look is never merged unseen. The
#                   merge itself passes --match-head-commit, so a push in the window between
#                   the preflight and the merge is refused by GitHub as well.
#   --expect-closes the issues this merge may close (`none` for a Refs-only PR). The union
#                   of GitHub's closingIssuesReferences (the PR body) and the closing
#                   keywords in the PR title and commit messages (they reach main in the
#                   squash commit and close issues there) must equal it exactly, or the
#                   merge refuses (exit 11); another repo's reference stays OWNER/REPO#N.
#                   Negated prose ("does not close" + an issue ref) counts everywhere.
#                   Unreadable or an incomplete commit list refuses (exit 2). Without the
#                   flag, CLOSES= is printed only.
#   --no-rework-check  skip helper guards (ONLY for a repo that is not on uzi).
#   --main-ci-gate  user-authorized low-risk fast merge into vtmocanu/uzi main only.
#                   Require the reviewed full --expect-head. Waive missing/pending/cancelled
#                   PR CI and gate the batch on main CI. Refuse known failed checks,
#                   migration files, and recognized trust-boundary or exact-head CI markers.
#                   The caller must verify eligibility. Every other merge guard still runs.
#   --tower-go      the merge-lane owner (tower) explicitly granted GO for this merge: skip
#                   the lane gate (exit 17) and print LANE=tower_go. Every other guard runs.
#   --confirm-only  do NOT merge: the PR was already merged OUT OF BAND (e.g. the harness
#                   classifier refused the in-script `gh pr merge --admin` and the user ran it
#                   via a `!` line, so merge.sh's own confirm/trail block never executed).
#                   Confirm the PR is MERGED, print MERGE_SHA, write the terminal trail line,
#                   and release the claim while retaining the trail for the post-merge CI
#                   result — the evidence merge.sh writes itself on its own merge. Exit 9 if
#                   the PR is not MERGED yet (nothing is written or released).
#   --method        squash (default; the convention for agent/issue-* branches) or merge
#                   (rarely wanted: squash subjects carry (#PR), which the CHANGELOG cites).
#   --no-admin      drop --admin (needs the ruleset satisfied: review + up-to-date + checks).
#
# Coordination: a repo-wide MERGE LOCK (<state dir>/locks/merge) serialises
# landers so two admin merges do not land seconds apart and cancel each other's `main` CI
# by concurrency; on MERGED the PR's claim is released so the shared list only shows live work,
# while its trail survives until the post-merge CI result is appended and printed.
#
# The lock is owned per invocation (pid + token in the lock dir) and broken only when its
# holder pid is gone (landers share this host), never by age alone; any other invocation,
# same session included, waits (exit 7). The exit trap removes only a lock still carrying
# this invocation's token and, once `gh pr merge` has started, only after a confirmed outcome
# (merged and confirmed, or still OPEN at the same head with no auto-merge pending); a signal
# or an unknown outcome keeps it (MERGE_LOCK_ABANDONED_IN_FORGE). Ownership is re-verified
# right before `gh pr merge` (exit 7, not merged). --tower-go waives lane policy only.
#
# Lane gate (vtmocanu/uzi into main only): re-checked under the merge lock, as the last step
# before `gh pr merge`. Self-serve (LANE=self_serve) needs all of: no
# --main-ci-gate (a tower grant); no migration or .github/workflows path in the PR; no
# release-auto.yml run queued, in progress, waiting, requested or pending; the PR contains
# current main, or merges cleanly (git merge-tree) with no file it touches changed on main
# since their merge-base (a specs/human.md overlap goes to the tower too); every
# `chore(release):` commit among main's last 50 first-parent commits tagged on origin at
# that commit; per ci.yml and kind-smoke.yml, walking main from the tip, the first commit
# with a rerun not completed green (refuse) or a decisive (not cancelled, skipped, stale or neutral)
# completed push run is green (main still running defers to the parent). A completed run
# with no conclusion is unreadable. CI slots (ci-lane.sh) schedule PR CI and are not
# checked. A push to main outside merge.sh can still land between the gate and the merge.
# UZI_LANE_LOG=<file> appends one line per merge:
#   <UTC time> MERGED #<PR> <merge sha> lane=self_serve|tower_go by=<session>
#
# Exit codes:
#   0  merged — prints MERGE_SHA=<sha>; next: watch-run-ci.sh --repo <repo> --sha <sha> --follow ...
#   1  a required check is failing on the head — not merged
#   2  usage, or required checks still pending, not yet all reported, unreadable, none
#      reported, none passed, or gh failed without a failing/pending check explaining it, or
#      the threads / code-scanning alerts / comments / ack store behind exit 5 unreadable —
#      not merged
#      Also malformed repository syntax or unreadable changelog-policy checkout/origin,
#      fetched main/PR head, merge-base or diff; no merge attempted.
#      Also unreadable PR files or live-base migration listing.
#      Also main's active workflow-run listing unreadable, empty or malformed, or a total_count
#      mismatch that persists across 4 reads (a mismatch is re-read up to 3 times, adding at
#      most 12 s of backoff per status).
#   3  gh error, or the merge command was refused (classifier block, ruleset, conflict):
#      the exact command is printed for the user to run via a `!` line. Also the PR
#      conflicting with its base (mergeable=CONFLICTING), checked before the required
#      checks because GitHub runs no pull_request CI on a conflicting PR: run land-prep.sh
#      Also an unverifiable merge-lock owner identity: no merge attempted and no
#      alternate command to execute; reconcile native identity or explicit owner overrides.
#   4  helper ownership cannot be read or parsed — no merge
#   5  every-author blockers live (lib/pr-comments.sh): ANY unresolved, non-outdated review
#      thread (CodeRabbit, Greptile, CodeQL, a human, any other author), an open
#      code-scanning alert on the head, or an unacknowledged comment / review body (listed
#      as sanitized UNTRUSTED rows). Resolve, fix or dismiss, ack-comments.sh
#      (--show ID, then ID@DIGEST); re-run.
#      A lookup behind this check that cannot be read refuses with exit 2 instead.
#   7  the merge lock is held by another live invocation (owner printed), was lost before
#      the merge call (MERGE_LOCK_LOST), is unavailable (MERGE_LOCK_UNAVAILABLE
#      reason=no_merge_lock: no state dir), or was abandoned inside gh pr merge
#      (MERGE_LOCK_ABANDONED_IN_FORGE: reconcile by hand) — no forge write
#   8  head mismatch vs --expect-head
#   9  the merge command returned but the PR is not MERGED (auto-merge deferred / async
#      mergeability lag) — poll `gh pr view --json state` yourself before the CI watch
#  10  a `chore(release):` commit's CI is still running on main: merging now would supersede
#      it and force the release to re-cut. Wait for it (or ask its releaser), then re-run.
#      Allowed: a run already IN PROGRESS in ci.yml or kind-smoke.yml when live main's file
#      keeps running main runs (#4107) and this PR does not touch it: a merge then only
#      replaces a still-pending run. Queued/pending runs, other workflows keep the refusal.
#      Exception, each run decided and named on its own: allowed when its tag is already on
#      origin at that commit AND release-ci-coverage.py reports the tag covered without the run
#      (see release_run_unneeded); any error or unknown keeps the refusal
#  11  closing references differ from --expect-closes: fix the PR body (drop the closing
#      keyword, e.g. reword "does not close #N" to "Refs #N"), then re-run
#  12  main changed changelog policy since the PR's merge-base: integrate main and
#      require fresh exact-head CI before retrying
#  13  MIGRATION_COLLISION: an added/renamed/copied migration is at or below the live base head;
#      renumber with land-prep.sh, then require fresh exact-head CI and review
#  14  active mr_rework on this MR or ci_fix on its branch — wait, or cancel and
#      confirm terminal state and inspect preserved work before retrying
#  15  CHANGELOG_FRAGMENTS_UNCITED (vtmocanu/uzi into main): the PR adds two or more
#      changelog.d/<uuid>.md fragments and no added fragment's headline (the "- **" line)
#      cites this PR number or a same-repo issue the merge closes (the CLOSES= set). Whole
#      references only: "#N", "owner/repo#N" for this repo; another repo's, "#N" followed by
#      a word byte (#420, #42x) or attached to a word (abc#42) never count. Add the PR
#      number to one headline, e.g. (#4626, #4649). 0 or 1 fragment is not checked.
#      Also exit 2 for that check: fragment list or blob unreadable, incomplete closing
#      metadata (no commits, null message, repository-less reference, null page), or a
#      non-numeric PR. A baseRefName that is not a string reads as no base (exit 2 at the
#      required-checks read). Residual gap: the closing set accepts commit-message keyword
#      forms (e.g. "Fixes: #12") that the release oracle's body grammar rejects, and a PR
#      number citation satisfies the oracle only when it recognises the PR as the released
#      commit's identity (default squash subject "(#PR)").
#  16  STACKED_BASE: the merge would delete the head branch while open PRs use it as their
#      base (GitHub then closes them, and refuses to reopen them). Retarget each listed PR
#      first (`gh pr edit N --base main`). An unreadable PR list also refuses (exit 2).
#      --no-delete-branch skips the check only when the repository's automatic head-branch
#      deletion (delete_branch_on_merge) reads false; on or unreadable, it still runs.
#  17  LANE=ask_tower reason=<reason>: the lane gate refused self-serve. Send the tower
#      MERGE?, then re-run with --tower-go after its GO. Reasons:
#      main_ci_gate_needs_tower, lane_paths, release_auto_active, base_overlap,
#      release_tag_pending, release_tag_mismatch, main_ci_red, main_ci_rerun,
#      main_ci_unknown, or <check>_unreadable (fail closed).
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/state.sh
. "$HERE/lib/state.sh"
# shellcheck source=lib/required-checks.sh
. "$HERE/lib/required-checks.sh"
# shellcheck source=lib/review-threads.sh
. "$HERE/lib/review-threads.sh"
# shellcheck source=lib/pr-comments.sh
. "$HERE/lib/pr-comments.sh"
# shellcheck source=lib/migrations.sh
. "$HERE/lib/migrations.sh"
# shellcheck source=lib/ci-fix.sh
. "$HERE/lib/ci-fix.sh"

REPO=""; PR=""; EXPECT=""; EXPECT_CLOSES=""; METHOD="squash"; ADMIN=1; DELETE=1; REWORK_CHECK=1; CONFIRM_ONLY=0; MAIN_CI_GATE=0; TOWER_GO=0; LANE_MODE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --expect-head) EXPECT="${2:?}"; shift 2;;
    --expect-closes) [ $# -ge 2 ] && [ -n "$2" ] || { echo "--expect-closes needs issue numbers or none" >&2; exit 2; }
      EXPECT_CLOSES="$2"; shift 2;;
    --method) METHOD="${2:?}"; shift 2;;
    --no-admin) ADMIN=0; shift;;
    --no-delete-branch) DELETE=0; shift;;
    --no-rework-check) REWORK_CHECK=0; shift;;
    --main-ci-gate) MAIN_CI_GATE=1; shift;;
    --tower-go) TOWER_GO=1; shift;;
    --confirm-only) CONFIRM_ONLY=1; shift;;
    -h|--help) awk 'NR>1 && /^# Coordination:/ {exit} NR>1' "$0"; exit 2;;
    -*) echo "unknown flag: $1" >&2; exit 2;;
    *) if [ -z "$REPO" ]; then REPO="$1"; elif [ -z "$PR" ]; then PR="$1"; else echo "unexpected arg: $1" >&2; exit 2; fi; shift;;
  esac
done
[ -n "$REPO" ] && [ -n "$PR" ] || { echo "usage: merge.sh OWNER/REPO PR [--expect-head SHA] [--method squash|merge] [--no-admin]" >&2; exit 2; }
case "$METHOD" in squash|merge) ;; *) echo "bad --method" >&2; exit 2;; esac
REPO=$(printf '%s' "$REPO" | tr '[:upper:]' '[:lower:]')
case "$REPO" in
  https://github.com/*) REPO=${REPO#https://github.com/} ;;
  github.com/*) REPO=${REPO#github.com/} ;;
esac
if ! [[ "$REPO" =~ ^[a-z0-9][a-z0-9-]*/[a-z0-9_.-]+$ ]]; then
  echo 'repository must be OWNER/REPO, optionally prefixed by github.com/ or https://github.com/'; exit 2
fi
case "${REPO#*/}" in .|..|*.git) echo 'repository name must not be a dot path or end in .git'; exit 2 ;; esac

pj=$(gh pr view "$PR" --repo "$REPO" --json state,headRefOid,headRefName,mergeStateStatus,mergeable,mergeCommit,baseRefName 2>/dev/null) || { echo "gh pr view failed" >&2; exit 3; }
state=$(printf '%s' "$pj" | jq -r .state); head=$(printf '%s' "$pj" | jq -r .headRefOid)
ms=$(printf '%s' "$pj" | jq -r .mergeStateStatus); mg=$(printf '%s' "$pj" | jq -r .mergeable)
base=$(printf '%s' "$pj" | jq -r 'if (.baseRefName|type) == "string" then .baseRefName else empty end')

if [ "$MAIN_CI_GATE" -eq 1 ]; then
  if [ "$REPO" != vtmocanu/uzi ] || [ "$base" != main ] || [ "$REWORK_CHECK" -ne 1 ] ||
     [ "$CONFIRM_ONLY" -ne 0 ] || ! [[ "$EXPECT" =~ ^[[:xdigit:]]{40}$ ]]; then
    echo 'MAIN_CI_GATE_REFUSED: require vtmocanu/uzi main, a full --expect-head and the writer guard; not merging'
    exit 2
  fi
fi

# The terminal evidence contract, from the ONE place that knows the true merge SHA: print
# MERGED + MERGE_SHA, append the trail's merge line (trail.sh dedupes an identical last line),
# THEN release the claim while retaining the trail for the post-merge CI result. Called after
# this script's own merge, and by --confirm-only for a merge that already happened out of band.
report_merged() {  # $1 = merge commit sha; return 1 (write NOTHING) when the sha is empty
  local sha=$1
  # GitHub can report state=MERGED before mergeCommit is populated (eventual consistency).
  # Emitting MERGE_SHA= / a bare `admin-merged ` trail / a --sha-less next command would be
  # broken terminal evidence, so refuse instead and let the caller retry.
  [ -n "$sha" ] || return 1
  echo "MERGED #$PR"; echo "MERGE_SHA=$sha"
  "$HERE/trail.sh" "#$PR" "admin-merged ${sha:0:8}" 2>/dev/null || true
  "$HERE/claims.sh" release "#$PR" 2>/dev/null || true
  if [ -n "$LANE_MODE" ] && [ -n "${UZI_LANE_LOG:-}" ]; then
    printf '%s MERGED #%s %s lane=%s by=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$PR" "$sha" "$LANE_MODE" "${my_name:-?}" \
      >> "$UZI_LANE_LOG" 2>/dev/null || echo "warning: cannot append to UZI_LANE_LOG=$UZI_LANE_LOG"
  fi
  echo "next: watch-run-ci.sh --repo $REPO --sha $sha --follow --interval 60 --max-ticks 200"
}

# --confirm-only reconciles a merge that landed OUTSIDE this script (the classifier refused
# the in-script admin merge and the user ran it via a `!` line, so the confirm/trail block
# below never ran). Write the evidence that was owed, or exit 9 if it is not merged yet —
# never a merge, never a purge of a still-open PR's claim.
if [ "$CONFIRM_ONLY" -eq 1 ]; then
  if [ "$state" = "MERGED" ]; then
    sha=$(printf '%s' "$pj" | jq -r '.mergeCommit.oid // empty')
    # Re-read a few times if the merge commit is not populated yet, rather than write an
    # empty MERGE_SHA / trail (report_merged refuses an empty sha with rc 1).
    for _ in 1 2 3; do
      [ -n "$sha" ] && break
      sleep 2
      sha=$(gh pr view "$PR" --repo "$REPO" --json mergeCommit -q '.mergeCommit.oid // empty' 2>/dev/null || true)
    done
    if report_merged "$sha"; then exit 0; fi
    echo "PR #$PR is MERGED but its merge commit is not available yet (GitHub lag); re-run --confirm-only shortly"; exit 9
  fi
  echo "PR #$PR is $state, not MERGED — nothing to confirm (run the guarded merge to land it)"; exit 9
fi

[ "$state" = "OPEN" ] || { echo "PR #$PR is $state"; exit 3; }
if [ -n "$EXPECT" ]; then
  if ! [[ "$EXPECT" =~ ^[[:xdigit:]]{7,40}$ ]]; then
    echo "bad --expect-head: require a full SHA or hex prefix of at least 7 characters" >&2; exit 2
  fi
  EXPECT=$(printf '%s' "$EXPECT" | tr 'ABCDEF' 'abcdef')
  if [ "${#EXPECT}" -lt 40 ]; then
    prefix=$EXPECT
    EXPECT=$(gh api "repos/$REPO/commits/$prefix" --jq .sha 2>/dev/null) \
      || { echo "cannot resolve --expect-head prefix $prefix uniquely; current $head; not merging" >&2; exit 3; }
    if ! [[ "$EXPECT" =~ ^[0-9a-f]{40}$ ]] || [[ "$EXPECT" != "$prefix"* ]]; then
      echo "invalid resolved --expect-head for $prefix; current $head; not merging" >&2; exit 3
    fi
  fi
  if [ "$head" != "$EXPECT" ]; then
    echo "HEAD MISMATCH: current $head, expected $EXPECT; a push landed after your last look; re-review"; exit 8
  fi
fi
echo "head=${head:0:8} mergeable=$mg mergeStateStatus=$ms"

# Closing references, as GitHub will apply them on merge (negated prose counts too).
want_closes=""
if [ -n "$EXPECT_CLOSES" ] && [ "$EXPECT_CLOSES" != none ]; then
  # Each comma-separated token: optional surrounding blanks, one optional leading '#', digits.
  want_closes=$(printf '%s\n' "$EXPECT_CLOSES" | awk -F, '{
      for (i = 1; i <= NF; i++) { t = $i; gsub(/^[ \t]+|[ \t]+$/, "", t)
        if (t !~ /^#?[0-9]+$/) { bad = 1; exit }
        sub(/^#/, "", t); print t + 0 } }
    END { if (bad) exit 1 }' | sort -n | paste -sd, -) \
    || { echo "bad --expect-closes '$EXPECT_CLOSES' (issue numbers, comma-separated, or none)" >&2; exit 2; }
fi
# What the merge can close: the PR body's closingIssuesReferences, plus closing keywords in
# the PR title and every commit message (both can reach main in the squash commit message).
# GitHub's grammar: close/closes/closed, fix/fixes/fixed, resolve/resolves/resolved,
# case-insensitive, optional colon, then #N or OWNER/REPO#N. A same-repo reference prints as
# N; another repo's keeps its OWNER/REPO#N identity. Commits come from the paginated REST list
# and must number exactly the PR's commit count (REST lists at most 250), or the read fails.
# The three reads happen exactly once (closes_fetch) into CR_*; closes_compute and the
# changelog fragment guard's closes_strict both work over those same captured strings, so
# no later check can see a different forge answer.
CR_META=""; CR_N=""; CR_PAGES=""
closes_fetch() {
  CR_META=$(gh pr view "$PR" --repo "$REPO" --json closingIssuesReferences,title 2>/dev/null) || return 1
  CR_N=$(gh api "repos/$REPO/pulls/$PR" --jq .commits 2>/dev/null) || return 1
  CR_PAGES=$(gh api "repos/$REPO/pulls/$PR/commits?per_page=100" --paginate --slurp 2>/dev/null) || return 1
}
CLOSES_JQ_DEFS='
    def norm($o; $num): if ($o // "") == "" or (($o|ascii_downcase) == ($repo|ascii_downcase))
      then ($num|tonumber|tostring) else "\($o)#\($num|tonumber)" end;
    def kw: [scan("(?i)\\b(?:close[sd]?|fix(?:e[sd])?|resolve[sd]?)\\b(?:\\s*:\\s*|\\s+|(?=#))([\\w.-]+/[\\w.-]+)?#([0-9]+)") | norm(.[0]; .[1])];'
closes_compute() {
  { printf '%s\n' "$CR_META"; printf '%s\n' "$CR_N"; printf '%s\n' "$CR_PAGES"; } | jq -ser --arg repo "$REPO" "$CLOSES_JQ_DEFS"'
    .[0] as $meta | .[1] as $n | ((.[2] // []) | add // []) as $cs
    | if (($meta|type) != "object") or ($meta|has("closingIssuesReferences")|not) or ($meta|has("title")|not)
         or (($n|type) != "number") or (($cs|length) != $n) then error("incomplete") else . end
    | ([$meta.closingIssuesReferences[]
         | norm(if .repository then "\(.repository.owner.login)/\(.repository.name)" else null end; (.number|tostring))]
       + ([$meta.title // "", ($cs[] | .commit.message // "")] | map(kw) | add))
    | unique | sort_by([test("/"), (if test("/") then . else tonumber end)]) | join(",")'
}
# The strict variant for the changelog fragment guard: the same grammar and set over the same
# CR_* strings, but any shape the lenient read tolerates (null message, repository-less
# reference, null page, zero commits) errors instead of being read as "closes nothing".
closes_strict() {
  # Each captured response must be exactly one JSON value: the joined stream below reads only
  # its first three values, so a trailing extra value would otherwise be ignored silently.
  local one
  for one in "$CR_META" "$CR_N" "$CR_PAGES"; do
    printf '%s\n' "$one" | jq -se 'length == 1' >/dev/null 2>&1 || return 1
  done
  { printf '%s\n' "$CR_META"; printf '%s\n' "$CR_N"; printf '%s\n' "$CR_PAGES"; } | jq -ser --arg repo "$REPO" "$CLOSES_JQ_DEFS"'
    def bad_ref: (type != "object") or ((.number|type) != "number") or ((.repository|type) != "object")
      or ((.repository.owner|type) != "object") or ((.repository.owner.login|type) != "string")
      or ((.repository.name|type) != "string");
    def bad_commit: (type != "object") or ((.commit|type) != "object") or ((.commit.message|type) != "string");
    .[0] as $meta | .[1] as $n | .[2] as $pages
    | if (($meta|type) != "object") or (($meta.title|type) != "string")
         or (($meta.closingIssuesReferences|type) != "array") or ([$meta.closingIssuesReferences[] | select(bad_ref)] | length > 0)
         or (($n|type) != "number") or ($n < 1) or ($n != ($n|floor))
         or (($pages|type) != "array") or ($pages|length) == 0 or ([$pages[] | select(type != "array")] | length > 0)
      then error("incomplete") else . end
    | ($pages | add) as $cs
    | if (($cs|length) != $n) or ([$cs[] | select(bad_commit)] | length > 0) then error("incomplete") else . end
    | ([$meta.closingIssuesReferences[]
         | norm("\(.repository.owner.login)/\(.repository.name)"; (.number|tostring))]
       + ([$meta.title, ($cs[] | .commit.message)] | map(kw) | add))
    | unique | sort_by([test("/"), (if test("/") then . else tonumber end)]) | join(",")'
}
closes_known=0
if closes_fetch && closes=$(closes_compute); then
  closes_known=1
  echo "CLOSES=${closes:-none}"
if [ -n "$EXPECT_CLOSES" ] && [ "$closes" != "$want_closes" ]; then
    echo "CLOSING REFERENCES MISMATCH: merging would close [${closes:-none}], expected [${want_closes:-none}]; fix the PR body (a negated \"does not close #N\" still closes) and re-run"; exit 11
  fi
else
  echo "CLOSES=unknown"
  [ -z "$EXPECT_CLOSES" ] || { echo "closing references unreadable; not merging"; exit 2; }
fi

# Helper guard: repeat after the expensive preflights. A snapshot is not a lease.
# Keep --no-rework-check restricted to repos not on uzi; no active-run bypass.
helper_guard() {
  local rl repo_id branch active n
  [ "$REWORK_CHECK" -eq 1 ] || return 0
  command -v uzi >/dev/null 2>&1 || { echo "uzi CLI absent; cannot rule out active helpers (pass --no-rework-check for a repo not on uzi)"; return 4; }
  rl=$(uzi repo list --json 2>/dev/null) && printf '%s' "$rl" | jq -e 'type=="array"' >/dev/null 2>&1 \
    || { echo "uzi repo list failed; cannot rule out active helpers"; return 4; }
  repo_id=$(printf '%s' "$rl" | jq -r --arg p "$REPO" '.[]|select(.path_with_namespace==$p)|.id' | head -1)
  if [ -n "$repo_id" ]; then
    branch=$(printf '%s' "$pj" | jq -er '.headRefName | select(type=="string" and length>0)') \
      || { echo "PR source branch unreadable; cannot rule out active helpers"; return 4; }
    branch_writers_read "$repo_id" "$branch" "$PR" \
      || { echo "$WRITERS_ERR; cannot rule out active helpers"; return 4; }
    active=$WRITERS
    print_writers_visibility
    n=$(printf '%s' "$active" | jq -se 'if length == 1 and (.[0] | type) == "array" then .[0] | length else error("bad") end' 2>/dev/null) \
      && case "$n" in ''|*[!0-9]*) false;; esac \
      || { echo "could not parse helper writers; cannot rule out active helpers"; return 4; }
    if [ "$n" -gt 0 ]; then
      printf '%s' "$active" | jq -r '.[] | "ACTIVE_HELPER=\(.id) kind=\(.kind) status=\(.status)"'
      echo "wait (mr_rework: scripts/wait-mrrework.sh), or cancel the exact run and confirm terminal state; inspect branch delta, preserved_patch, recovery and held publications before retrying"
      return 14
    fi
  else
    echo "note: $REPO is not connected to uzi; rework check skipped"
  fi
  return 0
}
helper_guard || exit "$?"

# A conflicting PR gets no pull_request CI at all, so its checks read as "none reported":
# name the real cause first. UNKNOWN (GitHub still computing) falls through to the checks.
if [ "$mg" = "CONFLICTING" ]; then
  echo "PR #$PR conflicts with its base (mergeable=CONFLICTING, mergeStateStatus=$ms): GitHub runs no CI on it; rebase with land-prep.sh, then re-watch; not merging"
  exit 3
fi

if [ "$MAIN_CI_GATE" -eq 0 ]; then
  # Required checks on the head — FAIL CLOSED: unreadable JSON is "not merging", an EMPTY list
  # is "not merging" (a head with no check runs — CI skipped, a missed dispatch — would
  # otherwise merge ungated), a cancelled required check is not green (supersession), pending
  # is not green. gh exits non-zero while still printing the array when a check is failing or
  # pending, so its status only matters when no array came back.
  cj_rc=0
  req=""; [ -n "$base" ] && req=$(required_contexts "$REPO" "$base")
  [ -n "$req" ] || { echo "cannot read the required checks of ${base:-the base branch}; not merging"; exit 2; }
  ci_scope=required; [ "$req" = '[]' ] && ci_scope=all
  cj=$(pr_ci_checks "$REPO" "$PR" "$req" "$head" "$base" 2>/dev/null) || cj_rc=$?
  if ! ci_checks_valid "$cj"; then
    echo "cannot read the required checks for #$PR (gh exit $cj_rc); not merging"; exit 2
  fi
  if [ "$(printf '%s' "$cj" | jq 'length')" -eq 0 ]; then
    echo "no $ci_scope checks reported on ${head:0:8}; not merging"; exit 2
  fi
  f=$(printf '%s' "$cj" | jq '[.[]|select(.bucket=="fail")]|length')
  p=$(printf '%s' "$cj" | jq '[.[]|select(.bucket=="pending")]|length')
  c=$(printf '%s' "$cj" | jq '[.[]|select(.bucket=="cancel")]|length')
  [ "$f" -gt 0 ] && { echo "required check failing on ${head:0:8}; not merging"; exit 1; }
  [ "$p" -gt 0 ] && { echo "required checks still pending on ${head:0:8}; not merging"; exit 2; }
  # A required context that has not registered yet is pending too (lib/required-checks.sh).
  miss=$(missing_required "$req" "$cj") || { echo "cannot compare the required checks on ${head:0:8}; not merging"; exit 2; }
  [ "$miss" -gt 0 ] && { echo "$miss required check(s) not yet reported on ${head:0:8}; not merging"; exit 2; }
  [ "$c" -gt 0 ] && { echo "a required check on ${head:0:8} was cancelled (superseded?); not merging"; exit 2; }
  # A non-zero gh exit that no failing or pending check explains is a partial read (an API
  # failure mid-listing), not a verdict. And at least one required check must have PASSED:
  # `skipping` alone means no required gate ran; path-filtered checks that skip next to a
  # passing one are fine.
  [ "$cj_rc" -ne 0 ] && { echo "gh pr checks exited $cj_rc with no failing or pending check on ${head:0:8} (partial read?); not merging"; exit 2; }
  ok=$(printf '%s' "$cj" | jq '[.[]|select(.bucket=="pass")]|length')
  if [ "$req" != '[]' ] && [ "$ok" -eq 0 ]; then
    echo "no required check passed on ${head:0:8} (only: $(printf '%s' "$cj" | jq -r '[.[].bucket]|unique|join(",")')); not merging"; exit 2
  fi
fi

# ---- every-author blockers, last moment — FAIL CLOSED ---------------------------------------
# Whatever the review bots said: any unresolved thread from anyone (bots included), an open
# code-scanning alert on the head, or a comment / review body nobody acknowledged refuses
# (exit 5). A lookup that cannot be read refuses too (exit 2). Rows are sanitized UNTRUSTED data.
tn=$(fetch_review_threads "$REPO" "$PR") || { echo "cannot read the review threads of #$PR; not merging"; exit 2; }
if ! ot=$(open_threads_json "$tn") || [ -z "$ot" ]; then echo "cannot classify the review threads of #$PR; not merging"; exit 2; fi
code_scanning_open "$REPO" "$PR"
case "$CS_STATE" in
  ok) cs_items="$CS_ITEMS" ;;
  unavailable) cs_items='[]'; echo "note: code_scanning=unavailable (${CS_NOTE}); counted as none" ;;
  *) echo "cannot read the code-scanning alerts of #$PR (${CS_NOTE}); not merging"; exit 2 ;;
esac
issue_all=$(gh api --paginate "repos/$REPO/issues/$PR/comments" 2>/dev/null | jq -sce 'if length > 0 and all(.[]; type == "array") then add else error("x") end' 2>/dev/null) \
  || { echo "cannot read the comments of #$PR; not merging"; exit 2; }
reviews_all=$(gh api --paginate "repos/$REPO/pulls/$PR/reviews" 2>/dev/null | jq -sce 'if length > 0 and all(.[]; type == "array") then add else error("x") end' 2>/dev/null) \
  || { echo "cannot read the reviews of #$PR; not merging"; exit 2; }
ua=""
if ma=$(must_ack_json "$issue_all" "$reviews_all") && acks=$(ack_read "$REPO" "$PR"); then ua=$(unacked_json "$ma" "$acks") || ua=""; fi
[ -n "$ua" ] || { echo "cannot read the comment acknowledgements of #$PR; not merging"; exit 2; }
blk=$(jq -nc --rawfile a <(printf '%s' "$ot") --rawfile b <(printf '%s' "$cs_items") --rawfile c <(printf '%s' "$ua") '($a|fromjson) + ($b|fromjson) + ($c|fromjson)')
if [ "$(printf '%s' "$blk" | jq 'length')" -gt 0 ]; then
  print_items "$blk"
  echo "BLOCKED: open_threads=$(printf '%s' "$ot" | jq length) code_scanning=$(printf '%s' "$cs_items" | jq length) unacknowledged=$(printf '%s' "$ua" | jq length) on #$PR — resolve each thread, fix or dismiss each alert, read each comment in full (ack-comments.sh $REPO $PR --show ID) and ack that version (ID@DIGEST); not merging"
  exit 5
fi

# A release commit's own main CI is NOT needed once its tag is on origin: release.yml proves
# coverage with `release-ci-coverage.py coverage <sha>`, which accepts a metadata-only release
# commit on its green parent (at most two hops) and counts a cancelled run as absent. So an
# in-flight run is safe to supersede only when (a) its title names the release tag, (b) that tag
# already exists on origin and peels to exactly this run's commit (a cut still awaiting its CI
# has no tag yet), and (c) the coverage script, run the way the release scripts run it (read-only,
# --wait 0, no --tag so the unverified-hotfix exception never counts), reports success. A pending
# run is never evidence in that script, so success means coverage holds without it. Prints the
# rule that decided; returns 0 only when allowed. Any error or unknown state returns 1.
# A merge's own new main run decides, through ITS workflow's cancel-in-progress, whether a
# running run in the group is cancelled. Since #4107 ci.yml and kind-smoke.yml on main keep a
# running main run and only replace a pending one. So a release run is allowed when it is
# in_progress in one of those two workflows, the merge will not change that file (the PR does not
# touch it), and live main's copy (contents API, ref main) carries the main-finishes expression as
# a complete active line. Anything else returns 1 and falls through to release_run_unneeded.
MAIN_FINISHES_LINE="  cancel-in-progress: \${{ github.ref != 'refs/heads/main' }}"
running_run_finishes() {  # $1 = run status, $2 = run workflow path
  local st=$1 path=${2%%@*} files body
  [ "$st" = in_progress ] || { echo "run is $st, and a merge replaces a run that has not started"; return 1; }
  case "$path" in
    .github/workflows/ci.yml|.github/workflows/kind-smoke.yml) ;;
    *) echo "workflow ${path:-unknown} may still cancel a running main run"; return 1 ;;
  esac
  files=$(migration_pr_files "$REPO" "$PR") || { echo "PR files unreadable"; return 1; }
  printf '%s' "$files" | jq -e --arg p "$path" 'any(.[]; .filename == $p or .previous_filename == $p)' >/dev/null 2>&1 \
    && { echo "this PR changes $path"; return 1; }
  body=$(gh api "repos/$REPO/contents/$path?ref=main" 2>/dev/null | jq -r '.content // empty' 2>/dev/null | tr -d '\n' | base64 -d 2>/dev/null) \
    && [ -n "$body" ] || { echo "main's $path unreadable"; return 1; }
  printf '%s\n' "$body" | grep -qxF "$MAIN_FINISHES_LINE" \
    || { echo "main's $path still cancels running main runs"; return 1; }
  echo "it is already running in $path, whose main runs finish rather than cancel (#4107)"
  return 0
}

# The release tag a `chore(release): vX.Y.Z[-rc.N]` subject or run title names; empty otherwise.
release_tag_of() {
  printf '%s' "$1" | sed -nE 's/^chore\(release\): (v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.[1-9][0-9]*)?)([^0-9A-Za-z.-].*)?$/\1/p'
}

# The commit an origin tag peels to (lightweight or annotated), printed on success.
# rc 1 = tag absent or unreadable, 2 = annotated tag object unreadable, 3 = not a commit.
tag_commit() {  # $1 = tag
  local ref typ osha
  ref=$(gh api "repos/$REPO/git/ref/tags/$1" 2>/dev/null) || return 1
  typ=$(printf '%s' "$ref" | jq -r '.object.type // empty' 2>/dev/null); osha=$(printf '%s' "$ref" | jq -r '.object.sha // empty' 2>/dev/null)
  if [ "$typ" = tag ] && [ -n "$osha" ]; then
    ref=$(gh api "repos/$REPO/git/tags/$osha" 2>/dev/null) || return 2
    typ=$(printf '%s' "$ref" | jq -r '.object.type // empty' 2>/dev/null); osha=$(printf '%s' "$ref" | jq -r '.object.sha // empty' 2>/dev/null)
  fi
  [ "$typ" = commit ] && [ -n "$osha" ] || return 3
  printf '%s' "$osha"
}

release_run_unneeded() {  # $1 = run head sha, $2 = run title
  local sha=$1 title=$2 tag tsha trc root out
  [ -n "$sha" ] || { echo "run has no head sha"; return 1; }
  tag=$(release_tag_of "$title")
  [ -n "$tag" ] || { echo "title names no release tag"; return 1; }
  trc=0; tsha=$(tag_commit "$tag") || trc=$?
  case "$trc" in
    0) ;;
    1) echo "tag $tag is not on origin (a cut still awaiting its CI) or unreadable"; return 1 ;;
    2) echo "annotated tag $tag object unreadable"; return 1 ;;
    *) tsha="" ;;
  esac
  [ "$tsha" = "$sha" ] || { echo "tag $tag does not point at this run's commit"; return 1; }
  root=$(git -C "$HERE" rev-parse --show-toplevel 2>/dev/null) && [ -f "$root/scripts/release-ci-coverage.py" ] \
    || { echo "release-ci-coverage.py not found next to this checkout"; return 1; }
  git -C "$root" cat-file -e "$sha^{commit}" 2>/dev/null || git -C "$root" fetch -q origin "$sha" 2>/dev/null \
    || { echo "commit ${sha:0:8} not available locally"; return 1; }
  if out=$(cd "$root" && python3 -I scripts/release-ci-coverage.py coverage "$sha" --repo "$REPO" --wait 0 2>&1); then
    echo "tag $tag is on origin at ${sha:0:8} and release-ci-coverage reports its coverage satisfied without this run"
    return 0
  fi
  echo "release-ci-coverage does not report coverage for $tag without this run ($(printf '%s' "$out" | tail -1 | cut -c1-160))"
  return 1
}

# ---- a release cut waiting on main CI — FAIL CLOSED -----------------------------------------
# A merge supersedes main's pending runs (concurrency), and in-flight runs of workflows that
# still cancel, so landing then would cancel a `chore(release):` commit's CI and force the
# release to re-cut (exit 10). A run already in progress in ci.yml or kind-smoke.yml finishes.
# Ordinary in-flight main CI does not block. Every non-completed run is enumerated (one
# paginated Actions query per active status, no recency window). Refuses (exit 2) on a failed
# call, empty output, anything but exactly one top-level JSON value, an empty or malformed page
# set, a record missing the fields the decision reads, a non-integer or negative total_count,
# or a total_count above 1000 (GitHub caps filtered run searches at 1,000 results, so that
# cannot be enumerated). None of those is retried.
# A total_count disagreement between pages, or a total that differs from the records fetched,
# can be a run listing that changed between page reads, so it is re-read per status: the first
# read plus up to 3 re-queries, sleeping 2*N seconds before re-query N. That is at most 12 s per
# status and 60 s across the five statuses of ADDED backoff, with the API call time on top. A
# mismatch that persists across all 4 reads refuses (exit 2). jq prints OK (then the hit rows)
# or the single line MISMATCH; any other first line is a parse failure.
rel=""
for st in queued in_progress waiting requested pending; do
  retry=0
  while :; do
    pg=$(gh api --paginate --slurp "repos/$REPO/actions/runs?branch=main&status=$st&per_page=100" 2>/dev/null) \
      || { echo "cannot read main's $st workflow runs; not merging"; exit 2; }
    out=$(printf '%s' "$pg" | jq -rs '
      if length != 1 then error("values") else .[0] end
      | if type != "array" or length == 0 then error("pages") else . end
      | . as $pages
      | if all($pages[]; type == "object" and (.workflow_runs|type) == "array") then . else error("page") end
      | if all($pages[]; (.total_count|type) == "number" and (.total_count == (.total_count|floor)) and .total_count >= 0)
        then . else error("count") end
      | [$pages[].workflow_runs[]] as $recs
      | if all($recs[]; type == "object" and (.status|type) == "string" and (.display_title|type) == "string"
            and (.head_sha|type) == "string" and (.id|type) == "number"
            and (.path == null or (.path|type) == "string")) then . else error("record") end
      | if any($pages[]; .total_count > 1000) then error("incomplete") else . end
      | ($pages[0].total_count) as $total
      | if all($pages[]; .total_count == $total) and ($recs|length) == $total then
          "OK",
          # Row fields are tab-joined and read back by field position, so a tab, newline or CR
          # inside an attacker-chosen string (title, name, path) is flattened to a space first.
          def flat: gsub("[\t\n\r]"; " ");
          ($recs[] | select(.status != "completed" and (.display_title|startswith("chore(release):")))
            | "\(.head_sha|flat)\t\(.name // "?"|flat) #\(.id) \(.head_sha[0:8]|flat)\t\(.display_title|flat)\t\(.status|flat)\t\(.path // "-"|flat)")
        else "MISMATCH" end' 2>/dev/null) \
      || { echo "cannot parse main's $st workflow runs; not merging"; exit 2; }
    first=${out%%$'\n'*}
    if [ "$first" = OK ]; then
      hit=${out#OK}; hit=${hit#$'\n'}
      break
    elif [ "$out" = MISMATCH ]; then
      if [ "$retry" -ge 3 ]; then
        echo "cannot parse main's $st workflow runs (total_count mismatch persisted across 4 reads); not merging"; exit 2
      fi
      retry=$((retry + 1))
      echo "main's $st run listing changed while paging (total_count mismatch); re-reading (retry $retry/3)"
      sleep $((2 * retry))
    else
      echo "cannot parse main's $st workflow runs; not merging"; exit 2
    fi
  done
  [ -n "$hit" ] && rel="${rel:+$rel
}$hit"
done
if [ -n "$rel" ]; then
  blocked=""
  while IFS=$'\t' read -r rsha rdesc rtitle rstatus rpath; do
    [ -n "$rsha" ] || continue
    if why=$(running_run_finishes "$rstatus" "$rpath"); then
      echo "  release run $rdesc allowed: $why"
    elif why=$(release_run_unneeded "$rsha" "$rtitle"); then
      echo "  release run $rdesc allowed: $why"
    else
      echo "  release run $rdesc refused: $why"
      blocked="${blocked:+$blocked
}$rdesc $rtitle"
    fi
  done <<< "$rel"
  if [ -n "$blocked" ]; then
    printf '%s\n' "$blocked" | sed 's/^/  in flight on main: /'
    echo "a release cut is waiting on main CI; wait for it (or ask its releaser), then re-run"; exit 10
  fi
fi

# ---- merge lock (repo-wide) -----------------------------------------------------------------
# The lock is a directory owned by one invocation: its pid, session uuid and name, and a
# per-invocation token. Taking, breaking and releasing it happen under a short fcntl flock on
# <lock>.guard (python3, already required here), held only by that python process, so two
# contenders cannot both break a dead lock or delete each other's fresh one. A lock is broken
# only when its holder pid no longer runs (every lander shares this host and its state dir,
# so a pid check is meaningful): a live holder keeps it however long its merge takes. A
# pid-less lock (written by an older merge.sh) is broken only after the old 10-min TTL.
# `gh pr merge` runs as a child that records its own pid (forge.pid) under the guard before it
# execs gh: the lock stays live while either pid runs, and when both are gone with a forge.pid
# present the outcome is unknown, so it is never reclaimed (MERGE_LOCK_ABANDONED_IN_FORGE).
SD=$(state_dir) || SD=""
LOCK=""; LOCK_TOKEN=""
LOCK_PY='
import fcntl, os, shutil, sys, time
op, lock, token = sys.argv[1:4]
guard = open(lock + ".guard", "a")
fcntl.flock(guard, fcntl.LOCK_EX)
def read(f):
    try:
        with open(os.path.join(lock, f)) as h:
            return h.read().strip()
    except OSError:
        return ""
def bury():
    tomb = lock + ".tomb." + token
    os.rename(lock, tomb)
    shutil.rmtree(tomb, ignore_errors=True)
def alive(pid):
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
if op == "release":
    if read("token") == token:
        bury()
    sys.exit(0)
if op == "forge":
    # Record the forge child (which then execs gh pr merge) only while we still own the lock.
    if read("token") != token:
        sys.exit(75)
    with open(os.path.join(lock, "forge.pid"), "w") as h:
        h.write(sys.argv[4])
    sys.exit(0)
pid, uuid, name, pr = sys.argv[4:8]
try:
    os.mkdir(lock)
except FileExistsError:
    opid = read("pid")
    try:
        age = int(time.time() - os.stat(lock).st_mtime)
    except OSError:
        age = 0
    fpid = read("forge.pid")
    forge_live = fpid.isdigit() and int(fpid) > 0 and alive(int(fpid))
    dead = (not alive(int(opid))) if opid.isdigit() and int(opid) > 0 else age > 600
    if forge_live or not dead:
        print("held\t%s\t%s\t%s\t%d" % (read("name") or "?", read("uuid"), opid or "?", age))
        sys.exit(0)
    if fpid:
        # Holder and its gh pr merge child are both gone: the merge outcome is unknown.
        print("abandoned\t%s\t%s\t%s" % (read("pr") or "?", read("name") or "?", read("uuid")))
        sys.exit(0)
    bury()
    os.mkdir(lock)
for f, v in (("pid", pid), ("uuid", uuid), ("name", name), ("pr", pr), ("token", token)):
    with open(os.path.join(lock, f), "w") as h:
        h.write(v)
print("ok")
'
# True only when the lock exists and still carries our token.
lock_owned() { [ -n "$LOCK" ] && [ "$(cat "$LOCK/token" 2>/dev/null)" = "$LOCK_TOKEN" ]; }
# Once the forge child is registered (FORGE_STARTED), the lock is released only after a
# confirmed outcome (FORGE_SETTLED): merged and confirmed, or a verified non-merge. A signal,
# an unknown result or an unreadable PR keeps it for reconciliation.
FORGE_STARTED=0; FORGE_SETTLED=0
lock_release() {
  [ -n "$LOCK" ] || return 0
  if [ "$FORGE_STARTED" -eq 1 ] && [ "$FORGE_SETTLED" -ne 1 ]; then
    lock_owned && echo "MERGE_LOCK_ABANDONED_IN_FORGE: $REPO#$PR merge outcome unknown; lock kept at $LOCK for reconciliation (references/self-serve.md)"
    return 0
  fi
  python3 -I -c "$LOCK_PY" release "$LOCK" "$LOCK_TOKEN" 2>/dev/null || true
}
# Every merge, self-serve or --tower-go, needs a real lock.
[ -n "$SD" ] || { echo "MERGE_LOCK_UNAVAILABLE reason=no_merge_lock: the lander state dir is unavailable; not merging"; exit 7; }
{
  LOCK="$SD/locks/merge"
  peers_warm_identity
  me=$(self_identity) || { echo "cannot verify merge-lock owner" >&2; exit 3; }
  my_uuid=$(printf '%s' "$me" | cut -f2); my_name=$(printf '%s' "$me" | cut -f1)
  LOCK_TOKEN="$$.$(date +%s).$RANDOM$RANDOM"
  lock_out=$(python3 -I -c "$LOCK_PY" acquire "$LOCK" "$LOCK_TOKEN" "$$" "$my_uuid" "$my_name" "$REPO#$PR" 2>/dev/null) \
    || { echo "cannot take the merge lock" >&2; exit 3; }
  case "$lock_out" in
    ok) trap 'lock_release' EXIT ;;
    held$'\t'*)
      IFS=$'\t' read -r _ o_name o_uuid o_pid age <<< "$lock_out"
      echo "MERGE_LOCK_HELD_BY=$o_name ($o_uuid, pid $o_pid, ${age}s) — another lander is merging; wait for its main CI run to appear, then re-run"; exit 7 ;;
    abandoned$'\t'*)
      IFS=$'\t' read -r _ o_pr o_name o_uuid <<< "$lock_out"
      echo "MERGE_LOCK_ABANDONED_IN_FORGE: $o_pr ($o_name, $o_uuid) died inside gh pr merge; check whether $o_pr merged (merge.sh --confirm-only if so), then remove $LOCK by hand (references/self-serve.md); not merging"; exit 7 ;;
    *) echo "cannot take the merge lock" >&2; exit 3 ;;
  esac
}

# Changelog policy freshness for this repository's main branch (#3550). Compare
# main's policy delta, not the PR's own edits, and never execute the PR's gate code.
# Pin both endpoints after fetching, inside the existing lock window when available.
# Out-of-band base moves between this snapshot and the GitHub merge remain a bypass.
if [ "$REPO" = vtmocanu/uzi ] && [ "$base" = main ]; then
  [[ "$head" =~ ^[0-9a-f]{40}$ ]] || { echo 'invalid PR head for changelog policy'; exit 2; }
  policy_root=$(git -C "$HERE" rev-parse --show-toplevel 2>/dev/null) \
    || { echo 'cannot locate the checkout for changelog policy'; exit 2; }
  policy_origin=$(git -C "$policy_root" config --get remote.origin.url) \
    || { echo 'cannot identify the changelog policy origin'; exit 2; }
  case "$policy_origin" in
    git@github.com:vtmocanu/uzi|git@github.com:vtmocanu/uzi.git|https://github.com/vtmocanu/uzi|https://github.com/vtmocanu/uzi.git|ssh://git@github.com/vtmocanu/uzi|ssh://git@github.com/vtmocanu/uzi.git) ;;
    *) echo 'changelog policy checkout origin is not vtmocanu/uzi'; exit 2 ;;
  esac
  git -C "$policy_root" fetch -q --no-tags origin +refs/heads/main:refs/remotes/origin/main \
    || { echo 'cannot fetch current main for changelog policy'; exit 2; }
  if ! git -C "$policy_root" cat-file -e "$head^{commit}" 2>/dev/null; then
    git -C "$policy_root" fetch -q --no-tags origin "$head" \
      || { echo 'cannot fetch the exact PR head for changelog policy'; exit 2; }
  fi
  policy_main=$(git -C "$policy_root" rev-parse --verify 'refs/remotes/origin/main^{commit}') \
    || { echo 'cannot resolve current main for changelog policy'; exit 2; }
  policy_base=$(git -C "$policy_root" merge-base "$head" "$policy_main") \
    || { echo 'cannot find the PR merge-base for changelog policy'; exit 2; }
  # Keep this list aligned with the checker/oracle's repository dependencies.
  CHANGELOG_POLICY_FILES=(scripts/check-changelog-entry.sh scripts/lib/shipping-paths.sh
    scripts/lib/dependency-bump.sh scripts/lib/changelog-fragments.sh
    scripts/lib/changelog-fragments.awk scripts/assert-changelog-covers-release.sh)
  policy_changed=$(git -C "$policy_root" diff --no-ext-diff --no-textconv --no-renames --name-only \
    "$policy_base" "$policy_main" -- "${CHANGELOG_POLICY_FILES[@]}") \
    || { echo 'cannot compare changelog policy with current main'; exit 2; }
  if [ -n "$policy_changed" ]; then
    printf 'CHANGELOG_POLICY_STALE: main changed policy since this PR merge-base:\n%s\n' "$policy_changed"
    echo 'Rebase or merge origin/main into the PR branch, then require fresh exact-head CI and review before retrying merge.sh.'
    exit 12
  fi
  # Changelog fragment citation guard (#4669). Two or more fragments added by this PR
  # can each only be credited to the release commit through a cited identity, and the squash
  # commit carries one PR number: refuse unless some added fragment's HEADLINE cites this PR
  # or a same-repo issue the merge closes. Whole references only; every unreadable input
  # refuses (exit 2) rather than reading as "no fragments" or "cited".
  frag_list=$(git -C "$policy_root" diff --no-ext-diff --no-textconv --no-renames --diff-filter=A --name-only \
    "$policy_base" "$head" -- changelog.d) \
    || { echo 'cannot list the changelog fragments this PR adds; not merging'; exit 2; }
  # grep: 0 = matches, 1 = no fragment path (an empty list), anything else = a failed filter.
  frag_rc=0
  frags=$(printf '%s\n' "$frag_list" | grep -E '^changelog\.d/[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\.md$') || frag_rc=$?
  [ "$frag_rc" -le 1 ] || { echo 'cannot filter the changelog fragments this PR adds; not merging'; exit 2; }
  frag_count=$(printf '%s' "$frags" | awk 'END { print NR }') && [[ "$frag_count" =~ ^[0-9]+$ ]] \
    || { echo 'cannot count the changelog fragments this PR adds; not merging'; exit 2; }
  if [ "$frag_count" -ge 2 ]; then
    [[ "$PR" =~ ^[1-9][0-9]*$ ]] || { echo "PR number '$PR' is not numeric; cannot check the changelog fragment citations; not merging"; exit 2; }
    # Same captured closing metadata as CLOSES= above (no second forge read), validated strictly.
    if [ "$closes_known" -ne 1 ] || ! frag_closes=$(closes_strict) || [ "$frag_closes" != "$closes" ]; then
      echo 'closing metadata incomplete for the changelog fragment check; not merging'; exit 2
    fi
    frag_accept=" $PR "
    for frag_ref in ${closes//,/ }; do
      case "$frag_ref" in */*) ;; *) frag_accept+="$frag_ref ";; esac
    done
    frag_heads=""
    while IFS= read -r frag_path; do
      [ -n "$frag_path" ] || continue
      frag_blob=$(git -C "$policy_root" cat-file blob "$head:$frag_path") \
        || { echo "cannot read $frag_path at the PR head; not merging"; exit 2; }
      frag_heads+=$(printf '%s\n' "$frag_blob" | LC_ALL=C grep -a '^- \*\*' || true)$'\n'
    done <<< "$frags"
    # A cite is "#<digits>" whose next byte is not a word byte (word() from the release
    # oracle's subject parser, scripts/assert-changelog-covers-release.sh) and whose run of
    # word, ".", "/", "-" bytes immediately before "#" is empty or exactly this repository's
    # owner/repo. Both sides are deliberately stricter than the oracle: its section match
    # ends a number at any non-digit, and its subject parser ignores the byte before "#".
    if ! printf '%s' "$frag_heads" | LC_ALL=C awk -v repo="$REPO" -v accept="$frag_accept" '
        function word(c) { return c ~ /[[:alnum:]_]/ || c > "\177" }
        function pfx(c) { return word(c) || c == "." || c == "/" || c == "-" }
        {
          for (i = 1; i <= length($0); i++) {
            if (substr($0, i, 1) != "#") continue
            j = i + 1
            while (substr($0, j, 1) ~ /^[0-9]$/) j++
            if (j == i + 1) continue
            if (j <= length($0) && word(substr($0, j, 1))) continue
            num = substr($0, i + 1, j - i - 1); sub(/^0+/, "", num)
            if (num == "") continue
            k = i - 1
            while (k >= 1 && pfx(substr($0, k, 1))) k--
            p = substr($0, k + 1, i - k - 1)
            if (p == "" || (p ~ /^[^\/]+\/[^\/]+$/ && tolower(p) == repo))
              if (index(accept, " " num " ")) found = 1
          }
        }
        END { exit found ? 0 : 1 }'; then
      echo "CHANGELOG_FRAGMENTS_UNCITED: this PR adds $frag_count changelog fragments and no headline cites #$PR or an issue it closes:"
      printf '%s\n' "$frags" | sed 's/^/  /'
      echo "Add the PR number to one headline, for example (#<issue>, #$PR); then re-run merge.sh on the new head."
      exit 15
    fi
  fi
fi

# Read the live base inside the merge-lock window, after all other preflights.
# Added, renamed and copied destinations introduce migration versions.
# No such migration in the diff means no base-directory lookup (other repos may lack it).
# Out-of-band base moves after this snapshot remain a race; GitHub pins only the head.
migration_files=$(migration_pr_files "$REPO" "$PR") \
  || { echo 'cannot read PR files for migration check; not merging'; exit 2; }
if [ "$MAIN_CI_GATE" -eq 1 ]; then
  # Check both paths, so a deleted, modified or renamed-away migration is also ineligible.
  if ! jq -e '
    length>0 and all(.[]; (.filename|length)>0 and
      (if (.status=="renamed" or .status=="copied") then
        (.previous_filename|type)=="string" and (.previous_filename|length)>0
      else true end))
    and all(.[] | .filename, (.previous_filename // "");
      startswith("api/internal/store/migrations/") | not)
    and all(.[] | .filename, (.previous_filename // "");
      test("^(api/internal/(vault|secretbox)/|agent/src/(guardrails|runner-uid|claude-global-config|redact)\\.ts$)") | not)
    ' <<< "$migration_files" >/dev/null; then
    echo 'MAIN_CI_GATE_REFUSED: migration, trust-boundary path or incomplete file evidence; not merging'
    exit 2
  fi
  # agent/** outside agent/test/ carries the exact-head agent CI obligation (agent/test/**
  # waived on the user's word); the rest are CI, merge, test-harness or build guards.
  if ! jq -e '
    all(.[] | .filename, (.previous_filename // "");
      test("^(agent/(?!test/)|e2e/|scripts/[^/]+\\.test\\.sh$|\\.github/|\\.agents/skills/uzi-lander/|Taskfile\\.yml$|web/scripts/vite-mf-no-new-function\\.mjs$)") | not)
    ' <<< "$migration_files" >/dev/null; then
    echo 'MAIN_CI_GATE_REFUSED: agent/** outside agent/test/, or a CI, merge, harness or build guard path; not merging'
    exit 2
  fi
  # The agent/test/** waiver covers test-only diffs: with any agent path, every path
  # (previous names included) must be agent/test/** or a changelog fragment.
  if ! jq -e '
    [.[] | .filename, (.previous_filename // "") | select(length>0)] as $paths
    | ($paths | any(startswith("agent/")) | not)
      or ($paths | all(startswith("agent/test/") or test("^changelog\\.d/[^/]+\\.md$")))
    ' <<< "$migration_files" >/dev/null; then
    echo 'MAIN_CI_GATE_REFUSED: an agent/test/** change must be the whole diff; not merging'
    exit 2
  fi
fi
migration_info=$(migration_report "$migration_files" '[]') \
  || { echo 'cannot read introduced migration versions; not merging'; exit 2; }
if [ "$(printf '%s' "$migration_info" | jq '.added | length')" -gt 0 ]; then
  [ -n "$base" ] || { echo 'cannot read base ref for migration check; not merging'; exit 2; }
  migration_ref=$(printf '%s' "$base" | jq -sRr @uri)
  migration_base=$(gh api "repos/$REPO/contents/api/internal/store/migrations?ref=$migration_ref" 2>/dev/null) \
    || { echo 'cannot read live-base migrations; not merging'; exit 2; }
  migration_info=$(migration_report "$migration_files" "$migration_base") \
    || { echo 'cannot read live-base migration listing; not merging'; exit 2; }
  if [ "$(printf '%s' "$migration_info" | jq '.collisions | length')" -gt 0 ]; then
    migration_head=$(printf '%s' "$migration_info" | jq -r .head)
    echo "MIGRATION_COLLISION: renumber above $migration_head with land-prep.sh"
    printf '%s' "$migration_info" | jq -r '.collisions[]'
    exit 13
  fi
fi

if [ "$MAIN_CI_GATE" -eq 1 ]; then
  # A head-pinned rollup distinguishes no checks yet ([]) from an unreadable lookup.
  # Wait-related states may pass this opt-in; a recorded red cannot.
  snapshot=$(gh pr view "$PR" --repo "$REPO" --json state,headRefOid,baseRefName,mergeable,labels,statusCheckRollup 2>/dev/null) ||
    { echo 'MAIN_CI_GATE_REFUSED: cannot read PR eligibility; not merging'; exit 2; }
  eligibility=$(jq -ser --arg head "$head" '
    def blocked_label:
      ascii_downcase | test("^(security|area::security|trust[-_ ]boundary|exact[-_ ]head[-_ ]ci)$");
    if length!=1 then error("documents") else .[0] end
    | if .state!="OPEN" or .headRefOid!=$head or .baseRefName!="main" or .mergeable!="MERGEABLE"
         or (.labels|type)!="array" or (.statusCheckRollup|type)!="array"
         or any(.labels[]; (.name|type)!="string")
         or any(.statusCheckRollup[];
           if .__typename=="CheckRun" then
             (.status | IN("QUEUED","IN_PROGRESS","COMPLETED","WAITING","REQUESTED","PENDING") | not)
             or (.conclusion | IN("","ACTION_REQUIRED","CANCELLED","FAILURE","NEUTRAL","SKIPPED",
                                   "STALE","STARTUP_FAILURE","SUCCESS","TIMED_OUT") | not)
             or (.status=="COMPLETED" and .conclusion=="")
           elif .__typename=="StatusContext" then
             (.state | IN("EXPECTED","ERROR","FAILURE","PENDING","SUCCESS") | not)
           else true end)
      then error("eligibility") else . end
    | if any(.labels[]; .name|blocked_label) then "marked"
      elif any(.statusCheckRollup[];
           if .__typename=="CheckRun" then
             .conclusion | IN("FAILURE","TIMED_OUT","STARTUP_FAILURE","ACTION_REQUIRED")
           else .state | IN("FAILURE","ERROR") end) then "red"
      else "allowed" end' <<< "$snapshot" 2>/dev/null) ||
    { echo 'MAIN_CI_GATE_REFUSED: PR evidence unreadable, moved or not mergeable; not merging'; exit 2; }
  case "$eligibility" in
    marked) echo 'MAIN_CI_GATE_REFUSED: trust-boundary or exact-head CI marker; not merging'; exit 2 ;;
    red) echo 'MAIN_CI_GATE_REFUSED: a PR check failed; not merging'; exit 1 ;;
    allowed) : ;;
    *) echo 'MAIN_CI_GATE_REFUSED: unknown eligibility; not merging'; exit 2 ;;
  esac
fi
# Deleting a branch other open PRs use as their base closes them (#4825). Refuse first.
# --no-delete-branch only drops gh's own deletion: the repository's automatic deletion still
# removes the branch, so the guard also runs when that setting is on or unreadable.
guard_stacked=$DELETE
if [ "$DELETE" -eq 0 ]; then
  auto_delete=$(gh api "repos/$REPO" --jq .delete_branch_on_merge 2>/dev/null) || auto_delete=""
  [ "$auto_delete" = false ] || guard_stacked=1
fi
if [ "$guard_stacked" -eq 1 ]; then
  head_ref=$(printf '%s' "$pj" | jq -r 'if (.headRefName|type) == "string" then .headRefName else empty end')
  [ -n "$head_ref" ] || { echo 'STACKED_BASE_UNKNOWN: head branch unreadable; not merging'; exit 2; }
  if ! stacked=$(gh pr list --repo "$REPO" --state open --base "$head_ref" --limit 1000 --json number 2>/dev/null) ||
     ! stacked=$(printf '%s' "$stacked" | jq -er 'if type == "array" then map(.number|tostring)|join(" ") else error end' 2>/dev/null); then
    echo "STACKED_BASE_UNKNOWN: open PRs based on $head_ref unreadable; not merging"
    exit 2
  fi
  if [ -n "$stacked" ]; then
    echo "STACKED_BASE: open PR(s) based on $head_ref: $stacked; deleting it would close them. Retarget first (gh pr edit N --repo $REPO --base $base) and re-run; not merging"
    exit 16
  fi
fi
# ---- lane gate (vtmocanu/uzi into main): the last check before the merge -------------------
# Runs under the merge lock, after every other guard, so a preflight result never stands in
# for it. Any refusal or unreadable input prints one LANE=ask_tower line and exits 17.
# Remaining race: a push to main that does not go through merge.sh (another tool, a direct
# push) can land between this read and the merge; --match-head-commit pins only the head.
LANE_PATHS_RE='^(api/internal/store/migrations/|\.github/workflows/)'
LANE_WORKFLOWS=(ci.yml kind-smoke.yml)
LANE_WINDOW=50
lane_refuse() { echo "LANE=ask_tower reason=$1"; exit 17; }
lane_gate() {
  local runs verdict log tag tsha csha subj wf st n shas main_now mb mt_rc pr_paths main_paths overlap
  # The no-PR-CI fast path is a tower grant, never self-serve.
  [ "$MAIN_CI_GATE" -eq 0 ] || lane_refuse main_ci_gate_needs_tower
  # Migration renumbering and workflow edits stay tower-coordinated (old and new names).
  verdict=$(printf '%s' "$migration_files" | jq -r --arg re "$LANE_PATHS_RE" '
    if type != "array" or any(.[]; (.filename|type) != "string") then error("files") else . end
    | if any(.[] | .filename, (.previous_filename // ""); test($re)) then "hit" else "clear" end' 2>/dev/null) \
    || lane_refuse lane_paths_unreadable
  [ "$verdict" = clear ] || lane_refuse lane_paths
  # Release automation: every active status queried directly; total_count is the whole set.
  for st in queued in_progress waiting requested pending; do
    runs=$(gh api "repos/$REPO/actions/workflows/release-auto.yml/runs?status=$st&per_page=1" 2>/dev/null) \
      || lane_refuse "release_auto_unreadable detail=$st"
    n=$(printf '%s' "$runs" | jq -r '
      if (.workflow_runs|type) != "array" or (.total_count|type) != "number"
         or (.total_count == 0 and (.workflow_runs|length) > 0) then error("runs") else .total_count end' 2>/dev/null) \
      && [[ "$n" =~ ^[0-9]+$ ]] || lane_refuse "release_auto_unreadable detail=$st"
    [ "$n" -eq 0 ] || lane_refuse "release_auto_active detail=$st"
  done
  # Base overlap and release cuts against main as it is now.
  git -C "$policy_root" fetch -q --no-tags origin +refs/heads/main:refs/remotes/origin/main 2>/dev/null \
    || lane_refuse main_unreadable
  main_now=$(git -C "$policy_root" rev-parse --verify 'refs/remotes/origin/main^{commit}' 2>/dev/null) \
    || lane_refuse main_unreadable
  # Self-serve when the PR already contains main, or when it merges cleanly and main changed
  # no file the PR touches since their merge-base.
  mb=$(git -C "$policy_root" merge-base "$head" "$main_now" 2>/dev/null) || lane_refuse base_overlap_unreadable
  if [ "$mb" != "$main_now" ]; then
    mt_rc=0; git -C "$policy_root" merge-tree --write-tree --no-messages "$main_now" "$head" >/dev/null 2>&1 || mt_rc=$?
    case "$mt_rc" in
      0) ;;
      1) lane_refuse "base_overlap detail=conflict" ;;
      *) lane_refuse base_overlap_unreadable ;;
    esac
    pr_paths=$(git -C "$policy_root" diff --no-ext-diff --no-textconv --no-renames --name-only "$mb" "$head") \
      || lane_refuse base_overlap_unreadable
    main_paths=$(git -C "$policy_root" diff --no-ext-diff --no-textconv --no-renames --name-only "$mb" "$main_now") \
      || lane_refuse base_overlap_unreadable
    overlap=$(LC_ALL=C comm -12 <(printf '%s\n' "$pr_paths" | LC_ALL=C sort -u) <(printf '%s\n' "$main_paths" | LC_ALL=C sort -u) \
      | awk 'NF') || lane_refuse base_overlap_unreadable
    # A clean specs/human.md-only overlap still needs the buddy's integration approval,
    # which this script cannot verify: the tower routes it.
    [ "$overlap" != specs/human.md ] || lane_refuse "base_overlap detail=specs_needs_buddy"
    [ -z "$overlap" ] || lane_refuse "base_overlap detail=$(printf '%s' "$overlap" | head -1 | tr -c '[:alnum:]._/\n-' '_')"
  fi
  # Every release cut in main's window must be tagged on origin at exactly its own commit.
  log=$(git -C "$policy_root" log --first-parent -n "$LANE_WINDOW" --format='%H%x09%s' "$main_now" 2>/dev/null) \
    && [ -n "$log" ] || lane_refuse main_unreadable
  while IFS=$'\t' read -r csha subj; do
    tag=$(release_tag_of "$subj"); [ -n "$tag" ] || continue
    tsha=$(tag_commit "$tag") || lane_refuse "release_tag_pending detail=$tag"
    [ "$tsha" = "$csha" ] || lane_refuse "release_tag_mismatch detail=$tag"
  done <<< "$log"
  # Main CI, per workflow: walking main's first parents from the tip, the first commit with a
  # rerun (attempt > 1) not yet green, which can hide a known red, or a decisive run decides; a
  # completed run without a conclusion is unreadable. Cancelled, skipped, stale and neutral
  # are superseded, and a commit whose runs are all still running defers to its parent.
  shas=$(printf '%s\n' "$log" | cut -f1 | jq -Rsc 'split("\n") | map(select(length > 0))') \
    || lane_refuse main_unreadable
  for wf in "${LANE_WORKFLOWS[@]}"; do
    runs=$(gh api "repos/$REPO/actions/workflows/$wf/runs?branch=main&event=push&per_page=100" 2>/dev/null) \
      || lane_refuse "main_ci_unreadable detail=$wf"
    verdict=$(printf '%s' "$runs" | jq -r --argjson shas "$shas" '
      if (.workflow_runs|type) != "array" or any(.workflow_runs[]; (.head_sha|type) != "string"
           or (.status|type) != "string" or (.id|type) != "number" or (.run_attempt|type) != "number")
      then error("runs") else . end
      | .workflow_runs as $r
      | (first($shas[] as $s | [$r[] | select(.head_sha == $s)] as $on
          | if any($on[]; .run_attempt > 1 and (.status != "completed" or .conclusion != "success"))
              then "rerun \($s[0:8])"
            elif any($on[]; .status == "completed" and ((.conclusion|type) != "string" or .conclusion == ""))
              then "unreadable \($s[0:8])"
            else [$on[] | select(.status == "completed"
                    and (.conclusion | IN("cancelled", "skipped", "stale", "neutral") | not))] as $d
              | if ($d|length) == 0 then empty
                elif ($d | max_by(.id) | .conclusion) == "success" then "green"
                else "red \($s[0:8])" end
            end) // "unknown")' 2>/dev/null) \
      || lane_refuse "main_ci_unreadable detail=$wf"
    case "$verdict" in
      green) ;;
      unknown) lane_refuse "main_ci_unknown detail=$wf" ;;
      red\ *) lane_refuse "main_ci_red detail=$wf@${verdict#red }" ;;
      rerun\ *) lane_refuse "main_ci_rerun detail=$wf@${verdict#rerun }" ;;
      unreadable\ *) lane_refuse "main_ci_unreadable detail=$wf@${verdict#unreadable }" ;;
      *) lane_refuse "main_ci_unreadable detail=$wf" ;;
    esac
  done
}
# --match-head-commit makes GitHub itself refuse a push after preflight. Keep the writer
# recheck last so the optional eligibility reads add no delay between it and the merge.
helper_guard || exit "$?"
if [ "$MAIN_CI_GATE" -eq 1 ]; then
  printf 'MAIN_CI_GATE: PR #%s at %s will use batch main CI; PR CI wait waived by user approval\n' "$PR" "$head"
fi
if [ "$REPO" = vtmocanu/uzi ] && [ "$base" = main ]; then
  if [ "$TOWER_GO" -eq 1 ]; then
    LANE_MODE=tower_go; echo "LANE=tower_go (lane gate skipped on the merge-lane owner's GO)"
  else
    lane_gate; LANE_MODE=self_serve; echo "LANE=self_serve"
  fi
fi
# Never merge without the lock, --tower-go included.
lock_owned || { echo "MERGE_LOCK_LOST: this invocation no longer holds the merge lock; not merging, re-run"; exit 7; }
cmd=(gh pr merge "$PR" --repo "$REPO" "--$METHOD" --match-head-commit "$head")
[ "$DELETE" -eq 1 ] && cmd+=(--delete-branch)
[ "$ADMIN" -eq 1 ] && cmd+=(--admin)
echo "+ ${cmd[*]}"
# The child records its pid in the lock (only while we still own it), then execs gh with
# that same pid, so a contender sees the lock live for as long as the merge request runs.
# shellcheck disable=SC2016
# gh's stderr is captured to classify a failure, then shown.
forge_err=$(mktemp "${TMPDIR:-/tmp}/uzi-merge-forge.XXXXXX") || { echo "cannot create a temp file; not merging"; exit 3; }
FORGE_STARTED=1
sh -c 'python3 -I -c "$1" forge "$2" "$3" "$$" || exit 75; shift 3; exec "$@"' sh \
  "$LOCK_PY" "$LOCK" "$LOCK_TOKEN" "${cmd[@]}" 2>"$forge_err" &
forge_pid=$!
merge_rc=0; wait "$forge_pid" || merge_rc=$?
forge_stderr=$(cat "$forge_err" 2>/dev/null) || forge_stderr=""
rm -f "$forge_err"
[ -z "$forge_stderr" ] || printf '%s\n' "$forge_stderr" >&2
if [ "$merge_rc" -eq 75 ]; then
  # gh never ran, and the lock is not ours: nothing to reconcile.
  FORGE_SETTLED=1
  echo "MERGE_LOCK_LOST: this invocation no longer holds the merge lock; not merging, re-run"; exit 7
fi
# A definite refusal: GitHub (or gh's own pre-check, which sends nothing) did not accept the
# request. Transport and server failures can leave GitHub still merging, so they, and any
# message not recognised here, never count. gh prints server errors as "GraphQL: <msg> (path)"
# or "HTTP <code>: <msg>"; the pre-check line is gh's pkg/cmd/pr/merge "is not mergeable: ".
forge_refused() {
  [ -n "$forge_stderr" ] || return 1
  printf '%s\n' "$forge_stderr" | grep -qiE 'HTTP 5[0-9][0-9]|time[d]? ?out|deadline exceeded|connection (reset|refused)|EOF|Something went wrong|TLS|dial tcp' && return 1
  printf '%s\n' "$forge_stderr" | grep -qE 'Pull request [[:graph:]]+#[0-9]+ is not mergeable: |^GraphQL: .*(Head branch was modified|Base branch was modified|Pull Request is not mergeable|merge conflict|Required status check|approving review|Repository rule violations)|^HTTP (405|409|422): '
}
if [ "$merge_rc" -ne 0 ]; then
  # Released only on a definite refusal AND a read showing it still OPEN at the same head
  # with no auto-merge request pending.
  if forge_refused && pv=$(gh pr view "$PR" --repo "$REPO" --json state,headRefOid,autoMergeRequest 2>/dev/null) &&
     printf '%s' "$pv" | jq -e --arg h "$head" \
       '.state == "OPEN" and .headRefOid == $h and has("autoMergeRequest") and .autoMergeRequest == null' >/dev/null 2>&1; then
    FORGE_SETTLED=1
  fi
  echo "merge command refused. If this is the harness classifier, hand the user:  ! ${cmd[*]}"
  exit 3
fi

# Confirm it actually merged (gh can fall back to a deferred auto-merge and return 0).
for _ in 1 2 3 4 5 6; do
  mj=$(gh pr view "$PR" --repo "$REPO" --json state,mergeCommit 2>/dev/null || true)
  if [ "$(printf '%s' "$mj" | jq -r .state 2>/dev/null)" = "MERGED" ]; then
    # report_merged writes nothing and returns 1 while the merge commit is not populated yet
    # (state MERGED can lead mergeCommit); keep polling rather than emit empty evidence.
    if report_merged "$(printf '%s' "$mj" | jq -r '.mergeCommit.oid // empty')"; then FORGE_SETTLED=1; exit 0; fi
  fi
  sleep 10
done
echo "merge command returned but #$PR is not MERGED yet (auto-merge deferred or mergeability lag); poll gh pr view --json state"
exit 9
