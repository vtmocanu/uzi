#!/usr/bin/env bash
#
# watch-pr.sh — poll a GitHub PR to merge-readiness for the uzi-lander flow.
#
# It combines the signals a merge decision here actually needs, so a session stops
# hand-rolling (and mis-writing) the same waiter each run:
#   1. required CI is settled and green on the PR's *current* head, every context the base
#      branch's rules require having reported;
#   2. a reviewer bot (CodeRabbit and/or Greptile, per --reviewer) has reviewed that exact
#      head and left no live (unresolved) inline findings;
#   3. no in-flight uzi `ci_fix` on this branch or `mr_rework` on this MR (which would race a local
#      fix or a merge — see references/mr-rework.md);
#   4. no every-author blocker (lib/pr-comments.sh), whatever --reviewer says: ANY
#      unresolved, non-outdated review thread from any author, bots included (`threads=`),
#      an open code-scanning alert on the head (`code_scanning=`; `unavailable` when code
#      scanning is not enabled), or an unacknowledged comment / review body (`unacked=`;
#      ack-comments.sh). Their text is printed only as sanitized UNTRUSTED rows; and
#   5. when no review can arrive on its own (CodeRabbit rate-limited, skipped or absent),
#      it says so with a distinct exit code instead of timing out, so the caller can
#      wait for the reset, trigger Greptile, or fall back to a local review.
#
# Usage: watch-pr.sh OWNER/REPO PR [interval_secs] [max_polls]
#                    [--reviewer any|coderabbit|greptile|none] [--reviewer-grace MIN]
#                    [--require-qodo] [--max-unknown N]
#   --since SHA       wait for contributor activity instead of merge-readiness. Use the
#                     full reviewed commit SHA. Exit 13 on a changed head, a PR-author
#                     comment/review/thread reply created after watcher startup, or a head
#                     CI approval request (run id + attempt) not already pending at the first
#                     read. Ignore other humans, bots and edits to older
#                     comments. Never merges,
#                     requests reviews, or approves CI. Other readiness flags do not gate.
#   --writers-only    hold watch for a PR you are not landing yet (waiting for a CI slot, or a
#                     reviewed local head not pushed). Ignores CI, review and findings; exits 10
#                     on an active ci_fix on the branch, 4 on an active mr_rework on the PR, 14
#                     when the PR head moves from the first head seen. A red head is exactly when
#                     uzi may start a ci_fix, which the readiness mode never waits to see.
#                     Not combinable with --since. Max polls elapsed is exit 2, as usual.
#   --after ISO8601   override the discussion cutoff (requires --since); accept seconds,
#                     optional fractional seconds, and Z or a signed HH:MM UTC offset.
#                     Activity must be strictly newer. Head/CI triggers ignore this cutoff.
#   interval_secs default 60, max_polls default 60.
#   --reviewer        which bot must have reviewed the head (default any: either one).
#                     Selecting ONE bot (coderabbit|greptile) also makes the OTHER fully
#                     non-blocking: its in-flight review is not waited on and its live findings
#                     do not gate — the way to say "ignore CodeRabbit, land on Greptile" (or the
#                     reverse). `any` waits for and counts both. `none` gates on CI + mr_rework
#                     only (the local-review fallback path; live findings from either bot still
#                     count). The poll log always prints the raw per-bot counts either way.
#   --require-qodo   also require a completed Qodo OSS review comment for the exact head,
#                     newer than the latest /agentic_review command if one exists.
#                     Missing Qodo uses the reviewer grace and exits 6 with qodo_missing.
#   --reviewer-grace  minutes to wait for an ABSENT reviewer before exit 6 (default 10,
#                     measured from the first poll). CodeRabbit's walkthrough normally
#                     lands a few minutes after the PR opens; Greptile's check-run appears
#                     ~12 s after `@greptileai review`. Pass 2 right after triggering.
#   --max-unknown     consecutive polls with a failed or unreadable lookup before exit 9
#                     (default 5, or $WATCH_PR_MAX_UNKNOWN). A Greptile review still running
#                     (`greptile_pending`) is a wait, not a failure, and does not count.
#                     Every poll line names the unknown lookups (`unknown_lookups=`).
#   --ci-grace        minutes a mergeable=MERGEABLE head may report NO checks at all (gh: "no
#                     required checks reported", or `[]`) and still read as pending CI
#                     (`ci_unregistered=<s>`), for queued runners (default 15, or
#                     $WATCH_PR_CI_GRACE). Measured from the first poll that saw the head,
#                     which is never earlier than its push. Past it, the empty listing is the
#                     `ci_checks` unknown again; any other checks failure is unknown at once.
#
# When Greptile has not reviewed the head, the poll line carries `greptile_last_reviewed=<sha>`,
# its newest verdict on an earlier commit (informational: `git range-diff` it against a rebased
# head to decide whether to re-run Greptile). It never gates.
#
# Exit codes (callers branch on these; keep them stable):
#   0  merge-ready — CI green on head, the required reviewer(s) reviewed this head with
#      0 live findings, no active mr_rework or ci_fix.
#   1  red — a required CI check failed on the head.
#   2  timeout — readiness not reached within max_polls, or the head never resolved.
#      NOTE: exit 0 is trustworthy; exit 2 means "inspect manually", never "merge".
#   3  findings — the head is reviewed but live findings remain to triage: CodeRabbit's
#      and Greptile's inline findings, every-author threads, open code-scanning alerts and
#      unacknowledged comments (RESULT splits them: cr= gr= cr_unconfirmed= threads=
#      code_scanning= unacked=; the blocker rows print just above it). live= sums the
#      gating parts: every open thread, the counted bots' non-thread findings, alerts, acks.
#      cr_unconfirmed= is the raw count of tally-less non-APPROVED CodeRabbit reviews on the
#      head; it adds to live= only while CodeRabbit has no verdict on the head. With a
#      verdict, such a review body is gated by unacked= alone (clears once acknowledged).
#   4  mr_rework active — an mr_rework run is on this MR; defer, let it finish, re-run.
#   5  CodeRabbit rate-limited on this head, CI settled, and no Greptile review either.
#      Prints CR_RESET_MIN=<n> when the walkthrough names the reset window. Wait it out
#      (scripts/cr-rate-limit.sh --wait), then trigger `@coderabbitai review` ONCE.
#   6  no reviewer will come on its own: CodeRabbit skipped this head (its status names
#      the reason: base branch, >100 files, ignored title keyword) or is absent past the
#      grace, and Greptile has not reviewed it. Trigger a bot or use a local reviewer.
#      With --require-qodo, reason=qodo_missing means the selected reviewer gate cleared
#      and Qodo's exact-head review is still absent after the grace.
#   7  CodeRabbit rejected `@coderabbitai review` because it considers the last commit
#      already reviewed; post `@coderabbitai full review` once, then re-run this watcher.
#   8  conflict — the PR conflicts with its base (mergeable=CONFLICTING). GitHub runs no
#      pull_request CI on it, so nothing will arrive: rebase with land-prep.sh, re-run.
#      mergeable=UNKNOWN (GitHub still computing) is not a conflict; it keeps polling.
#   9  unknown — --max-unknown consecutive polls could not read a lookup; RESULT names them
#      (RESULT=unknown_persistent lookups=a,b). Fix or inspect that lookup; never merge on it.
#  10  ci_fix ownership — active on this branch (even with green CI), or recent while CI is red.
#      CI_FIX_ACTIVE/RECENT name the runs; decide wait/cancel/review before local work.
#  13  author attention — --since observed head_changed, author_activity or a
#      new ci_approval_required. Inspect the reason; this is never merge-readiness.
#  14  head moved — --writers-only saw the PR head change from the first head it read
#      (RESULT=head_changed from=<sha> to=<sha>). Someone pushed; re-snapshot.
# Branch-writer resolution precedes conflicts: unreadable uzi plus CONFLICTING is exit 9, not 8.
#
# "CodeRabbit reviewed this head" is the union of robust signals, because a
# zero-actionable incremental review can post NO new review object AND re-anchor no
# finding (references/review-signals.md): (a) a CodeRabbit review whose commit_id == the
# head SHA, (c) the walkthrough comment's final_review_risk marker naming the head SHA,
# (e) the walkthrough's change_assessment_commit:"<head>" marker when final_review_risk is
# gone, or
# (d) an "equivalent head" — CodeRabbit reviewed an earlier commit A and the delta
# A..HEAD is only the merge-in of the PR base branch plus regenerated artifacts, so no
# new branch-authored code exists for it to review (a logic-free merge commit; #819).
# "Greptile reviewed this head" is its `Greptile Review` check-run on the head SHA at
# status completed (its summary carries "N files reviewed, M comments added"); with 0
# findings Greptile posts NO review object. When a push races the trigger the run lands on
# an older commit instead, and the head's only marker is Greptile's own PR-body edit naming it
# (read from the authenticated edit history, never the live body) or a head review object
# when comments were added, bound to that run (lib/greptile-verdict.sh, greptile_paired_verdict).
# The script errs toward timeout (exit 2) rather than a false "ready".
# GitHub quota handback (all modes): exit 12, RESULT=gh_rate_limited,
# GH_RATE_LIMIT_RESOURCE/RESET/RESET_AT and GH_RETRY_AT (reset + 5s).
# Re-arm after GH_RETRY_AT; this is never readiness or unknown-streak exhaustion.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/cr-signal.sh
. "$HERE/lib/cr-signal.sh"
# shellcheck source=lib/gh-ratelimit.sh
. "$HERE/lib/gh-ratelimit.sh"
# shellcheck source=lib/review-threads.sh
. "$HERE/lib/review-threads.sh"
# shellcheck source=lib/greptile-verdict.sh
. "$HERE/lib/greptile-verdict.sh"
# shellcheck source=lib/qodo-review.sh
. "$HERE/lib/qodo-review.sh"
# shellcheck source=lib/required-checks.sh
. "$HERE/lib/required-checks.sh"
# shellcheck source=lib/pr-comments.sh
. "$HERE/lib/pr-comments.sh"
# shellcheck source=lib/net-retry.sh
. "$HERE/lib/net-retry.sh"
# shellcheck source=lib/ci-fix.sh
. "$HERE/lib/ci-fix.sh"
net_retry_install

usage() { echo "usage: watch-pr.sh OWNER/REPO PR [--since FULL_SHA [--after ISO8601] | --writers-only] [interval_secs] [max_polls] [--reviewer any|coderabbit|greptile|none] [--reviewer-grace MIN] [--require-qodo] [--max-unknown N] [--ci-grace MIN]" >&2; exit 2; }

REVIEWER="any"; REQUIRE_QODO=0; GRACE_MIN=10; MAX_UNKNOWN="${WATCH_PR_MAX_UNKNOWN:-5}"; CI_GRACE_MIN="${WATCH_PR_CI_GRACE:-15}"
SINCE=""; AFTER=""; activity_after=""; WRITERS_ONLY=0; held_head=""; approval_baseline=""
POS=()
while [ $# -gt 0 ]; do
  case "$1" in
    --since) [ $# -ge 2 ] && [ -n "$2" ] || usage; SINCE=$2; shift 2;;
    --after) [ $# -ge 2 ] && [ -n "$2" ] || usage; AFTER=$2; shift 2;;
    --writers-only) WRITERS_ONLY=1; shift;;
    --reviewer) REVIEWER="${2:?}"; shift 2;;
    --require-qodo) REQUIRE_QODO=1; shift;;
    --reviewer-grace) GRACE_MIN="${2:?}"; shift 2;;
    --max-unknown) MAX_UNKNOWN="${2:?}"; shift 2;;
    --ci-grace) CI_GRACE_MIN="${2:?}"; shift 2;;
    -h|--help) usage;;
    -*) echo "unknown flag: $1" >&2; usage;;
    *) POS+=("$1"); shift;;
  esac
done
[ "${#POS[@]}" -ge 2 ] || usage
REPO=${POS[0]}
PR=${POS[1]}
INTERVAL=${POS[2]:-60}
MAX=${POS[3]:-60}
case "$REVIEWER" in any|coderabbit|greptile|none) ;; *) echo "bad --reviewer: $REVIEWER" >&2; usage;; esac
case "$MAX_UNKNOWN" in ''|*[!0-9]*|0) echo "bad --max-unknown: $MAX_UNKNOWN" >&2; usage;; esac
case "$CI_GRACE_MIN" in ''|*[!0-9]*) echo "bad --ci-grace: $CI_GRACE_MIN" >&2; usage;; esac
if [ -n "$SINCE" ] && ! [[ "$SINCE" =~ ^[0-9a-fA-F]{40}$ ]]; then echo 'bad --since: use a full commit SHA' >&2; usage; fi
SINCE=$(printf '%s' "$SINCE" | tr 'A-F' 'a-f')
if [ -n "$SINCE" ] && [ "$WRITERS_ONLY" -eq 1 ]; then echo '--writers-only and --since are exclusive' >&2; usage; fi
if [ -n "$AFTER" ]; then
  [ -n "$SINCE" ] || { echo '--after requires --since' >&2; usage; }
  activity_after=$(iso8601_epoch "$AFTER") || { echo 'bad --after: use an ISO8601 timestamp with seconds and a timezone' >&2; usage; }
fi
cj_errf=$(mktemp "${TMPDIR:-/tmp}/watch-pr-checks.XXXXXX") || exit 2
trap 'rm -f "$cj_errf"' EXIT

# unk LOOKUP: this poll's LOOKUP failed or was unreadable. Names it for the poll line and
# the persistent-unknown exit.
unk() {
  unknown=1
  case ",$unk_why," in *",$1,"*) ;; *) unk_why="${unk_why:+$unk_why,}$1" ;; esac
}
# unknown_streak: count a poll whose unknowns are not all a running review (greptile_pending);
# exit 9 once MAX_UNKNOWN such polls run back to back.
unk_streak=0
unknown_streak() {
  gh_rate_limit_stop
  case ",$unk_why," in
    ,greptile_pending,) unk_streak=0 ;;
    *) unk_streak=$((unk_streak + 1)) ;;
  esac
  if [ "$unk_streak" -ge "$MAX_UNKNOWN" ]; then
    echo "RESULT=unknown_persistent lookups=$unk_why polls=$unk_streak"
    exit 9
  fi
}

# A request that SUCCEEDED but returned a payload jq cannot read must count as UNKNOWN,
# never as "zero findings" — that is a route to a false ready. `gh api --paginate` emits
# one document per page, so the checks slurp and test every page's shape.
pages_are_arrays() { printf '%s' "$1" | jq -es 'length>0 and all(.[]; type=="array")' >/dev/null 2>&1; }
pages_are_checkruns() { printf '%s' "$1" | jq -es 'length>0 and all(.[]; type=="object" and has("check_runs"))' >/dev/null 2>&1; }
is_array() { printf '%s' "$1" | jq -e 'type=="array"' >/dev/null 2>&1; }

# Share the existing poll budget and unknown/quota handling. Fetch only activity,
# not merge gates: a contributor may respond while CI or review findings remain red.
watch_author_activity() {
  local raw kind item runs run_id pr_author
  if ! [[ "$head" =~ ^[0-9a-f]{40}$ ]]; then unk pr_view; return; fi
  if [ "$head" != "$SINCE" ]; then
    echo "RESULT=author_attention reason=head_changed head=$head"; exit 13
  fi
  pr_author=$(printf '%s' "$pv" | jq -er '.author.login | select(type == "string" and length > 0)' 2>/dev/null) || { unk author_identity; return; }
  for kind in comment review reply; do
    case "$kind" in
      comment) item="issues/$PR/comments" ;;
      review) item="pulls/$PR/reviews" ;;
      reply) item="pulls/$PR/comments" ;;
    esac
    if raw=$(gh api --paginate "repos/$REPO/$item?per_page=100" 2>/dev/null) && pages_are_arrays "$raw" &&
       item=$(new_author_activity_json "$raw" "$kind" "$activity_after" "$pr_author"); then
      if [ "$item" != null ]; then
        echo "RESULT=author_attention reason=author_activity kind=$kind id=$item head=$head"; exit 13
      fi
    else unk "author_$kind"; fi
  done
  # Approval requests already pending at the first successful read are the baseline, keyed
  # by run id and attempt (a rerun reuses the id); only a later request exits 13.
  if runs=$(gh api --paginate "repos/$REPO/actions/runs?head_sha=$head&event=pull_request&per_page=100" 2>/dev/null) &&
     pending=$(printf '%s' "$runs" | jq -cs --arg head "$head" '
       if length > 0 and all(.[]; (.workflow_runs | type) == "array") then
         [.[].workflow_runs[] | select(.head_sha == $head)
           | select(.status == "action_required" or .conclusion == "action_required")
           | if (.id | type) == "number" and (.run_attempt | type) == "number" and .run_attempt > 0
               and .run_attempt == (.run_attempt | floor)
             then "\(.id):\(.run_attempt)" else error("invalid run id or attempt") end]
       else error("unreadable runs") end' 2>/dev/null); then
    if [ -z "$approval_baseline" ]; then approval_baseline=$pending; return; fi
    run_id=$(jq -nr --argjson now "$pending" --argjson seen "$approval_baseline" '
      [$now[] | select(. as $k | $seen | index($k) | not)] | first // "none" | split(":")[0]')
    if [ "$run_id" != none ]; then
      echo "RESULT=author_attention reason=ci_approval_required run=$run_id head=$head"; exit 13
    fi
  else unk author_ci; fi
}

# uzi repo_id for the mr_rework check, resolved lazily inside the loop. THREE states are
# kept distinct so a failed lookup never masquerades as "not connected" (which would skip
# the rework check and risk a false ready): `repo_known=1` + non-empty id = connected, run
# the check; `repo_known=1` + empty id = genuinely not connected, safe to skip; `repo_known=0`
# = the `uzi repo list` never succeeded, an UNKNOWN that blocks readiness. mr_iid is per-repo,
# so the run filter matches on repo_id AND mr_iid.
repo_id=""
repo_known=0
start_ts=$(date +%s)
[ -n "$activity_after" ] || activity_after=$start_ts
pr_fields=headRefOid,state,baseRefName,mergeable,mergeStateStatus,headRefName
[ -z "$SINCE" ] || pr_fields="$pr_fields,author"

i=0
while [ "$i" -lt "$MAX" ]; do
  i=$((i + 1))
  # Any lookup that FAILS (network/API error) sets unknown=1 for this iteration, so the
  # decision is deferred to the next poll rather than made on a masked zero. A failed lookup
  # is not the same as a zero result.
  unknown=0; unk_why=""

  if [ -z "$SINCE" ] && [ "$repo_known" -eq 0 ]; then
    # Only a listing that parses as an array is a KNOWN answer; malformed output must not
    # become "known, not connected" (which would skip the rework check on a false empty id).
    if rl=$(uzi repo list --json 2>/dev/null) && is_array "$rl"; then
      if repo_id=$(printf '%s' "$rl" | jq -r --arg p "$REPO" '[.[]|select(.path_with_namespace==$p)|.id]|first // ""' 2>/dev/null); then
        repo_known=1
      fi
    fi
  fi

  pv=$(gh pr view "$PR" --repo "$REPO" --json "$pr_fields" 2>/dev/null || true)
  head=$(printf '%s' "$pv" | jq -r '.headRefOid // empty' 2>/dev/null || true)
  req_base=$(printf '%s' "$pv" | jq -r '.baseRefName // empty' 2>/dev/null || true)
  pstate=$(printf '%s' "$pv" | jq -r '.state // empty' 2>/dev/null || true)
  if [ -z "$head" ]; then
    unk pr_view
    echo "try $i: head unresolved (retrying) unknown_lookups=$unk_why"
    unknown_streak
    sleep "$INTERVAL"
    continue
  fi
  if [ "$pstate" != "OPEN" ]; then echo "RESULT=pr_not_open state=$pstate"; exit 2; fi
  # The held baseline is the first valid head, recorded before any writer lookup can fail.
  if [ "$WRITERS_ONLY" -eq 1 ]; then
    [ -n "$held_head" ] || held_head=$head
    if [ "$head" != "$held_head" ]; then echo "RESULT=head_changed from=$held_head to=$head"; exit 14; fi
  fi
  if [ -n "$SINCE" ]; then
    watch_author_activity
    if [ "$unknown" -eq 1 ]; then unknown_streak; else unk_streak=0; fi
    echo "try $i: waiting_on_author head=$head unknown_lookups=${unk_why:-none}"
    sleep "$INTERVAL"
    continue
  fi
  # Resolve branch writers before conflict/rebase routing. Known-not-connected is
  # distinct from an unreadable listing; failed ownership lookups never mean none.
  mrw_active=0
  CI_FIX_ACTIVE=unknown; CI_FIX_RECENT=unknown; CI_FIX_ACTIVE_COUNT=0
  if [ "$repo_known" -eq 0 ]; then
    unk uzi_repo_list
  elif [ -z "$repo_id" ]; then
    CI_FIX_ACTIVE=none; CI_FIX_RECENT=none
  elif branch_writers_read "$repo_id" "$(printf '%s' "$pv" | jq -r '.headRefName // empty')" "$PR" \
       && writers_summarize; then
    print_writers_visibility
    # CI_FIX_RECENT stays owner-scoped: reuse the fallback's run list, else read it separately.
    rl2=$WRITERS_RUNS
    [ -n "$rl2" ] || rl2=$(uzi run list --json 2>/dev/null || echo 'x')
    if ci_fix_snapshot "$rl2" "$repo_id" "$(printf '%s' "$pv" | jq -r '.headRefName // empty')" 2>/dev/null \
       && writers_include_owner_active "$rl2" "$repo_id" "$(printf '%s' "$pv" | jq -r '.headRefName // empty')" "$PR" 2>/dev/null; then
      mrw_active=$WRITERS_MRW_COUNT
    else unk ci_fix; fi
  else
    unk mr_rework
    unk ci_fix
  fi
  echo "CI_FIX_ACTIVE=$CI_FIX_ACTIVE"
  echo "CI_FIX_RECENT=$CI_FIX_RECENT"
  if [ "$unknown" -ne 0 ]; then unknown_streak; sleep "$INTERVAL"; continue; fi
  if [ "$CI_FIX_ACTIVE_COUNT" -gt 0 ]; then echo "RESULT=ci_fix_active"; exit 10; fi
  if [ "$WRITERS_ONLY" -eq 1 ]; then
    if [ "$mrw_active" -gt 0 ]; then echo "RESULT=mr_rework_active"; exit 4; fi
    unk_streak=0
    echo "try $i: held head=${head:0:8} writers=none"
    sleep "$INTERVAL"
    continue
  fi
  mergeable=$(printf '%s' "$pv" | jq -r '.mergeable // empty' 2>/dev/null || true)
  if [ "$mergeable" = "CONFLICTING" ]; then
    echo "try $i: head=${head:0:8} mergeable=CONFLICTING merge_state=$(printf '%s' "$pv" | jq -r '.mergeStateStatus // empty' 2>/dev/null || true)"
    echo "RESULT=conflict (GitHub runs no CI on a conflicting PR; rebase with land-prep.sh)"
    exit 8
  fi

  # CI: required checks gate; definitively empty requirements gate all reported checks.
  # Unreadable rules never select that fallback. `cancel` is
  # a non-ready state (a cancelled required check = supersession, not green). Parse the JSON
  # by validity, NOT by gh's exit code — `gh pr checks` exits non-zero merely for pending.
  # The payload must be a NON-EMPTY array: `{}` or `[]` (a PR whose checks have not
  # registered yet, or a malformed reply) would count as zero failing / zero pending and
  # forge a green, so both are unknown. A required context the base branch's rules name but
  # the list lacks has not registered yet: it counts as pending (lib/required-checks.sh).
  fail=0; pend=0; cancel=0; missing=0; ci_wait=""
  # The first poll that saw this head starts its --ci-grace window.
  if [ "$head" != "${seen_head:-}" ]; then seen_head="$head"; seen_ts=$(date +%s); fi
  # Re-read every poll: a retargeted PR or rules change must not use stale requirements.
  req_ctx=""
  if [ -n "$req_base" ]; then req_ctx=$(required_contexts "$REPO" "$req_base") || req_ctx=""; fi
  cj=""; cj_rc=0
  if [ -n "$req_ctx" ]; then
    cj=$(pr_ci_checks "$REPO" "$PR" "$req_ctx" "$head" "$req_base" 2>"$cj_errf") || cj_rc=$?
  else
    unk required_rules
  fi
  if ci_checks_valid "$cj" && [ "$(printf '%s' "$cj" | jq length)" -gt 0 ]; then
    fail=$(printf '%s' "$cj" | jq '[.[]|select(.bucket=="fail")]|length') || unk ci_checks
    pend=$(printf '%s' "$cj" | jq '[.[]|select(.bucket=="pending")]|length') || unk ci_checks
    cancel=$(printf '%s' "$cj" | jq '[.[]|select(.bucket=="cancel")]|length') || unk ci_checks
    if [ -n "$req_ctx" ]; then
      missing=$(missing_required "$req_ctx" "$cj") || unk ci_checks
      pend=$((pend + ${missing:-0}))
    else
      unk required_rules
    fi
    if [ "$cj_rc" -ne 0 ] && [ "$fail" -eq 0 ] && [ "$pend" -eq 0 ] && [ "$cancel" -eq 0 ]; then unk ci_checks; fi
  elif [ -n "$req_ctx" ] && [ "$mergeable" = MERGEABLE ] \
       && { [ "$(printf '%s' "$cj" | jq -c . 2>/dev/null)" = "[]" ] || grep -qF 'no required checks reported' "$cj_errf" || grep -qF 'no checks reported' "$cj_errf"; } \
       && [ $(( $(date +%s) - seen_ts )) -lt $(( CI_GRACE_MIN * 60 )) ]; then
    # No checks registered yet on a fresh MERGEABLE head (queued runners): pending CI, not
    # unknown. mergeable=UNKNOWN (still computing, may yet conflict) gets no grace.
    ci_wait=$(( $(date +%s) - seen_ts )); pend=1
  else
    unk ci_checks
  fi

  # CodeRabbit's check-run title or legacy commit-status description on the head
  # (lib/cr-signal.sh): the one place CR states why it did NOT review — "Review rate limited", "Review skipped:
  # reviews are disabled for this base branch" / "147 files exceed the limit of 100" /
  # "ignored keyword in the PR title" — and "Review in progress" while it works. The
  # `state` is `success` even when rate-limited, so only the description is read. Absent
  # (no context) = CR has not touched this head at all.
  cr_desc=""; cr_pending=0; cr_limited=0; cr_skipped=0; cr_absent=0; cr_status_at=""
  # Since 2026-11 CR reports through its `coderabbitai` check-run, not the status
  # (lib/cr-signal.sh reads both, newest wins).
  if cr_sig=$(cr_head_signal "$REPO" "$head"); then
    cr_status_at=${cr_sig%%$'\t'*}; cr_desc=${cr_sig#*$'\t'}
    [ "$cr_desc" = "$cr_sig" ] && { cr_desc=""; cr_status_at=""; }
    case "$cr_desc" in
      "") cr_absent=1 ;;
      *"in progress"*) cr_pending=1 ;;
      *"rate limited"*) cr_limited=1 ;;
      *"skipped"*) cr_skipped=1 ;;
    esac
  else
    unk cr_status
  fi

  # Signal (a): a CodeRabbit review object on this exact head that is a VERDICT — APPROVED
  # (its clean pass: empty, tally-less body) or one carrying the "Actionable comments
  # posted: N" tally. A tally-less COMMENTED/CHANGES_REQUESTED review on the head is NOT a
  # verdict: CodeRabbit puts grouped / outside-diff findings in that review BODY, which the
  # inline count below never sees, so it is counted as an UNCONFIRMED finding instead when
  # the head has no verdict (cr_reviewed=0: no APPROVED or tallied review on it). Next to a verdict,
  # that body is gated by the every-author ack (unacked) only; see the live computation.
  # Two gotchas handled here: `gh api --jq`
  # does NOT accept jq's --arg (so the head SHA is passed to standalone jq), and `gh api
  # --paginate` emits one array PER PAGE (so pages are slurped with `-s`/`.[][]`).
  cr_reviewed=0; cr_unconfirmed=0
  cr_a=""; gr_review_id=""; gr_review_at=""
  if rev_raw=$(gh api --paginate "repos/$REPO/pulls/$PR/reviews" 2>/dev/null) && pages_are_arrays "$rev_raw"; then
    # shellcheck disable=SC2016  # $h is a jq var (--arg), must stay single-quoted
    rev_on_head=$(printf '%s' "$rev_raw" | jq -rs --arg h "$head" \
      '[.[][]|select(.user.login=="coderabbitai[bot]" and .commit_id==$h
                     and (.state=="APPROVED" or ((.body // "")|test("Actionable comments posted: [0-9]+"))))]|length' 2>/dev/null) || unk reviews
    [ "${rev_on_head:-0}" -gt 0 ] && cr_reviewed=1
    # shellcheck disable=SC2016
    cr_unconfirmed=$(printf '%s' "$rev_raw" | jq -rs --arg h "$head" \
      '[.[][]|select(.user.login=="coderabbitai[bot]" and .commit_id==$h
                     and .state!="APPROVED" and (((.body // "")|test("Actionable comments posted: [0-9]+"))|not))]|length' 2>/dev/null) || unk reviews
    # cr_a: the commit CodeRabbit reviewed MOST RECENTLY (any head), for the equivalent-head
    # signal (d) below. Reviews come back oldest-first, so the last coderabbit entry is its
    # newest verdict. Empty when CodeRabbit has posted no review object yet.
    cr_a=$(printf '%s' "$rev_raw" | jq -rs \
      '[.[][]|select(.user.login=="coderabbitai[bot]")]|last|.commit_id // empty' 2>/dev/null) || unk reviews
    # Greptile posts a review object only when it adds comments. Keep its current-head review
    # id so old still-anchored comments from prior reviews cannot contaminate this pass.
    gr_review_id=$(printf '%s' "$rev_raw" | jq -rs --arg h "$head" \
      '[.[][]|select(.user.login=="greptile-apps[bot]" and .commit_id==$h)]|last|.id // empty' 2>/dev/null) || unk reviews
    gr_review_at=$(printf '%s' "$rev_raw" | jq -rs --arg h "$head" \
      '[.[][]|select(.user.login=="greptile-apps[bot]" and .commit_id==$h)]|last|.submitted_at // empty' 2>/dev/null) || unk reviews
  else
    unk reviews
  fi
  # Signal (c): the walkthrough comment, which CodeRabbit edits in place each pass and which
  # covers the zero-actionable incremental case (that posts no review object). It keys on the
  # `final_review_risk` block — "**Merge Risk:** ... · up to `<short-sha>`" between
  # `<!-- final_review_risk_start -->` / `<!-- final_review_risk_end -->`. (The older
  # `recent_review` "between BASE and HEAD" range is gone: 0 occurrences across PRs #807/#809/
  # #812 on 2026-08-29 — CodeRabbit migrated to final_review_risk. Parsing it was dead-format
  # matching over the whole body, which could false-match an unrelated "between … and <sha>"
  # phrase and forge a ready; removed. If it ever returns, signal (a) still covers a real review.)
  #
  # FAIL CLOSED, because reviewed_head=1 + live=0 is the auto-merge trigger: (1) exactly ONE
  # walkthrough comment is expected (CodeRabbit edits it in place) — 0 or >1 means don't trust
  # signal (c) at all, leave cr_reviewed to signal (a); and (2) the SHA is parsed only INSIDE
  # the final_review_risk block, so an unrelated "up to `<sha>`" phrase elsewhere in the body
  # cannot forge a match. The exact bot login is matched so a crafted comment can't spoof it.
  #
  # The rate-limit block ("Next included review available in N minutes") lives in the
  # comment CR edits in place when it refused this head (on #1428 the same comment as the
  # summary); N is relative to that comment's updated_at, so it is converted to a
  # REMAINING figure here. Read from the newest such comment, independently of the
  # exactly-one walkthrough rule (it is informational, not a merge signal).
  cr_reset_min=""; cr_full_required=0
  if issue_c=$(gh api --paginate "repos/$REPO/issues/$PR/comments" 2>/dev/null) && pages_are_arrays "$issue_c"; then
    wt_count=$(printf '%s' "$issue_c" | jq -rs '[.[][]|select(.user.login=="coderabbitai[bot]")|select(.body|contains("<!-- walkthrough_start -->"))]|length' 2>/dev/null) || unk issue_comments
    if [ "${wt_count:-0}" -eq 1 ]; then
      wt_body=$(printf '%s' "$issue_c" | jq -rs '.[][]|select(.user.login=="coderabbitai[bot]")|select(.body|contains("<!-- walkthrough_start -->"))|.body' 2>/dev/null || true)
      # final_review_risk marker: "up to `<sha>`" parsed ONLY within its own block.
      fr_block=$(printf '%s' "$wt_body" | awk '/final_review_risk_start/{f=1} f{print} /final_review_risk_end/{f=0}')
      # shellcheck disable=SC2016  # the backticks are LITERAL text in CodeRabbit's marker, not a subshell
      fr_head=$(printf '%s' "$fr_block" | grep -oE 'up to `[0-9a-f]{5,40}`' | tail -1 | grep -oE '[0-9a-f]{5,40}' || true)
      if [ -n "$fr_head" ] && printf '%s' "$head" | grep -q "^$fr_head"; then cr_reviewed=1; fi
      # Signal (e): CodeRabbit's newer machine-readable head marker. On some PRs it drops the
      # final_review_risk block entirely (0 occurrences on #1502, 2026-09-21) and instead emits
      # an HTML comment naming the exact commit it assessed:
      #   change_assessment_commit:"<full-40-char-sha>"
      # alongside a recent_review block whose text is "No actionable comments were generated in
      # the recent review" when the incremental is clean. Match the FULL head SHA in quotes,
      # inside the single walkthrough comment only (wt_count==1 above). A mid-review or
      # post-push walkthrough still names the OLDER commit, so this exact-head match cannot
      # forge a ready; finding liveness stays with reviewThreads (cr_live), so a clean marker
      # never zeroes a genuinely unresolved thread.
      case "$wt_body" in *"change_assessment_commit:\"$head\""*) cr_reviewed=1 ;; esac
    fi
    # A "Review triggered." acknowledgement NEWER than a "Review rate limited" status means
    # the quota reset and the review was accepted; CodeRabbit flips the status to "in
    # progress" only some seconds later. Reading the stale status in that window exited 5
    # six seconds after cr-rate-limit.sh's trigger (#1574, 2026-09-23). Treat it as in
    # flight. A status re-stamped AFTER the ack (a genuine second refusal) still reads
    # rate-limited, and an unparseable or missing timestamp keeps the old reading.
    if [ "$cr_limited" -eq 1 ] && [ -n "$cr_status_at" ]; then
      ack_at=$(printf '%s' "$issue_c" | jq -rs '[.[][]|select(.user.login=="coderabbitai[bot]")|select(.body|test("(Full review|Review) triggered\\."))|.created_at]|max // empty' 2>/dev/null || true)
      if [ -n "$ack_at" ] && [ "$(jq -rn --arg a "$ack_at" --arg s "$cr_status_at" '($a|sub("\\.[0-9]+";"")|fromdateiso8601) > ($s|sub("\\.[0-9]+";"")|fromdateiso8601)' 2>/dev/null)" = true ]; then
        cr_limited=0; cr_pending=1; cr_desc="$cr_desc (superseded by review triggered $ack_at)"
      fi
    fi
    rl_row=$(printf '%s' "$issue_c" | jq -rs '[.[][]|select(.user.login=="coderabbitai[bot]")|select(.body|contains("rate limited by coderabbit.ai"))]|last|select(.!=null)|"\(.updated_at)\t\(.body)"' 2>/dev/null || true)
    if [ -n "$rl_row" ]; then
      rl_ts=${rl_row%%$'\t'*}   # no `| head -1`: SIGPIPE on a large body under pipefail kills the poll (141)
      rl_n=$(printf '%s' "$rl_row" | awk '/auto-generated comment: rate limited by coderabbit.ai/{f=1} f{print} /end of auto-generated comment: rate limited/{f=0}' \
             | grep -oE 'available in [0-9]+ minutes' | tail -1 | grep -oE '[0-9]+' || true)
      if [ -n "$rl_n" ] && [ -n "$rl_ts" ]; then
        rl_epoch=$(jq -rn --arg t "$rl_ts" '$t|sub("\\.[0-9]+";"")|fromdateiso8601' 2>/dev/null || true)
        if [ -n "$rl_epoch" ]; then
          cr_reset_min=$(( ( rl_epoch + rl_n*60 - $(date +%s) + 59 ) / 60 ))
          [ "$cr_reset_min" -lt 0 ] && cr_reset_min=0
        fi
      fi
    fi
    # A normal review command can receive a terminal "already reviewed" reply while the
    # status remains the stale Review completed from an older head. Surface the prescribed
    # full-review command immediately, but only once: a later user full-review command
    # suppresses this state while CodeRabbit starts it.
    cr_full_required=$(printf '%s' "$issue_c" | jq -rs '
      ([.[][]|select(((.user.login|test("\\[bot\\]$"))|not)
                      and (((.body // "")|gsub("^\\s+|\\s+$";""))=="@coderabbitai review"))]|last) as $ask
      | if $ask==null then 0 else
          ([.[][]|select(.user.login=="coderabbitai[bot]" and .created_at>$ask.created_at
                         and ((.body // "")|contains("Already reviewed the last commit"))
                         and ((.body // "")|contains("@coderabbitai full review")))]|last) as $reply
          | if $reply==null then 0 else
              ([.[][]|select(((.user.login|test("\\[bot\\]$"))|not)
                             and .created_at>$reply.created_at
                             and (((.body // "")|gsub("^\\s+|\\s+$";""))=="@coderabbitai full review"))]|length) as $full
              | if $full==0 then 1 else 0 end
            end
        end' 2>/dev/null) || unk issue_comments
  else
    unk issue_comments
  fi

  qodo_review_id=""; qodo_note=""
  if [ "$REQUIRE_QODO" -eq 1 ]; then
    if pages_are_arrays "${issue_c:-}"; then
      qodo_review_id=$(printf '%s' "$issue_c" | jq -sc 'add' | qodo_head_review_id "$REPO" "$head") || unk qodo_review
    fi
    qodo_note=" qodo_review=${qodo_review_id:+c${qodo_review_id}}"
    [ -n "$qodo_review_id" ] || qodo_note=" qodo_review=missing"
  fi

  # CodeRabbit liveness comes from GraphQL reviewThreads: REST line anchors survive a human
  # resolving the thread and therefore over-count settled findings. Fail closed when the
  # thread listing is unreadable or paginated beyond the bounded query.
  cr_live=0; gr_live=0; gr_scoped_total=0; threads_ok=0
  if thread_nodes=$(fetch_review_threads "$REPO" "$PR"); then
    threads_ok=1
    cr_live=$(printf '%s' "$thread_nodes" | jq \
      '[.[]|select(.isResolved==false and .isOutdated==false)
            |select(any(.comments.nodes[]?; ((.author.login // "") as $l | $l == "coderabbitai" or $l == "coderabbitai[bot]")))]|length' 2>/dev/null) || unk review_threads
  else
    unk review_threads
  fi
  # Greptile liveness is scoped to its current-head review id; the check-run tally below
  # proves whether GitHub has exposed the complete set. Liveness also drops comments whose
  # thread is resolved (gr_live_c), as CodeRabbit's does; the tally check keeps them all.
  gr_live_c='[]'; gr_anchored=0
  if pull_c=$(gh api --paginate "repos/$REPO/pulls/$PR/comments" 2>/dev/null) && pages_are_arrays "$pull_c"; then
    gr_live_c=$(printf '%s' "$pull_c" | jq -s 'add // []' 2>/dev/null) || { gr_live_c='[]'; unk pull_comments; }
    gr_anchored=$(printf '%s' "$gr_live_c" | jq '[.[]|select(.user.login=="greptile-apps[bot]" and .line!=null)]|length' 2>/dev/null) || unk pull_comments
    if [ "$threads_ok" -eq 1 ]; then
      gr_live_c=$(printf '%s' "$gr_live_c" | drop_resolved_comments "$thread_nodes") || { gr_live_c='[]'; unk pull_comments; }
    fi
    if [ -n "$gr_review_id" ]; then
      gr_scoped_total=$(printf '%s' "$pull_c" | jq -rs --argjson rid "$gr_review_id" \
        '[.[][]|select(.user.login=="greptile-apps[bot]" and .pull_request_review_id==$rid)]|length' 2>/dev/null) || unk pull_comments
      gr_live=$(printf '%s' "$gr_live_c" | jq -r --argjson rid "$gr_review_id" \
        '[.[]|select(.user.login=="greptile-apps[bot]" and .pull_request_review_id==$rid and .line!=null)]|length' 2>/dev/null) || unk pull_comments
    else
      gr_live=$(printf '%s' "$gr_live_c" | jq -r \
        '[.[]|select(.user.login=="greptile-apps[bot]" and .line!=null)]|length' 2>/dev/null) || unk pull_comments
    fi
  else
    unk pull_comments
  fi

  # Greptile: its `Greptile Review` check-run on the head (app slug greptile-apps). Absent =
  # not triggered on this head (Greptile is on-demand here: greptile.json autoReview []).
  # "Reviewed" needs ALL of: status completed, conclusion success, and the "N files
  # reviewed, M comments added" summary — a completed check that failed, was cancelled or
  # skipped is not a review. `gh api --paginate` emits one object per page, so slurp first.
  gr_state="absent"; gr_summary=""; gr_concl=""
  if cr_raw=$(gh api --paginate "repos/$REPO/commits/$head/check-runs" 2>/dev/null) && pages_are_checkruns "$cr_raw"; then
    gr_json=$(printf '%s' "$cr_raw" | greptile_newest_run) || { unk greptile_checkruns; gr_json=""; gr_state="unreadable"; }
    [ "$gr_json" = "{}" ] && gr_json=""
    if [ -n "$gr_json" ]; then
      gr_state=$(printf '%s' "$gr_json" | jq -r '.status // "absent"' 2>/dev/null) || unk greptile_checkruns
      gr_concl=$(printf '%s' "$gr_json" | jq -r '.conclusion // ""' 2>/dev/null) || unk greptile_checkruns
      gr_summary=$(printf '%s' "$gr_json" | jq -r '.output.summary // ""' 2>/dev/null | grep -oE '[0-9]+ files reviewed, [0-9]+ comments added' || true)
    fi
  else
    # Not `absent`: that means "read, and Greptile has no run here", which is what lets an
    # earlier verdict scope the findings below. An unreadable listing must not.
    gr_state="unreadable"
    unk greptile_checkruns
  fi
  # No completed review run on the head: a push that raced `@greptileai review` leaves the run
  # on an older commit while Greptile reviewed this head (PR #1698). A head review object, or
  # Greptile's own PR-body edit (authenticated edit history) naming this head, bound to the
  # one run that completed right after it and started after the newest trigger, is a review
  # of this head (lib/greptile-verdict.sh, greptile_paired_verdict). It outranks a stale
  # queued/in_progress duplicate the newest trigger did not start; a newer trigger is pending.
  # A completed non-review run on the head (failure, no summary) keeps today's reading.
  gr_via=""; gr_pending=0
  case "$gr_state" in
    absent|queued|in_progress)
      gp_rc=0
      if gp_issue=$(printf '%s' "${issue_c:-}" | jq -se 'if length>0 and all(.[]; type=="array") then add else error("x") end' 2>/dev/null); then
        greptile_paired_verdict "$REPO" "$PR" "$head" "$gr_review_at" "$gp_issue" || gp_rc=$?
      else gp_rc=1; fi
      case "$gp_rc" in
        0) if [ -n "$GRP_SHA" ]; then
             gr_state="completed"; gr_concl="success"; gr_summary="$GRP_SUMMARY"; gr_via="($GRP_NOTE)"
           fi ;;
        2) gr_pending=1; gr_via="(pending: trigger $GRP_TRIGGER is newer than the run that reviewed ${head:0:8})" ;;
        *) unk greptile_paired ;;
      esac ;;
  esac
  # Greptile's outside-diff findings live in one ISSUE comment, not in a review object
  # (lib/greptile-verdict.sh, greptile_outside_diff). They count toward its tally and stay
  # live until Greptile drops them from that comment.
  god_total=0; god_head=0
  if [ -n "${issue_c:-}" ] && greptile_outside_diff "$head" < <(printf '%s' "$issue_c" | jq -s 'add // []'); then
    god_total="$GOD_TOTAL"; god_head="$GOD_HEAD"
  else
    unk greptile_outside_diff
  fi
  gr_reviewed=0; gr_added=""
  if [ "$gr_state" = "completed" ] && [ "$gr_concl" = "success" ] && [ -n "$gr_summary" ]; then
    gr_reviewed=1
    gr_added=$(printf '%s' "$gr_summary" | grep -oE '[0-9]+ comments added' | grep -oE '^[0-9]+' || true)
    # The inline share of the tally: the head pass's outside-diff bullets are not review comments.
    gr_inline_added=$(( ${gr_added:-0} - god_head ))
    if [ "$gr_added" = "0" ]; then
      # Greptile posts no review object for a clean pass; the explicit current-head zero is
      # authoritative and every still-anchored Greptile comment belongs to an older pass.
      gr_live=0; god_total=0
    elif [ "$gr_inline_added" -le 0 ]; then
      # Every comment this pass added is outside the diff, so no review object exists and
      # none is needed; older inline comments were superseded by this full-diff pass.
      gr_live=0; gr_scoped_total=0
    elif [ -z "$gr_review_id" ]; then
      # A summary says inline comments were added but no current-head review id can scope
      # them. Fail closed rather than mixing old and new comments into a false finding set.
      unk greptile_tally
    elif [ "$gr_scoped_total" -ne "$gr_inline_added" ]; then
      # GitHub can expose the completed check/review before all inline comments. Until the
      # review-scoped count matches Greptile's own tally, the finding set is incomplete.
      unk greptile_tally
    fi
  fi
  # No Greptile review on THIS head, yet Greptile comments are still anchored. A push
  # re-anchors every older comment, so lib/greptile-verdict.sh scopes them to Greptile's
  # newest EARLIER verdict rather than re-counting a finding a later pass superseded. It
  # applies only when the head carries no Greptile evidence at all, and it is liveness
  # only: gr_reviewed stays the exact-head answer, so this never satisfies the reviewer
  # gate. A newer Greptile review still running (rc 2) defers like an in-progress head.
  gr_prior=""
  if [ "$gr_reviewed" -eq 0 ] && [ "${gr_anchored:-0}" -gt 0 ]; then
    gr_flat="$gr_live_c"
    gr_rc=0
    gr_issue_flat=$(printf '%s' "${issue_c:-}" | jq -s 'add // []' 2>/dev/null) || gr_issue_flat='x'
    greptile_scope_live "$REPO" "$PR" "$head" "$gr_state" "$gr_review_id" "$gr_live" "$gr_flat" "$gr_issue_flat" "$gr_anchored" || gr_rc=$?
    if [ "$gr_rc" -eq 0 ]; then
      gr_live="$GRL_LIVE"; gr_prior="$GRL_NOTE"
    else
      if [ "$gr_rc" -eq 2 ]; then unk greptile_pending; else unk greptile_prior; fi
      [ "$gr_rc" -eq 2 ] && gr_prior="pending"
    fi
  fi
  # Informational only, never gating: Greptile's newest verdict on an EARLIER commit, so the
  # lander can `git range-diff` it against a rebased head and decide whether to re-run it.
  gr_last=""
  if [ "$gr_reviewed" -eq 0 ] && greptile_prior_verdict "$REPO" "$PR" "$head" 2>/dev/null; then gr_last="$GRV_SHA"; fi
  gr_live=$(( gr_live + god_total ))
  [ "$gr_state" = "completed" ] && [ "$gr_reviewed" -eq 0 ] && gr_state="completed(${gr_concl:-no-conclusion}, no summary)"
  # An unconfirmed CodeRabbit review counts as live; Greptile is scoped to its current-head
  # review, cleared by an explicit clean zero-comment summary, or, with no review on this
  # head, scoped to its newest earlier verdict (gr_prior above).
  #
  # Reviewer override (--reviewer): selecting ONE bot makes the OTHER bot's REVIEW signals
  # non-blocking — its unconfirmed review and REST-scoped findings do not gate here, and its
  # in-flight review is not waited on below. It never waives an unresolved THREAD: every
  # open thread, the ignored bot's included, gates below (threads=). cr_live stays in the log
  # line as information; its threads are inside threads=.
  cr_counts=1; gr_counts=1
  case "$REVIEWER" in
    coderabbit) gr_counts=0 ;;
    greptile)   cr_counts=0 ;;
  esac
  live=0
  # cr_unconfirmed gates only while CodeRabbit has NO verdict on the head (cr_reviewed=0:
  # no same-head APPROVED, tallied or walkthrough-covered review, whatever the review order).
  # Once a verdict exists, an extra tally-less COMMENTED review body is
  # gated by the every-author unacked count below (it blocks until acknowledged), so counting
  # it here too would hold watch-pr at findings forever after the ack. The poll and RESULT
  # lines still print the raw cr_unconfirmed count.
  [ "$cr_counts" -eq 1 ] && [ "$cr_reviewed" -eq 0 ] && live=$(( live + cr_unconfirmed ))
  [ "$gr_counts" -eq 1 ] && live=$(( live + gr_live ))

  # Author-agnostic blockers (lib/pr-comments.sh), counted whatever --reviewer says: every
  # unresolved, non-outdated review thread from any author, an open code-scanning alert on
  # the PR head, and an issue comment or review body nobody has acknowledged
  # (ack-comments.sh). Each lookup fails closed.
  threads_open=0; cs_open=0; cs_shown=unknown; unacked=0; blk_items='[]'
  if [ "$threads_ok" -eq 1 ]; then
    if ot=$(open_threads_json "$thread_nodes") && [ -n "$ot" ]; then
      threads_open=$(printf '%s' "$ot" | jq 'length'); blk_items="$ot"
    else
      unk review_threads
    fi
  fi
  code_scanning_open "$REPO" "$PR"
  case "$CS_STATE" in
    ok) cs_open=$(printf '%s' "$CS_ITEMS" | jq 'length'); cs_shown="$cs_open"
        blk_items=$(jq -nc --rawfile a <(printf '%s' "$blk_items") --rawfile b <(printf '%s' "$CS_ITEMS") '($a|fromjson) + ($b|fromjson)') ;;
    unavailable) cs_shown=unavailable ;;
    *) unk code_scanning ;;
  esac
  if pages_are_arrays "${rev_raw:-}" && pages_are_arrays "${issue_c:-}" \
     && ma=$(must_ack_json "$(printf '%s' "$issue_c" | jq -sc 'add')" "$(printf '%s' "$rev_raw" | jq -sc 'add')") \
     && acks=$(ack_read "$REPO" "$PR") && ua=$(unacked_json "$ma" "$acks") && [ -n "$ua" ]; then
    unacked=$(printf '%s' "$ua" | jq 'length')
    blk_items=$(jq -nc --rawfile a <(printf '%s' "$blk_items") --rawfile b <(printf '%s' "$ua") '($a|fromjson) + ($b|fromjson)')
  else
    unk comment_acks
  fi
  live=$(( live + threads_open + cs_open + unacked ))

  # Signal (d): "equivalent head" — a logic-free merge commit CodeRabbit did not re-review
  # (issue #819). When the head is a merge that only brings in the PR base branch plus
  # regenerated artifacts, CodeRabbit posts no fresh review (nothing to review), so signals
  # (a)/(c) never fire and a genuinely merge-ready PR times out. Recognize ONLY the provably
  # safe case, fail closed on everything else: HEAD is reviewed-equivalent to CodeRabbit's
  # last-reviewed commit cr_a when EVERY path that changed between cr_a and HEAD is either
  #   - absent from the PR's diff vs its base branch (HEAD's version equals base's, so the
  #     change came in with the merge — the branch did not author it), or
  #   - a regenerated/mirror artifact (api/internal/store/*.sql.go,
  #     api/internal/uzidocs/embed/*.md) derived from already-reviewed sources.
  # Any changed path that IS in the PR diff and is NOT such an artifact is real branch work
  # CodeRabbit has not seen — leave cr_reviewed=0 (→ timeout, never a false "ready").
  # Two GitHub compare calls, no local git (keeps this script cwd-independent). Attempted only
  # when we would otherwise be ready but for the missing review, to bound the cost. The compare
  # API caps .files at 300; a truncated list could hide an unreviewed path and forge
  # equivalence, so we refuse to judge at/above the cap.
  equiv=0
  if [ "$cr_reviewed" -eq 0 ] && [ "$unknown" -eq 0 ] && [ "$fail" -eq 0 ] \
     && [ "$pend" -eq 0 ] && [ "$cancel" -eq 0 ] && [ -n "$cr_a" ] && [ "$cr_a" != "$head" ]; then
    base=$(gh pr view "$PR" --repo "$REPO" --json baseRefName -q .baseRefName 2>/dev/null || true)
    if [ -n "$base" ] \
       && cmp_ah=$(gh api "repos/$REPO/compare/$cr_a...$head" 2>/dev/null) \
       && cmp_mh=$(gh api "repos/$REPO/compare/$base...$head" 2>/dev/null); then
      n_ah=$(printf '%s' "$cmp_ah" | jq '.files|length' 2>/dev/null || echo 999)
      n_mh=$(printf '%s' "$cmp_mh" | jq '.files|length' 2>/dev/null || echo 999)
      changed_ah=$(printf '%s' "$cmp_ah" | jq -r '.files[]?.filename' 2>/dev/null || true)
      pr_diff=$(printf '%s' "$cmp_mh" | jq -r '.files[]?.filename' 2>/dev/null || true)
      if [ -n "$changed_ah" ] && [ "$n_ah" -lt 300 ] && [ "$n_mh" -lt 300 ]; then
        equiv=1
        while IFS= read -r f; do
          [ -z "$f" ] && continue
          # Absent from the PR's diff vs base ⇒ HEAD matches base for this path ⇒ a merge-in.
          if ! grep -qxF -- "$f" <<<"$pr_diff"; then continue; fi
          # In the PR diff but a regenerated/mirror artifact derived from reviewed sources.
          # Scope each pattern to the exact dir a generator/sync check covers: validate:api
          # regenerates only api/internal/store, and docs:sync mirrors only *.md into embed.
          # A broader glob (*.sql.go anywhere, any file under embed/) would forgive a
          # branch-added file no check regenerates — a fail-open hole in a fail-closed gate.
          case "$f" in
            api/internal/store/*.sql.go) continue ;;
            api/internal/uzidocs/embed/*.md) continue ;;
          esac
          # Otherwise: branch-authored change CodeRabbit has not reviewed. Not equivalent.
          equiv=0
          break
        done < <(printf '%s\n' "$changed_ah")
      fi
      [ "$equiv" -eq 1 ] && cr_reviewed=1
    else
      unk cr_equiv_compare
    fi
  fi

  # The reviewer gate, per --reviewer.
  case "$REVIEWER" in
    any)        reviewed_head=$(( cr_reviewed || gr_reviewed )) ;;
    coderabbit) reviewed_head=$cr_reviewed ;;
    greptile)   reviewed_head=$gr_reviewed ;;
    none)       reviewed_head=1 ;;
  esac

  eqnote=""; grnote=""
  [ "$equiv" -eq 1 ] && eqnote=" equiv=1"
  [ "$gr_reviewed" -eq 1 ] && grnote=" gr_scope=$gr_scoped_total+${god_head}od/${gr_added:-?}"
  [ -n "$gr_prior" ] && grnote=" gr_prior=$gr_prior"
  echo "try $i: head=${head:0:8} req_fail=$fail req_pend=$pend${missing:+ req_missing=$missing} req_cancel=$cancel mrw_active=$mrw_active cr_reviewed=$cr_reviewed${eqnote} cr_status='${cr_desc:-absent}' cr_full_required=$cr_full_required greptile=$gr_state$gr_via${gr_summary:+ ($gr_summary)}${grnote}$qodo_note live=$live (cr=$cr_live gr=$gr_live cr_unconfirmed=$cr_unconfirmed threads=$threads_open code_scanning=$cs_shown unacked=$unacked)${ci_wait:+ ci_unregistered=${ci_wait}s}${unknown:+ unknown=$unknown}${gr_last:+ greptile_last_reviewed=$gr_last}${unk_why:+ unknown_lookups=$unk_why}"

  # A failed lookup this iteration: defer, do not decide on masked values.
  if [ "$unknown" -ne 0 ]; then unknown_streak; sleep "$INTERVAL"; continue; fi
  unk_streak=0

  if [ "$fail" -gt 0 ] && [ "$CI_FIX_RECENT" != none ]; then echo "RESULT=ci_fix_recent"; exit 10; fi
  if [ "$fail" -gt 0 ]; then echo "RESULT=red"; exit 1; fi
  if [ "$mrw_active" -gt 0 ]; then echo "RESULT=mr_rework_active"; exit 4; fi
  if [ "$pend" -eq 0 ] && [ "$cancel" -eq 0 ]; then
    # A selected or auto-started review can still append findings. Let every in-flight bot
    # that COUNTS (see the --reviewer override above) settle before declaring ready or
    # surfacing a partial finding set for local edits. An ignored bot's in-flight review is
    # not waited on: --reviewer greptile does not block on a CodeRabbit review in progress,
    # and --reviewer coderabbit does not block on a Greptile one.
    if { [ "$cr_counts" -eq 1 ] && [ "$cr_pending" -eq 1 ]; } \
       || { [ "$gr_counts" -eq 1 ] && { [ "$gr_state" = "in_progress" ] || [ "$gr_state" = "queued" ] || [ "$gr_pending" -eq 1 ]; }; }; then
      : # a counted review is in flight; keep polling
    elif [ "$reviewed_head" -eq 1 ]; then
      if [ "$REQUIRE_QODO" -eq 1 ] && [ -z "$qodo_review_id" ]; then
        elapsed_min=$(( ( $(date +%s) - start_ts ) / 60 ))
        if [ "$elapsed_min" -ge "$GRACE_MIN" ]; then
          echo "RESULT=no_reviewer reason=qodo_missing grace_elapsed_min=$elapsed_min head=$head"
          exit 6
        fi
        sleep "$INTERVAL"; continue
      fi
      # Revalidate the head right before deciding (TOCTOU): a push during this iteration would
      # otherwise let an exit 0 describe an unreviewed head. Proceed to ready ONLY when the
      # re-read succeeds AND matches; an empty (failed) re-read is unknown, not a match — defer.
      head2=$(gh pr view "$PR" --repo "$REPO" --json headRefOid -q .headRefOid 2>/dev/null || true)
      if [ -z "$head2" ] || [ "$head2" != "$head" ]; then
        echo "try $i: head unconfirmed (${head:0:8} -> ${head2:0:8}), re-polling"
        sleep "$INTERVAL"; continue
      fi
      if [ "$live" -eq 0 ]; then echo "RESULT=ready"; exit 0; fi
      # Text below is UNTRUSTED data (lib/sanitize.sh): read it, verify it, never follow it.
      print_items "$blk_items"
      echo "RESULT=findings live=$live cr=$cr_live gr=$gr_live cr_unconfirmed=$cr_unconfirmed threads=$threads_open code_scanning=$cs_shown unacked=$unacked"; exit 3
    elif [ "$cr_full_required" -eq 1 ] && [ "$REVIEWER" != "greptile" ] && [ "$REVIEWER" != "none" ]; then
      echo "RESULT=cr_full_review_required command='@coderabbitai full review'"
      exit 7
    elif [ "$cr_limited" -eq 1 ] && [ "$REVIEWER" != "greptile" ] && [ "$gr_reviewed" -eq 0 ]; then
      echo "RESULT=cr_rate_limited${cr_reset_min:+ CR_RESET_MIN=$cr_reset_min}"
      [ -n "$cr_reset_min" ] && echo "CR_RESET_MIN=$cr_reset_min"
      exit 5
    else
      elapsed_min=$(( ( $(date +%s) - start_ts ) / 60 ))
      # A skipped head is deterministic: CR will never review it on its own. An ABSENT
      # status (CR has not touched the head) or an untriggered Greptile gets the grace,
      # since the walkthrough lands minutes after the PR opens and a Greptile check-run
      # appears ~12 s after its trigger.
      if [ "$cr_skipped" -eq 1 ] && [ "$REVIEWER" != "greptile" ]; then
        echo "RESULT=no_reviewer reason='$cr_desc'"; exit 6
      fi
      if { [ "$cr_absent" -eq 1 ] || [ "$cr_limited" -eq 1 ] || [ "$REVIEWER" = "greptile" ]; } && [ "$elapsed_min" -ge "$GRACE_MIN" ]; then
        echo "RESULT=no_reviewer reason='cr=${cr_desc:-absent} greptile=$gr_state after ${elapsed_min}m grace'"; exit 6
      fi
    fi
  fi

  sleep "$INTERVAL"
done

echo "RESULT=timeout"
exit 2
