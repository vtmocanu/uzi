#!/usr/bin/env bash
# land-prep.sh — the deterministic base-hygiene pipeline for a PR branch that cannot merge
# as-is: sibling worktree → fetch → rebase onto the base (or merge it in, see --merge) →
# renumber colliding migrations → the component gates when --gate asks (default none: CI is
# the gate) → lease push. Everything that needs no
# judgment; it STOPS (with a distinct exit code and the worktree left in place) at the
# points that do — a rebase conflict, a renumber that touched more than the migrations
# directory, a red gate.
#
# Usage: land-prep.sh OWNER/REPO PR [--worktree DIR] [--skip-rebase] [--gate auto|none|api,web,agent,controller]
#                     [--merge|--rebase] [--no-push] [--no-rework-check] [--allow-changelog-removals]
#                     [--allow-workflow-edit] [--require-qodo] [--repo-root DIR]
#   --merge          merge origin/<base> into the branch instead of rebasing it: one merge
#                    commit, no history rewrite, and a plain (fast-forward) push instead of
#                    --force-with-lease. The default when the branch (local or remote) already
#                    holds merge commits not on the base (an uzi rework merges main in), since
#                    a rebase replays every commit and re-conflicts once per commit. Use it
#                    by hand for a long linear branch; PRs are squash-merged, so the merge
#                    commit never reaches the base. A CHANGELOG.md-only conflict is
#                    union-resolved as for a rebase (exit 5).
#   --rebase         force the rebase on a branch that holds merge commits (they are dropped:
#                    git rebase linearizes).
#   --worktree DIR   where the PR branch is checked out (default: <repo-root>-land-<PR>,
#                    a sibling of the repo root). Reused if it already exists on the branch.
#                    An existing checkout (at the default path or elsewhere) is reused only
#                    if land-prep created it or --worktree names it; any other (e.g. a
#                    buddy's own tree) is refused, exit 3.
#   --skip-rebase    re-entry after you resolved a conflict by hand (`git rebase --continue`,
#                    or in merge mode the merge `git commit`, done) or after a manual renumber
#                    fix: skips straight to gates + push.
#   --fresh          start the landing over: reset the (clean) worktree to origin/<branch>
#                    and drop the recorded lease. The answer to RESULT=remote_moved.
#                    Local commits the remote lacks are kept under
#                    refs/uzi-lander/fresh-backup/pr-<PR>/<old HEAD sha> (FRESH_BACKUP=) and
#                    named, for a cherry-pick back after the rebase.
#   --gate           which `task gate:<c>` targets to run before pushing. `none` (default):
#                    no local gate; CI on the pushed head is the gate (merge.sh refuses red,
#                    pending or missing required checks), and the run prints
#                    LOCAL_GATES=none so nobody reports it as a local pass. `auto` runs the
#                    full component gates derived from the changed paths (api/, web/, agent/,
#                    controller/; gate:repo when none match); a comma list names them.
#   --no-push        stop before the push (inspect the worktree first).
#   --no-rework-check  skip the mr_rework and ci_fix guards (ONLY for a repo that is not on uzi).
#   --allow-changelog-removals  push even though the branch deletes CHANGELOG.md lines the
#                    base carries (a deliberate reword); without it that stops with exit 9.
#   --allow-workflow-edit  push a .github/workflows change onto a uzi-owned branch anyway
#                    (exit 10 otherwise). Only when no uzi push to it can follow.
#   --require-qodo   a high-stakes PR: after a successful push, ask Qodo to review the new head
#                    once (qodo-trigger.sh; prints its QODO_TRIGGER= line, never changes the exit).
#   --repo-root DIR  the checkout whose .git the worktree is added to (default: cwd's root).
#
# Guards, in order: no active mr_rework on the MR or ci_fix on its branch (worker pushes
# would collide; the check fails CLOSED when uzi cannot answer); the remote branch head and base SHA are persisted
# when the landing starts; the push uses a branch lease and refuses if either coordinate
# moved during gates or a --skip-rebase re-entry; the branch must be the PR's own head
# branch in THIS repository (never main, never a renovate branch, never a fork's).
#
# Exit codes (callers branch on these; keep them stable):
#   0  pushed (or, with --no-push, prepared) — prints NEW_HEAD=<sha>; a push re-triggers
#      CodeRabbit, so re-run watch-pr.sh afterwards
#   2  usage
#   3  gh/git error, or refusing (branch is main / not the PR's head branch)
#   4  an mr_rework run is active on this MR — defer (scripts/wait-mrrework.sh), or a ci_fix
#      run is active on its branch — let it finish or cancel it
#   5  rebase conflict — the worktree is left mid-rebase: resolve, `git add`, `git rebase
#      --continue`, then re-run with --skip-rebase. In merge mode it is left mid-merge:
#      resolve, `git add`, `git commit`, re-run with --skip-rebase. A stop whose ONLY conflicted path is
#      CHANGELOG.md is resolved automatically (changelog-union.sh keeps both sides) and the
#      rebase continued, commit by commit; the CHANGELOG guard (exit 9) still runs after.
#      The helper refuses (so this stays exit 5) when a bullet or continuation line appears
#      on both sides of one conflict block (a shared `### ` subsection heading under
#      [Unreleased] is allowed and folded), when a block holds any `## ` heading, when a
#      side deletes or rewords a line of the diff3 base section (rebases run with
#      merge.conflictStyle=diff3), or when the union would repeat a `## [<version>]` heading.
#      After every completed rebase that leaves CHANGELOG.md in the branch diff, repeated
#      branch-added `### <Section>` headings under [Unreleased] are collapsed in a separate
#      "chore: collapse duplicate CHANGELOG section headings" commit (only if it changes
#      anything)
#   6  migration renumber needs hand work — the helper's report is printed and the tree is
#      left dirty in the worktree: fix the other references, commit, re-run --skip-rebase
#   7  a gate failed — log path printed; fix in the worktree, commit, re-run --skip-rebase.
#      Before gate:web / gate:agent, `npm ci --ignore-scripts` runs when node_modules is
#      missing or its recorded package-lock.json sha256 (node_modules/.uzi-lander-lock.sha256)
#      is absent or stale
#   8  the remote head or base moved since this landing started, or the worktree and the
#      remote diverged with no landing on record — start over with --fresh. A BASE move is
#      tolerated (before the push, and at a --skip-rebase re-entry) when the base delta
#      (`git diff --name-only <recorded> <new>`) and the branch's own files share no path
#      but CHANGELOG.md (the migrations directory counts as one path) and `git rebase <new>`
#      applies, a CHANGELOG.md-only stop union-resolved as for exit 5: the branch is
#      rebased, the recorded base updated, and the push proceeds WITHOUT re-running the
#      local gate. The local gate is a pre-push courtesy: merge.sh refuses unless gh reads
#      the PR's required checks cleanly, at least one passed, and none is failing, pending
#      or cancelled, and merges with --match-head-commit, so CI stays the authoritative gate.
#      The CHANGELOG guard (exit 9) re-runs. Any other shared path or conflict (the rebase
#      aborted, worktree restored; a failed restore is exit 3) is still exit 8. The
#      branch-head check has no such tolerance.
#   9  the branch deletes CHANGELOG.md lines the base carries (usually a conflict resolved
#      from a stale copy, e.g. a --fresh backup); restore them, or pass
#      --allow-changelog-removals for a deliberate reword. Preserve base headings
#      and bullet order; collapse only branch-added duplicate subsections.
#  10  the branch is uzi-owned (agent/*, uzi/*) and changes .github/workflows files: pushing
#      it would make every later uzi push there fail (worker PAT lacks workflow scope).
#      Split the workflow edit into a separate PR, or --allow-workflow-edit
#  11  the rebased CHANGELOG.md no longer holds, under [Unreleased], a bullet block the branch
#      added there. Each block is named as "misplaced" (a CLEAN rebase filed it in a released
#      section after the base folded [Unreleased]; no conflict, so changelog-union.sh never ran)
#      or "missing" (absent everywhere: an intentional removal or reword needs a human). Nothing
#      is relocated: restore it under [Unreleased] and commit, re-run --skip-rebase. Runs right
#      after the CHANGELOG guard (exit 9), also after a pre-push base-move rebase
set -uo pipefail

REPO=""; PR=""; WT=""; WT_EXPLICIT=0; SKIP_REBASE=0; GATE="none"; PUSH=1; ROOT=""; REWORK_CHECK=1; FRESH=0; ALLOW_CL_RM=0; ALLOW_WF=0; MODE_REQ=auto; REQUIRE_QODO=0
while [ $# -gt 0 ]; do
  case "$1" in
    --worktree) WT="${2:?}"; WT_EXPLICIT=1; shift 2;;
    --skip-rebase) SKIP_REBASE=1; shift;;
    --merge) MODE_REQ=merge; shift;;
    --rebase) MODE_REQ=rebase; shift;;
    --fresh) FRESH=1; shift;;
    --gate) GATE="${2:?}"; shift 2;;
    --no-push) PUSH=0; shift;;
    --no-rework-check) REWORK_CHECK=0; shift;;
    --allow-changelog-removals) ALLOW_CL_RM=1; shift;;
    --allow-workflow-edit) ALLOW_WF=1; shift;;
    --require-qodo) REQUIRE_QODO=1; shift;;
    --repo-root) ROOT="${2:?}"; shift 2;;
    -h|--help) awk 'NR > 1 && /^set -uo pipefail/ { exit } NR > 1' "$0"; exit 2;;
    -*) echo "unknown flag: $1" >&2; exit 2;;
    *) if [ -z "$REPO" ]; then REPO="$1"; elif [ -z "$PR" ]; then PR="$1"; else echo "unexpected arg: $1" >&2; exit 2; fi; shift;;
  esac
done
[ -n "$REPO" ] && [ -n "$PR" ] || { echo "usage: land-prep.sh OWNER/REPO PR [--worktree DIR] [--skip-rebase] [--gate auto|none|list] [--no-push]" >&2; exit 2; }

if [ -z "$ROOT" ]; then
  ROOT=$(git rev-parse --show-toplevel 2>/dev/null) || { echo "not inside a git checkout; pass --repo-root" >&2; exit 3; }
fi
# The worktree default is a SIBLING of the repo root, the repo convention (never the
# root worktree itself, which stays on main).
[ -n "$WT" ] || WT="${ROOT}-land-${PR}"

log() { printf '%s [land-prep #%s] %s\n' "$(date +%H:%M:%S)" "$PR" "$*"; }
HERE=$(cd "$(dirname "$0")" && pwd) || exit 3
# shellcheck source=lib/ci-fix.sh
. "$HERE/lib/ci-fix.sh"
# shellcheck source=lib/migrations.sh
. "$HERE/lib/migrations.sh"
# shellcheck source=lib/net-retry.sh
. "$HERE/lib/net-retry.sh"
net_retry_install

# ---- PR coordinates ---------------------------------------------------------------------
pj=$(gh pr view "$PR" --repo "$REPO" --json state,headRefName,baseRefName,headRefOid,headRepository,headRepositoryOwner 2>/dev/null) \
  || { echo "gh pr view $PR failed" >&2; exit 3; }
state=$(printf '%s' "$pj" | jq -r .state)
BRANCH=$(printf '%s' "$pj" | jq -r .headRefName)
BASE=$(printf '%s' "$pj" | jq -r .baseRefName)
HEAD0=$(printf '%s' "$pj" | jq -r .headRefOid)
[ "$state" = "OPEN" ] || { echo "PR #$PR is $state, nothing to prepare" >&2; exit 3; }
# The head must be AFFIRMATIVELY this repository: owner/name equal to OWNER/REPO (case-
# insensitive, GitHub's rule). A fork, a same-owner different repo, or a deleted head repo
# (empty fields) means origin/$BRANCH is not the PR's head, and a lease push could overwrite
# an unrelated same-named branch.
head_repo=$(printf '%s' "$pj" | jq -r '"\(.headRepositoryOwner.login // "")/\(.headRepository.name // "")"')
if [ "$(printf '%s' "$head_repo" | tr '[:upper:]' '[:lower:]')" != "$(printf '%s' "$REPO" | tr '[:upper:]' '[:lower:]')" ]; then
  echo "refusing: PR #$PR's head repository is '${head_repo}', not '$REPO' (fork, other repo, or deleted); land it by hand" >&2; exit 3
fi
case "$BRANCH" in
  main|master|"$BASE") echo "refusing: PR head branch is '$BRANCH'" >&2; exit 3;;
  renovate/*) echo "refusing: '$BRANCH' is a renovate branch (renovate force-pushes it; make your own branch — see references/renovate.md)" >&2; exit 3;;
esac
log "branch=$BRANCH base=$BASE head=${HEAD0:0:8}"

# ---- guard: mr_rework and ci_fix ---------------------------------------------------------------------
# FAIL CLOSED: an absent `uzi`, a failed listing, or unreadable JSON cannot rule out an
# active rework, so each is a refusal (exit 4). Only a listing that SUCCEEDED and shows the
# repo is not connected to uzi skips the check; --no-rework-check is the explicit bypass
# for a repo that is not on uzi at all.
mrw_check() {
  local rl repo_id active n
  [ "$REWORK_CHECK" -eq 1 ] || { log "rework check skipped by --no-rework-check"; return 0; }
  command -v uzi >/dev/null 2>&1 || { log "uzi CLI absent; cannot rule out an active mr_rework (pass --no-rework-check for a repo not on uzi)"; return 4; }
  rl=$(uzi repo list --json 2>/dev/null) && printf '%s' "$rl" | jq -e 'type=="array"' >/dev/null 2>&1 \
    || { log "uzi repo list failed; cannot rule out an active mr_rework"; return 4; }
  repo_id=$(printf '%s' "$rl" | jq -r --arg p "$REPO" '.[]|select(.path_with_namespace==$p)|.id' | head -1)
  [ -n "$repo_id" ] || { log "$REPO is not connected to uzi; mr_rework check skipped"; return 0; }
  branch_writers_read "$repo_id" "$BRANCH" "$PR" \
    || { log "$WRITERS_ERR; cannot rule out active helpers"; return 4; }
  active=$WRITERS
  print_writers_visibility | while IFS= read -r l; do log "$l"; done
  n=$(printf '%s' "$active" | jq -r '[.[] | select(.kind=="mr_rework") | .id] | join(" ")')
  if [ -n "$n" ]; then log "an mr_rework run is ACTIVE on #$PR ($n) — defer (scripts/wait-mrrework.sh)"; return 4; fi
  # ci_fix shares the worker-owned branch; match pipeline_ref rather than the PR number.
  n=$(printf '%s' "$active" | jq -r '[.[] | select(.kind=="ci_fix") | .id] | join(" ")')
  if [ -n "$n" ]; then log "a ci_fix run is ACTIVE on $BRANCH ($n); decide wait/cancel with the buddy and confirm terminal state before local branch work"; return 4; fi
  return 0
}
mrw_check || exit 4

# ---- worktree -----------------------------------------------------------------------------
git -C "$ROOT" fetch origin "$BRANCH" "$BASE" --quiet || { echo "git fetch failed" >&2; exit 3; }
base_now=$(git -C "$ROOT" rev-parse "origin/$BASE" 2>/dev/null) || { echo "cannot resolve origin/$BASE" >&2; exit 3; }
# A branch can be checked out in only one worktree: if one already holds it, reuse that path
# instead of failing on `worktree add`. Any existing checkout, at the default path or found
# elsewhere, is reused only when land-prep created it (its marker sits in that worktree's git
# dir) or when --worktree names it explicitly. An unmarked checkout may be another session's
# working tree, e.g. the author of a buddy-written PR: rebasing it in place moves their HEAD.
OWN_MARK=uzi-land-prep-worktree
existing=$(git -C "$ROOT" worktree list --porcelain | awk -v b="refs/heads/$BRANCH" '$1=="worktree"{p=$2} $1=="branch" && $2==b {print p}' | head -1)
# git lists physical paths; compare against the physical form of an existing --worktree
# (macOS /var is a symlink to /private/var), so naming the tree explicitly always matches.
[ ! -d "$WT" ] || WT=$(cd "$WT" && pwd -P)
named="$WT"; [ "$WT_EXPLICIT" -eq 1 ] || named=""
if [ -n "$existing" ] && [ "$existing" != "$WT" ]; then WT="$existing"; fi
if [ -d "$WT" ] && [ "$WT" != "$named" ] && [ ! -f "$(git -C "$WT" rev-parse --absolute-git-dir 2>/dev/null)/$OWN_MARK" ]; then
  echo "refusing: $WT holds a checkout land-prep did not create (another session's?)." >&2
  echo "Rebase in your own detached worktree and push with an explicit lease, or pass --worktree $WT if that tree is yours." >&2
  exit 3
fi
if [ -d "$WT" ]; then
  cur=$(git -C "$WT" rev-parse --abbrev-ref HEAD 2>/dev/null || true)
  [ "$cur" = "$BRANCH" ] || { echo "$WT exists but is on '$cur', not '$BRANCH'; pass --worktree" >&2; exit 3; }
  log "reusing worktree $WT"
else
  git -C "$ROOT" worktree add "$WT" -B "$BRANCH" "origin/$BRANCH" --quiet || { echo "git worktree add failed" >&2; exit 3; }
  : > "$(git -C "$WT" rev-parse --absolute-git-dir)/$OWN_MARK" || { echo "cannot mark $WT as land-prep's" >&2; exit 3; }
  log "worktree $WT on $BRANCH"
fi
cd "$WT" || exit 3
# A dirty worktree stops everything BEFORE any lease is recorded: a fast-forward that a
# dirty tree silently prevented, with the lease written anyway, is exactly how a later
# clean re-run force-pushes a stale local head over the remote.
if [ -n "$(git status --porcelain)" ]; then
  if [ "$SKIP_REBASE" -eq 1 ]; then echo "worktree is dirty; commit the manual fix first, then --skip-rebase" >&2; else echo "worktree is dirty; commit or stash first" >&2; fi
  exit 3
fi
# A merge whose resolution left the tree clean is still unconcluded: committing it is the
# step that records the base as a parent. (The dirty check above catches every other
# in-progress merge state.)
if git rev-parse -q --verify MERGE_HEAD >/dev/null; then
  echo "a merge is still in progress in $WT; conclude it (git commit) or abort it (git merge --abort) first" >&2; exit 5
fi
# The lease is the remote head this LANDING started from, persisted in the worktree's git
# dir. Every later run of the same landing (--skip-rebase, or a plain restart after a
# --no-push or a failed gate) pushes against THAT head, never a refreshed origin/$BRANCH:
# otherwise a restart would accept an intervening remote commit into the lease and then
# overwrite it with the stale local branch. A landing ends when the push succeeds (the file
# is removed) or when you start over with --fresh, which resets the worktree to the remote.
GIT_DIR=$(git rev-parse --git-dir)
LEASE_FILE="$GIT_DIR/uzi-lander-lease-$PR"
BASE_FILE="$GIT_DIR/uzi-lander-base-$PR"
MODE_FILE="$GIT_DIR/uzi-lander-mode-$PR"
remote_now=$(git ls-remote origin "refs/heads/$BRANCH" | cut -f1)
[ -n "$remote_now" ] || { echo "cannot read the remote head of $BRANCH" >&2; exit 3; }
if [ "$FRESH" -eq 1 ]; then
  [ -z "$(git status --porcelain)" ] || { echo "worktree is dirty; --fresh would discard it" >&2; exit 3; }
  # The reset would silently drop local commits the remote lacks (a local fix committed
  # after the rebase, #1574). Keep the old HEAD under a backup ref and name the commits
  # whose patch the remote does not carry, so they can be cherry-picked back.
  # A failed cherry must not read as "nothing local": abort before the reset.
  cherry=$(git cherry "origin/$BRANCH" HEAD) || { echo "git cherry failed; --fresh refuses to reset without knowing which local commits it would drop" >&2; exit 3; }
  local_only=$(printf '%s\n' "$cherry" | awk '$1=="+"{print $2}')
  if [ -n "$local_only" ]; then
    # One immutable ref per reset (keyed by the old HEAD), so a later --fresh never
    # overwrites an earlier backup.
    backup="refs/uzi-lander/fresh-backup/pr-$PR/$(git rev-parse HEAD)"
    git update-ref "$backup" HEAD || { echo "could not write $backup; not resetting" >&2; exit 3; }
    log "--fresh: kept the old HEAD $(git rev-parse --short HEAD) as $backup; local commit(s) not on origin/$BRANCH (re-apply with git cherry-pick after the rebase):"
    while IFS= read -r c; do log "  $(git log -1 --format='%h %s' "$c")"; done <<< "$local_only"
    echo "FRESH_BACKUP=$backup"
  fi
  git reset -q --hard "origin/$BRANCH"; rm -f "$LEASE_FILE" "$BASE_FILE" "$MODE_FILE"; log "--fresh: worktree reset to origin/$BRANCH (${remote_now:0:8})"
fi
# Integration mode, fixed for the whole landing and recorded beside the lease: a re-entry
# integrates a moved base the same way, and a conflicting --merge/--rebase is refused until
# --fresh. A new landing (or one an older land-prep started, with no mode recorded) decides
# it here: a branch that already holds merge commits (local or remote) is merged, not
# rebased, since a rebase would replay every commit, re-conflict once per commit and drop
# the merges.
if [ -f "$LEASE_FILE" ] && [ -f "$MODE_FILE" ]; then
  MODE=$(cat "$MODE_FILE")
  case "$MODE" in merge|rebase) ;; *) echo "unreadable integration mode in $MODE_FILE; start over with --fresh" >&2; exit 3;; esac
  if [ "$MODE_REQ" != auto ] && [ "$MODE_REQ" != "$MODE" ]; then
    echo "refusing: this landing started in $MODE mode; --$MODE_REQ needs a new landing (--fresh)" >&2; exit 3
  fi
  log "integration mode: $MODE (recorded for this landing)"
else
  if [ "$MODE_REQ" = auto ]; then
    merges=$(git rev-list --merges "origin/$BASE..HEAD" "origin/$BASE..origin/$BRANCH") \
      || { echo "cannot list the branch's merge commits" >&2; exit 3; }
    if [ -n "$merges" ]; then MODE=merge; else MODE=rebase; fi
  else
    MODE="$MODE_REQ"
  fi
  log "integration mode: $MODE ($MODE_REQ)"
  if [ -f "$LEASE_FILE" ]; then printf '%s' "$MODE" > "$MODE_FILE" || { echo "cannot record $MODE_FILE" >&2; exit 3; }; fi
fi
echo "INTEGRATION=$MODE"
rebase_in_progress() {
  [ -d "$(git rev-parse --git-path rebase-merge)" ] || [ -d "$(git rev-parse --git-path rebase-apply)" ]
}
merge_in_progress() { git rev-parse -q --verify MERGE_HEAD >/dev/null; }
in_progress() { rebase_in_progress || merge_in_progress; }
abort_integration() {
  if rebase_in_progress; then git rebase --abort; elif merge_in_progress; then git merge --abort; fi
}
delta_paths() {
  printf '%s\n' "$1" | sed -e '/^$/d' -e 's|^api/internal/store/migrations/.*|api/internal/store/migrations/|' | LC_ALL=C sort -u
}
# union_continue: a rebase has stopped. Legacy direct CHANGELOG.md additions can share
# a heading, so while CHANGELOG.md is the ONLY conflicted path, resolve it as a union
# (changelog-union.sh), stage it and continue; a later commit may stop again, hence the loop.
# Returns 0 once the rebase completes, 1 on any other stop (the rebase is left in progress).
union_continue() {
  local conflicted cu_out base_file
  while rebase_in_progress; do
    conflicted=$(git diff --name-only --diff-filter=U | LC_ALL=C sort -u)
    [ "$conflicted" = "CHANGELOG.md" ] || return 1
    base_file=$(mktemp) || return 1
    git show :2:CHANGELOG.md > "$base_file" || { rm -f "$base_file"; return 1; }
    if ! cu_out=$(bash "$HERE/changelog-union.sh" --base "$base_file" CHANGELOG.md 2>&1); then
      rm -f "$base_file"; printf '%s\n' "$cu_out"; return 1
    fi
    rm -f "$base_file"
    git add CHANGELOG.md || return 1
    log "auto-resolved the CHANGELOG.md conflict at $(git rev-parse --short REBASE_HEAD 2>/dev/null || echo '?') (union of both sides)"
    if GIT_EDITOR=true git -c merge.conflictStyle=diff3 rebase --continue >/dev/null 2>&1; then return 0; fi
  done
  return 1
}
# merge_union_continue: a merge of the base INTO the branch has stopped. While CHANGELOG.md is
# the ONLY conflicted path, resolve it as a rebase stop is resolved. A merge has the sides the
# other way round (stage 2 and the first marker side are the branch), so git's conflict text
# is saved, the file is rewritten with base-side-first diff3 markers from the three index
# stages (what changelog-union.sh reads), and --merge-stages tells its release fold that stage
# 2 is the branch here. The index is never rewritten. On a refusal, an error or a catchable
# interruption git's original bytes are put back. Returns 0 once the merge is committed, 1 on
# any other stop (the merge is left in progress).
MERGE_CL_SAVED=""
restore_merge_changelog() {
  [ -n "$MERGE_CL_SAVED" ] || return 0
  trap - INT TERM HUP
  if ! cp "$MERGE_CL_SAVED/git-conflict" CHANGELOG.md; then
    # Keep the only copy of git's conflict text; the worktree's CHANGELOG.md is not it.
    log "ERROR: could not restore git's CHANGELOG.md conflict text in $WT; it is kept at $MERGE_CL_SAVED/git-conflict"
    echo "RESULT=restore_failed BACKUP=$MERGE_CL_SAVED/git-conflict WORKTREE=$WT"
    exit 3
  fi
  rm -rf "$MERGE_CL_SAVED"; MERGE_CL_SAVED=""
}
merge_union_continue() {
  local conflicted stages s1 s2 s3 d cu_out rc
  merge_in_progress || return 1
  conflicted=$(git diff --name-only --diff-filter=U | LC_ALL=C sort -u)
  [ "$conflicted" = "CHANGELOG.md" ] || return 1
  stages=$(git ls-files -u -- CHANGELOG.md) || return 1
  s1=$(printf '%s\n' "$stages" | awk '$3 == 1 { print $2 }')
  s2=$(printf '%s\n' "$stages" | awk '$3 == 2 { print $2 }')
  s3=$(printf '%s\n' "$stages" | awk '$3 == 3 { print $2 }')
  [ -n "$s1" ] && [ -n "$s2" ] && [ -n "$s3" ] || return 1
  d=$(mktemp -d "${TMPDIR:-/tmp}/land-prep-${PR}-mergecl.XXXXXX") || return 1
  if ! { cp CHANGELOG.md "$d/git-conflict" && git cat-file blob "$s1" > "$d/ancestor" \
      && git cat-file blob "$s2" > "$d/branch" && git cat-file blob "$s3" > "$d/base"; }; then
    rm -rf "$d"; return 1
  fi
  MERGE_CL_SAVED="$d"
  trap 'restore_merge_changelog; exit 130' INT TERM HUP
  # merge-file exits with the conflict count (capped at 127), or above that on an error.
  rc=0
  git merge-file -p --diff3 -L "origin/$BASE" -L ancestor -L "$BRANCH" \
    "$d/base" "$d/ancestor" "$d/branch" > CHANGELOG.md || rc=$?
  if [ "$rc" -ge 128 ]; then restore_merge_changelog; return 1; fi
  if ! cu_out=$(bash "$HERE/changelog-union.sh" --merge-stages --base "$d/base" CHANGELOG.md 2>&1); then
    printf '%s\n' "$cu_out"; restore_merge_changelog; return 1
  fi
  git add CHANGELOG.md || { restore_merge_changelog; return 1; }
  rm -rf "$d"; MERGE_CL_SAVED=""; trap - INT TERM HUP
  log "auto-resolved the CHANGELOG.md merge conflict (union of both sides, base first)"
  GIT_EDITOR=true git commit -q --no-edit >/dev/null 2>&1
}
# integrate REF [quiet]: bring REF into the branch per $MODE (rebase onto it, or merge it in),
# union-resolving a CHANGELOG.md-only stop. 0 done, 1 stopped (left in progress).
integrate() {
  local out rc=0
  if [ "$MODE" = merge ]; then
    out=$(git -c merge.conflictStyle=diff3 merge --no-ff --no-edit -q -m "Merge origin/$BASE into $BRANCH" "$1" 2>&1) || rc=$?
  else
    out=$(git -c merge.conflictStyle=diff3 rebase "$1" --quiet 2>&1) || rc=$?
  fi
  [ -n "${2:-}" ] || [ -z "$out" ] || printf '%s\n' "$out"
  [ "$rc" -ne 0 ] || return 0
  if [ "$MODE" = merge ]; then merge_union_continue; else union_continue; fi
}
# collapse_changelog BASEREF: after a completed rebase, when the branch touches CHANGELOG.md,
# collapse only branch-added repeated `### <Section>` headings under [Unreleased] (a clean rebase keeps both
# when a commit adds its own heading next to the base's). Committed separately, and only
# when it changed the file; the CHANGELOG guard accepts such a pure heading collapse.
collapse_changelog() {
  local touched cu_out base_file
  touched=$(git diff --name-only "$1...HEAD" -- CHANGELOG.md) || return 1
  [ -n "$touched" ] || return 0
  base_file=$(mktemp) || return 1
  git show "$1:CHANGELOG.md" > "$base_file" || { rm -f "$base_file"; return 1; }
  if ! cu_out=$(bash "$HERE/changelog-union.sh" --collapse --base "$base_file" CHANGELOG.md 2>&1); then
    rm -f "$base_file"; printf '%s\n' "$cu_out"; log "CHANGELOG.md heading collapse refused"; return 1
  fi
  rm -f "$base_file"
  git diff --quiet -- CHANGELOG.md && return 0
  git commit -q -m "chore: collapse duplicate CHANGELOG section headings" -- CHANGELOG.md || return 1
  log "collapsed duplicate CHANGELOG.md section headings ($(git rev-parse --short HEAD))"
}
# try_base_move OLD NEW WHAT: origin/$BASE moved OLD -> NEW since this landing started.
# Rebase onto NEW and re-record the base only when the base delta and the branch's own files
# share no path but CHANGELOG.md and the rebase applies (a CHANGELOG.md-only stop resolved by
# union_continue); otherwise leave the worktree as it was and fail. The migrations directory
# counts as ONE path: a disjoint delta can still take the branch's migration number. WHAT
# names what follows the rebase, for the log line.
try_base_move() {
  local old="$1" new="$2" what="$3" delta mine both rest pre n shared
  in_progress && return 1
  [ -z "$(git status --porcelain)" ] || { log "worktree is dirty; not integrating the moved base"; return 1; }
  delta=$(git diff --no-renames --name-only "$old" "$new") || return 1
  mine=$(git diff --no-renames --name-only "$new...HEAD") || return 1
  both=$(LC_ALL=C comm -12 <(delta_paths "$delta") <(delta_paths "$mine"))
  rest=$(printf '%s\n' "$both" | sed -e '/^CHANGELOG\.md$/d' -e '/^$/d')
  if [ -n "$rest" ]; then
    log "base delta ${old:0:8}..${new:0:8} touches the branch's own path(s): $(printf '%s' "$rest" | tr '\n' ' ')"
    return 1
  fi
  pre=$(git rev-parse HEAD)
  if ! integrate "$new" quiet; then
    # Restoring is load-bearing: exit 8 promises the worktree as it was. Any step that fails
    # to get back to $pre is an instrument failure, never a quiet "back at".
    if in_progress && ! abort_integration >/dev/null 2>&1; then
      log "ERROR: git $MODE --abort failed in $WT; the worktree is mid-$MODE, NOT at ${pre:0:8}"; exit 3
    fi
    if [ "$(git rev-parse HEAD)" != "$pre" ] && ! git reset -q --hard "$pre"; then
      log "ERROR: git reset --hard ${pre:0:8} failed in $WT; the worktree is NOT restored"; exit 3
    fi
    if in_progress || [ "$(git rev-parse HEAD)" != "$pre" ]; then
      log "ERROR: after the aborted $MODE $WT is at $(git rev-parse --short HEAD), not ${pre:0:8}; NOT restored"; exit 3
    fi
    log "$MODE of the moved base ${new:0:8} conflicts; aborted, worktree back at ${pre:0:8}"
    return 1
  fi
  BASE_SHA="$new"
  printf '%s' "$BASE_SHA" > "$BASE_FILE"
  n=$(printf '%s\n' "$delta" | sed '/^$/d' | wc -l | tr -d ' ')
  if [ -n "$both" ]; then shared="shares only CHANGELOG.md with the branch"; else shared="disjoint from the branch"; fi
  log "base moved ${old:0:8} -> ${new:0:8}; delta $shared ($n files); $what"
  collapse_changelog "$new" || exit 3
  return 0
}
if [ -f "$LEASE_FILE" ]; then
  LEASE=$(cat "$LEASE_FILE")
  [ -f "$BASE_FILE" ] || { log "landing has no recorded base; start over with --fresh"; echo "RESULT=base_unknown"; exit 8; }
  BASE_SHA=$(cat "$BASE_FILE")
  if [ "$remote_now" != "$LEASE" ]; then
    log "remote $BRANCH moved ${LEASE:0:8} -> ${remote_now:0:8} since this landing started; start over with --fresh (resets the worktree)"
    echo "RESULT=remote_moved"; exit 8
  fi
  if [ "$base_now" != "$BASE_SHA" ] && ! { [ "$SKIP_REBASE" -eq 1 ] \
      && try_base_move "$BASE_SHA" "$base_now" "${MODE}d; the gates below run on the new head"; }; then
    log "remote $BASE moved ${BASE_SHA:0:8} -> ${base_now:0:8} since this landing started; start over with --fresh"
    echo "RESULT=base_moved"; exit 8
  fi
else
  [ "$SKIP_REBASE" -eq 0 ] || { echo "no lease recorded for #$PR in this worktree; run once without --skip-rebase (a worktree ahead of the remote, e.g. after a manual commit, is accepted and records the lease)" >&2; exit 8; }
  # A NEW landing: the worktree must already contain the remote head, or be fast-forwarded
  # to it NOW (a failed fast-forward records no lease); anything else is a divergence no
  # lease can vouch for.
  if git merge-base --is-ancestor HEAD "origin/$BRANCH"; then
    if ! git merge -q --ff-only "origin/$BRANCH"; then
      echo "fast-forward of $WT to origin/$BRANCH failed; no lease recorded" >&2; exit 3
    fi
    [ "$(git rev-parse HEAD)" = "$remote_now" ] || { echo "worktree is not at the remote head after fast-forward; no lease recorded" >&2; exit 3; }
  elif ! git merge-base --is-ancestor "origin/$BRANCH" HEAD; then
    log "worktree HEAD $(git rev-parse --short HEAD) and remote ${remote_now:0:8} have diverged with no landing in progress; --fresh resets the worktree to the remote"
    echo "RESULT=diverged"; exit 8
  fi
  LEASE="$remote_now"
  BASE_SHA="$base_now"
  printf '%s' "$LEASE" > "$LEASE_FILE"
  printf '%s' "$BASE_SHA" > "$BASE_FILE"
  printf '%s' "$MODE" > "$MODE_FILE"
fi

# ---- rebase (or merge) ------------------------------------------------------------------
if [ "$SKIP_REBASE" -eq 0 ]; then
  # A CHANGELOG.md-only stop is union-resolved; anything else stops as exit 5.
  if integrate "origin/$BASE"; then
    if [ "$MODE" = merge ]; then
      log "merged origin/$BASE into $BRANCH (HEAD $(git rev-parse --short HEAD)); no commit rewritten"
    else
      log "rebased onto origin/$BASE ($(git rev-list --count "origin/$BASE..HEAD") commits)"
    fi
    collapse_changelog "origin/$BASE" || exit 3
  else
    log "$(printf '%s' "$MODE" | tr '[:lower:]' '[:upper:]') CONFLICT — worktree left mid-$MODE in $WT:"
    git status --short | grep -E '^(UU|AA|DU|UD|DD)' || git status --short
    echo "RESULT=conflict WORKTREE=$WT"
    exit 5
  fi
else
  # Resolve the state dirs through git: in a worktree `.git` is a FILE, so `.git/rebase-merge`
  # never exists there. REBASE_HEAD is not a signal: git can leave it behind after a rebase
  # that completed (seen on #1574, 2026-09-23), which blocked a finished landing.
  if rebase_in_progress; then
    echo "a rebase is still in progress in $WT; finish it (git rebase --continue) first" >&2; exit 5
  fi
  log "skip-rebase: continuing from $(git rev-parse --short HEAD)"
fi

# ---- migrations -----------------------------------------------------------------------------
# Use the same version <= base-head rule as merge.sh, including unused historical gaps.
migration_dir=api/internal/store/migrations
if ! migration_files=$(git diff --no-renames --name-only --diff-filter=A -z "$BASE_SHA...HEAD" -- "$migration_dir/" |
  jq -Rsc 'split("\u0000") | map(select(length > 0) | {filename: ., status: "added"})'); then
  echo "cannot list the branch's added migrations" >&2; exit 3
fi
if [ "$migration_files" != '[]' ]; then
  if ! migration_base=$(git ls-tree -r --name-only -z "$BASE_SHA" -- "$migration_dir/" |
    jq -Rsc 'split("\u0000") | map(split("/") | select(length == 5) | {name: last})') ||
    ! migration_info=$(migration_report "$migration_files" "$migration_base"); then
    echo "cannot compare branch migrations with the pinned base" >&2; exit 3
  fi
  if [ "$(jq '.collisions | length' <<< "$migration_info")" -gt 0 ]; then
    log "migration version at or below origin/$BASE head: running task migration:renumber"
    if ! out=$(task migration:renumber 2>&1); then
      printf '%s\n' "$out"; echo "RESULT=renumber_refused WORKTREE=$WT"; exit 6
    fi
    printf '%s\n' "$out"
    # The helper leaves renames staged and comment edits unstaged, and REPORTS other
    # references it will not touch. Commit only when the dirty set is confined to the
    # migrations directory; anything else needs a hand fix first.
    outside=$(git status --porcelain | awk '{print $NF}' | grep -v '^api/internal/store/migrations/' || true)
    # Match the helper's report lines only: its success line also says "no other references".
    if [ -n "$outside" ] || printf '%s' "$out" | grep -qE 'POSTFLIGHT --|postflight found unresolved|NOT scanned'; then
      echo "RESULT=renumber_needs_hand_fix WORKTREE=$WT"
      exit 6
    fi
    git add -A api/internal/store/migrations/
    git commit -q -m "chore: renumber migrations above the ${BASE} head (#${PR})" || { echo "commit failed" >&2; exit 3; }
    log "renumbered and committed"
  fi
fi

# ---- CHANGELOG guard ------------------------------------------------------------------------
# Preserve every nonblank base line, including subsection headings. Normalize only
# branch-added duplicate headings; base cleanup requires a separate reviewed change.
# changelog_placement_guard: a CLEAN rebase can still misfile the branch's CHANGELOG.md work.
# When the base folds [Unreleased] into a new `## [x.y.z]` section, git can apply the branch's
# new bullets under that RELEASED section without a conflict (measured 2026-10-01), so
# changelog-union.sh never runs. The bullet blocks the branch ADDED under [Unreleased] (its
# remote head $LEASE against that head's merge-base with origin/$BASE) must each still sit
# under [Unreleased] in HEAD; one that HEAD holds only outside [Unreleased] (misplaced) or nowhere (missing) stops
# here (exit 11), each named with which it is. No automatic relocation: move it by hand, commit, re-run --skip-rebase. A block is a
# `- ` line plus its indented continuation lines, compared verbatim, with one exception: a
# migration renumber (a migration file the branch head adds that HEAD carries under the same
# name with a new number prefix) may change that number inside the branch's own bullet. Only
# those OLD->NEW pairs are substituted, in one pass over whole digit tokens (chained renames
# never cascade); any other edit still stops.
# Each file read gets a trailing blank line so awk sees a first record even when it is empty.
changelog_placement_guard() {
  local mb gd stray subs lease_m head_m n pfx rest h hp
  mb=$(git merge-base "$LEASE" "origin/$BASE" 2>/dev/null) \
    || { log "cannot find the merge-base of the branch head and origin/$BASE for the CHANGELOG placement check"; exit 3; }
  gd=$(mktemp -d "${TMPDIR:-/tmp}/land-prep-${PR}-clplace.XXXXXX") || exit 3
  { git show "$mb:CHANGELOG.md" 2>/dev/null; echo; } > "$gd/1"
  { git show "$LEASE:CHANGELOG.md" 2>/dev/null; echo; } > "$gd/2"
  { git show "HEAD:CHANGELOG.md" 2>/dev/null; echo; } > "$gd/3"
  subs=""
  lease_m=$(git ls-tree --name-only "$LEASE" -- api/internal/store/migrations/ 2>/dev/null | sed 's|.*/||')
  head_m=$(git ls-tree --name-only HEAD -- api/internal/store/migrations/ 2>/dev/null | sed 's|.*/||')
  while IFS= read -r n; do
    [ -n "$n" ] || continue
    printf '%s\n' "$head_m" | grep -qxF "$n" && continue
    pfx=$(printf '%s' "$n" | grep -oE '^[0-9]+' || true); [ -n "$pfx" ] || continue
    rest=${n#"$pfx"}
    while IFS= read -r h; do
      [ -n "$h" ] || continue
      printf '%s\n' "$lease_m" | grep -qxF "$h" && continue
      hp=$(printf '%s' "$h" | grep -oE '^[0-9]+' || true)
      [ -n "$hp" ] && [ "${h#"$hp"}" = "$rest" ] && subs="$subs ${pfx}:${hp}"
    done <<< "$head_m"
  done <<< "$lease_m"
  stray=$(awk -v subs="$subs" '
    function renum(s,   j, np, pr, k, M, out, tok) {
      np = split(subs, pr, " ")
      for (j = 1; j <= np; j++) { k = pr[j]; sub(/:.*/, "", k); M[k] = pr[j]; sub(/^[^:]*:/, "", M[k]) }
      out = ""
      while (match(s, /[0-9]+/)) {
        tok = substr(s, RSTART, RLENGTH)
        out = out substr(s, 1, RSTART - 1) ((tok in M) ? M[tok] : tok)
        s = substr(s, RSTART + RLENGTH)
      }
      return out s
    }
    function out() { if (cur != "") { if (isu) U[f, cur] = 1; else R[f, cur] = 1; if (isu && f == 2) B[++nb] = cur; cur = "" } }
    FNR == 1 { out(); f++ }
    /^## / { out(); isu = ($0 ~ /^## \[Unreleased\]/); next }
    /^### / { out(); next }
    /^- / { out(); cur = $0; next }
    /^[ \t]+[^ \t]/ { if (cur != "") cur = cur "\037" $0; next }
    { out() }
    END {
      out()
      for (i = 1; i <= nb; i++) {
        b = B[i]
        if (!((1, b) in U) && !((3, b) in U) && !(subs != "" && (3, renum(b)) in U)) {
          t = b; sub(/\037.*/, "", t)
          print (((3, b) in R) ? "misplaced (only in a released section): " : "missing (absent from the rebased file; a removal or reword needs a human): ") t
        }
      }
    }' "$gd/1" "$gd/2" "$gd/3") || { rm -rf "$gd"; echo "cannot read CHANGELOG.md for the placement check" >&2; exit 3; }
  rm -rf "$gd"
  if [ -n "$stray" ]; then
    log "the rebased CHANGELOG.md no longer holds bullet(s) the branch added under [Unreleased] there:"
    printf '%s\n' "$stray" | cut -c1-160
    log "restore each block under [Unreleased] with its matching ### heading, commit, and re-run with --skip-rebase; an intentional removal or reword needs a separate reviewed decision, and committing it alone does not clear this guard"
    echo "RESULT=changelog_misplaced WORKTREE=$WT"
    exit 11
  fi
}
changelog_guard() {
  local cl_diff removed
  [ "$ALLOW_CL_RM" -eq 0 ] || return 0
  cl_diff=$(git diff --unified=0 "origin/$BASE..HEAD" -- CHANGELOG.md) \
    || { echo "cannot diff CHANGELOG.md against origin/$BASE" >&2; exit 3; }
  # Branch-only heading normalization deletes no existing nonblank base line.
  # Include headings: a base subsection must remain in its original position.
  removed=$(printf '%s\n' "$cl_diff" | awk '
    /^@@/ {inh = 1; next}
    inh && /^-/ {line = substr($0, 2); if (line !~ /^[ \t]*$/) print "-" line}
  ') || exit 3
  if [ -n "$removed" ]; then
    log "branch deletes CHANGELOG.md line(s) that origin/$BASE carries:"
    printf '%s\n' "$removed" | cut -c1-160
    echo "RESULT=changelog_removal WORKTREE=$WT"
    exit 9
  fi
}
changelog_guard
changelog_placement_guard

# ---- gates --------------------------------------------------------------------------------
lock_sha() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{print $1}'
}
if [ "$GATE" != "none" ]; then
  if [ "$GATE" = "auto" ]; then
    changed=$(git diff --name-only "origin/$BASE...HEAD")
    GATES=()
    printf '%s\n' "$changed" | grep -q '^api/' && GATES+=(gate:api)
    printf '%s\n' "$changed" | grep -q '^web/' && GATES+=(gate:web)
    printf '%s\n' "$changed" | grep -q '^agent/' && GATES+=(gate:agent)
    printf '%s\n' "$changed" | grep -q '^controller/' && GATES+=(gate:controller)
    [ "${#GATES[@]}" -gt 0 ] || GATES=(gate:repo)
  else
    IFS=',' read -r -a parts <<< "$GATE"
    GATES=()
    for p in "${parts[@]}"; do GATES+=("gate:$p"); done
  fi
  # A fresh sibling worktree has no node_modules, and deps-check then fails the gate as an
  # instrument failure. Install from the lockfile, always with --ignore-scripts (agent/'s
  # agent-browser postinstall rewrites a host-wide binary; deps-check-gate.sh).
  # A REUSED worktree keeps node_modules across a base move that bumped the lockfile, which
  # deps-check fails the same way: reinstall whenever the sha256 recorded at the last install
  # differs from the current package-lock.json, or none was recorded (fail toward a reinstall).
  for g in "${GATES[@]}"; do
    case "$g" in gate:web) pkg=web;; gate:agent) pkg=agent;; *) continue;; esac
    [ -f "$pkg/package-lock.json" ] || continue
    want=$(lock_sha "$pkg/package-lock.json")
    [ -n "$want" ] || { echo "cannot hash $pkg/package-lock.json (sha256sum/shasum)" >&2; exit 3; }
    stamp="$pkg/node_modules/.uzi-lander-lock.sha256"
    if [ ! -d "$pkg/node_modules" ]; then why="node_modules missing"
    elif [ ! -f "$stamp" ]; then why="no recorded lockfile hash"
    elif [ "$(cat "$stamp")" != "$want" ]; then why="package-lock.json changed since the last install"
    else continue
    fi
    npmlog=$(mktemp "${TMPDIR:-/tmp}/land-prep-${PR}-npm-ci-${pkg}.XXXXXX")
    log "installing $pkg/ dependencies ($why; npm ci --ignore-scripts) -> $npmlog"
    if ! (cd "$pkg" && npm ci --ignore-scripts --no-audit --no-fund) > "$npmlog" 2>&1; then
      tail -n 40 "$npmlog"
      echo "RESULT=gate_failed GATE=$g LOG=$npmlog WORKTREE=$WT"; exit 7
    fi
    printf '%s\n' "$want" > "$stamp" || { echo "cannot record $stamp" >&2; exit 3; }
  done
  for g in "${GATES[@]}"; do
    logf=$(mktemp "${TMPDIR:-/tmp}/land-prep-${PR}-${g//:/-}.XXXXXX")
    log "running task $g -> $logf"
    if ! task "$g" > "$logf" 2>&1; then
      tail -n 40 "$logf"
      echo "RESULT=gate_failed GATE=$g LOG=$logf WORKTREE=$WT"
      exit 7
    fi
    log "task $g green"
  done
else
  log "local gates not run (--gate none): CI on the pushed head is the gate"
  echo "LOCAL_GATES=none (awaiting CI on the pushed head; not a local pass)"
fi

# ---- workflow-file stop ----------------------------------------------------------------------
# Your token has workflow scope; uzi's worker PAT does not, and GitHub refuses ANY push of a
# branch whose workflow tree differs from the base with that PAT. So a workflow edit on a
# uzi-owned branch makes every later uzi push there fail atomically (mr_rework, a ci_fix
# adopt, a re-run), losing that run's commits. Stop before pushing one.
wf=$(git diff --name-only "origin/$BASE..HEAD" -- .github/workflows/) \
  || { log "cannot read the branch's workflow-file diff against origin/$BASE; not pushing"; exit 3; }
if [ -n "$wf" ]; then
  case "$BRANCH" in
    agent/*|uzi/*)
      if [ "${ALLOW_WF:-0}" -ne 1 ] && [ "$PUSH" -eq 1 ]; then
        log "STOP: $BRANCH is uzi-owned and changes workflow files: $(printf '%s' "$wf" | tr '\n' ' ')"
        log "every later uzi push to this branch (mr_rework, ci_fix, re-run) would fail with workflow_scope_missing"
        log "move the workflow edit to a separate maintainer PR landed after this one, or pass --allow-workflow-edit when no uzi push can follow"
        echo "RESULT=workflow_edit WORKTREE=$WT"
        exit 10
      fi ;;
  esac
  log "NOTE: branch changes workflow files (your token has workflow scope; the worker's does not): $(printf '%s' "$wf" | tr '\n' ' ')"
fi

NEW_HEAD=$(git rev-parse HEAD)
if [ "$PUSH" -eq 0 ]; then
  echo "RESULT=prepared NEW_HEAD=$NEW_HEAD WORKTREE=$WT (no push)"
  exit 0
fi

# ---- push -----------------------------------------------------------------------------------
mrw_check || exit 4
remote_now=$(git ls-remote origin "refs/heads/$BRANCH" | cut -f1)
if [ "$remote_now" != "$LEASE" ]; then
  log "remote $BRANCH moved ${LEASE:0:8} -> ${remote_now:0:8} since the start; re-run from scratch"
  echo "RESULT=remote_moved"
  exit 8
fi
base_remote_now=$(git ls-remote origin "refs/heads/$BASE" | cut -f1)
[ -n "$base_remote_now" ] || { echo "cannot read the remote head of $BASE" >&2; exit 3; }
if [ "$base_remote_now" != "$BASE_SHA" ]; then
  moved=0
  if git fetch origin "$BASE" --quiet && base_fetched=$(git rev-parse "origin/$BASE") \
      && try_base_move "$BASE_SHA" "$base_fetched" "${MODE}d without re-gating: CI on the pushed head is the authoritative gate"; then
    moved=1
    changelog_guard
    changelog_placement_guard
    NEW_HEAD=$(git rev-parse HEAD)
  fi
  if [ "$moved" -eq 0 ]; then
    log "remote $BASE moved ${BASE_SHA:0:8} -> ${base_remote_now:0:8} during preparation; refusing stale-base push"
    echo "RESULT=base_moved"
    exit 8
  fi
fi
# Merge mode never rewrites history, so its push is a plain fast-forward: a remote that
# advanced past the lease meanwhile is rejected (non-fast-forward) rather than overwritten.
if [ "$MODE" = merge ]; then
  if ! git merge-base --is-ancestor "$LEASE" HEAD; then
    log "merge mode: HEAD does not contain the remote head ${LEASE:0:8}; not pushing (start over with --fresh)"
    echo "RESULT=diverged"; exit 8
  fi
  push_cmd=(git push origin "HEAD:refs/heads/${BRANCH}" --quiet)
else
  push_cmd=(git push --force-with-lease="${BRANCH}:${LEASE}" origin "HEAD:refs/heads/${BRANCH}" --quiet)
fi
if "${push_cmd[@]}"; then
  rm -f "$LEASE_FILE" "$BASE_FILE" "$MODE_FILE"
  log "pushed ${NEW_HEAD:0:8} (lease ${LEASE:0:8}); a re-review follows — run watch-pr.sh"
  echo "RESULT=pushed NEW_HEAD=$NEW_HEAD OLD_HEAD=$HEAD0 WORKTREE=$WT"
  # Qodo does not re-review pushes (references/qodo.md): ask once on the new head. A failure
  # here never fails the push; watch-pr.sh --require-qodo still holds the merge.
  if [ "$REQUIRE_QODO" = 1 ]; then
    "$HERE/qodo-trigger.sh" "$REPO" "$PR" --expect-head "$NEW_HEAD" || true
  fi
  exit 0
fi
echo "RESULT=push_failed"
exit 3
