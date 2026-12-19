#!/usr/bin/env bash
# Collect retrospective Code cross-check evidence. Read-only towards uzi and
# the forge; writes only under a NEW output directory.
#
#   collect.sh <new-out-dir> [N=10] [owner/repo=vtmocanu/uzi]
#
# Cohort: the newest N terminal runs in <owner/repo> that required a code
# check, by created_at, whatever became of their PR. Every cohort run gets the
# same attempt evidence; runs are then mapped to distinct PRs, and runs with no
# PR go under no-pr/. manifest.json records the cohort and every loss (short
# window, no PR, PR by state, fetch failure), so a reader can see what the
# sample does not cover. GitHub only.
#
# `uzi run list` is a bounded window and this script does not page past it:
# when the window holds fewer eligible runs than requested, the manifest says
# so and the result is NOT "the last N eligible runs".
set -euo pipefail
out=${1:?new output directory}; n=${2:-10}; repo=${3:-vtmocanu/uzi}
[ -e "$out" ] && { echo "refusing to reuse $out: a retry must not mix in stale PRs or runs" >&2; exit 2; }
mkdir -p "$out/runs" "$out/no-pr"
: > "$out/failures.tsv"
fail() { printf '%s\t%s\n' "$1" "$2" >> "$out/failures.tsv"; }

uzi run list --json 2>/dev/null > "$out/runs.json"
jq --arg repo "$repo" --argjson n "$n" '
  [.[] | select(.repo_path==$repo and .forge_type=="github" and .code_cross_check_required==true
                and (.status=="completed" or .status=="failed" or .status=="cancelled"))]
  | sort_by(.created_at) | reverse | .[0:$n]
  | map({id,kind,harness,status,created_at,mr_iid,mr_state})' "$out/runs.json" > "$out/cohort.json"
window=$(jq 'length' "$out/runs.json")

# Attempt evidence for EVERY cohort run, PR or not, plus the other runs in the
# window on a cohort PR: an earlier attempt outside the cohort still governs
# the findings that followed it. cohort.json says which runs are counted.
while read -r r pr; do
  if ! uzi run get "$r" --json 2>/dev/null > "$out/runs/raw-$r.json"; then
    fail "runs/raw-$r.json" "uzi run get failed"; rm -f "$out/runs/raw-$r.json"; continue
  fi
  if [ "$pr" = null ]; then dest="$out/no-pr"; else dest="$out/pr-$pr"; fi
  mkdir -p "$dest"
  jq '{id,kind,harness,model,effort,status,title,issue_iid,created_at,finished_at,branch,mr_iid,
       code:.code_cross_check_summary,
       plan:(.plan_cross_check_summary|if .==null then null else {rounds:(.rounds|length), findings:.findings} end)}' \
    "$out/runs/raw-$r.json" > "$dest/run-$r.json"
done < <(jq -r --arg repo "$repo" --slurpfile cohort "$out/cohort.json" '
    ($cohort[0]|map(.id)) as $ids | ($cohort[0]|map(.mr_iid)|map(select(.!=null))) as $prs
    | .[] | select(.repo_path==$repo and .forge_type=="github" and .code_cross_check_required==true)
    | select((.id|IN($ids[])) or (.mr_iid!=null and (.mr_iid|IN($prs[]))))
    | [.id,(.mr_iid|tostring)]|@tsv' "$out/runs.json")

# list <file> <what> <jq filter> <gh api args...>: a failed fetch is recorded
# and leaves an empty list, so one bad PR never aborts or poisons the batch.
list() {
  local f=$1 what=$2 filter=$3; shift 3
  if gh api --paginate "$@" --jq "$filter" 2>/dev/null | jq -s . > "$f.tmp"; then mv "$f.tmp" "$f"
  else fail "$f" "$what fetch failed"; rm -f "$f.tmp"; echo '[]' > "$f"; fi
}
while read -r pr; do
  d="$out/pr-$pr"; mkdir -p "$d"
  if ! gh api "repos/$repo/pulls/$pr" \
      --jq '{number,title,state,user:.user.login,created_at,merged_at,base:.base.sha,head:.head.sha,merge_commit_sha,additions,deletions,changed_files,html_url}' \
      > "$d/pr.json" 2>/dev/null; then
    fail "$d/pr.json" "PR metadata fetch failed"
    jq -n --argjson pr "$pr" '{number:$pr, unavailable:true}' > "$d/pr.json"
  fi
  list "$d/commits.json" commits '.[]|{sha:.sha,date:.commit.committer.date,msg:(.commit.message|split("\n")[0])}' \
    "repos/$repo/pulls/$pr/commits"
  # Full bot comments are the audit source: nothing is filtered except to bots.
  list "$d/bot-inline.json" "inline comments" \
    '.[]|select(.user.type=="Bot")|{id,node_id,user:.user.login,path,line,original_line,commit:.commit_id,original_commit:.original_commit_id,created_at,updated_at,in_reply_to_id,html_url,body}' \
    "repos/$repo/pulls/$pr/comments"
  list "$d/bot-reviews.json" reviews \
    '.[]|select(.user.type=="Bot")|{id,user:.user.login,state,commit:.commit_id,submitted_at,html_url,body}' \
    "repos/$repo/pulls/$pr/reviews"
  list "$d/bot-issue-comments.json" "PR comments" \
    '.[]|select(.user.type=="Bot")|{id,user:.user.login,created_at,updated_at,html_url,body}' \
    "repos/$repo/issues/$pr/comments"
  # Thread state (resolved, outdated) exists only in GraphQL. Paginated; a
  # thread with more than 20 comments is flagged downstream, not silently cut.
  # shellcheck disable=SC2016  # GraphQL variables, not shell
  list "$d/threads.json" "review threads" '.data.repository.pullRequest.reviewThreads.nodes[]' \
    graphql -F owner="${repo%/*}" -F name="${repo#*/}" -F pr="$pr" -f query='
    query($owner:String!,$name:String!,$pr:Int!,$endCursor:String){repository(owner:$owner,name:$name){pullRequest(number:$pr){
      reviewThreads(first:100,after:$endCursor){pageInfo{hasNextPage endCursor} nodes{isResolved isOutdated path line
        comments(first:20){totalCount nodes{databaseId author{login} createdAt body}}}}}}}'
  printf '%s\tinline=%s\treviews=%s\tcomments=%s\tthreads=%s\n' "$pr" \
    "$(jq length "$d/bot-inline.json")" "$(jq length "$d/bot-reviews.json")" \
    "$(jq length "$d/bot-issue-comments.json")" "$(jq length "$d/threads.json")"
done < <(jq -r '[.[]|select(.mr_iid!=null)|.mr_iid]|unique|reverse|.[]' "$out/cohort.json")

jq -n --arg repo "$repo" --argjson n "$n" --argjson window "$window" \
  --slurpfile cohort "$out/cohort.json" --rawfile failures "$out/failures.tsv" '
  ($cohort[0]) as $c | {
    repo: $repo, requested: $n, collected_at: (now|todate),
    cohort_runs: ($c|length),
    short_of_requested: (($c|length) < $n),
    run_list_window: $window,
    window_note: "uzi run list is a bounded window and this collector does not page past it; when short_of_requested is true, or the cohort reaches the oldest run in the window, this is not the last N eligible runs",
    oldest_run: ($c|map(.created_at)|min), newest_run: ($c|map(.created_at)|max),
    by_status: ($c|group_by(.status)|map({(.[0].status): length})|add),
    runs_without_pr: ($c|map(select(.mr_iid==null))|length),
    distinct_prs: ($c|map(select(.mr_iid!=null)|.mr_iid)|unique|length),
    prs_by_state: ($c|map(select(.mr_iid!=null))|unique_by(.mr_iid)|group_by(.mr_state)|map({(.[0].mr_state//"unknown"): length})|add),
    fetch_failures: ($failures|split("\n")|map(select(length>0)))
  }' > "$out/manifest.json"
cat "$out/manifest.json"
