#!/usr/bin/env bash
# cr-rate-limit.sh — is CodeRabbit rate-limited on this PR, and when does the limit reset?
#
# CodeRabbit names the reset window in two places, and in neither on a bare re-trigger:
#   1. the walkthrough/status comment it edits in place: a "rate limited by coderabbit.ai"
#      block reading "Next included review available in N minute(s)" (free to read);
#   2. its reply to the exact two-word command `@coderabbitai rate limit`: either "More
#      reviews will be available in N minute(s)" or "Reviews are available now" (costs one
#      comment; `@coderabbitai ratelimits` and plain-English questions get a non-answer).
#   A `@coderabbitai review` while limited only replies "Review rate limited" with no time,
#   and its commit status on the head reads "Review rate limited" with state=success.
# Every countdown is relative to the comment's own timestamp, so this script converts it
# to an absolute reset instant and prints the REMAINING minutes as of now.
#
# Usage: cr-rate-limit.sh OWNER/REPO PR [--ask] [--query] [--wait] [--trigger-review] [--require-qodo] [--max-wait-min N] [--interval S]
#   --ask            when limited and no reset time is on the PR, post `@coderabbitai rate
#                    limit` ONCE and parse the reply (polls up to ~3 min for it).
#   --query          post that exact query even when the head status is stale/non-limited;
#                    implies --ask. Use when exact quota timing matters.
#   --wait           when limited with a known reset, poll until the reset elapses (+2 min
#                    margin) or CR's status leaves "rate limited"; then exit 0. An exact
#                    --query wait switches reviewer immediately when the reset is unknown
#                    or over 20 min away. Without --query, an unknown reset waits until
#                    --max-wait-min. Hitting that ceiling exits 2, never 0.
#   --trigger-review atomically query, wait, post `@coderabbitai review` exactly once when
#                    safe, then exec watch-pr.sh with `--reviewer coderabbit`; implies --query
#                    --wait. A per-PR lock plus a current-head marker and recent-trigger check
#                    prevent parallel/replayed invocations posting twice. An unknown or
#                    over-20-min reset exits promptly so the caller can switch reviewer.
#                    A non-zero countdown is waited out plus UZI_LANDER_CR_TRIGGER_MARGIN
#                    seconds (default 60): CodeRabbit states whole minutes. After posting, it
#                    reads CodeRabbit's reply; a "Review rate limited" refusal records nothing
#                    and restarts with a fresh exact query, up to 3 attempts in all
#                    (CR_TRIGGER_RETRY=N), then exits 1 with NEXT=switch_reviewer.
#   --require-qodo   pass the Qodo requirement to the watcher in --trigger-review mode.
#   --max-wait-min   ceiling for --wait (default 180).
#   --interval       poll seconds for --wait (default 60).
#
# Prints KEY=VALUE lines: CR_LIMITED=0|1, CR_STATUS='<description>', and when limited
# CR_RESET_MIN=<remaining minutes|unknown>, CR_RESET_AT=<UTC>, CR_RESET_SOURCE=<walkthrough|reply>.
#
# Exit codes:
#   0  not limited, OR the limit window has elapsed; with --trigger-review the review command
#      was posted (or an equivalent recent command already exists)
#   1  limited, reset known and still in the future (switch reviewer when over 20 min), or
#      --trigger-review saw 3 triggers refused as rate limited
#   2  reset unknown (switch reviewer after an exact query; plain --wait has a ceiling)
#   3  usage / gh error
# With --trigger-review, a successful trigger hands control to watch-pr.sh and the final exit
# code is its readiness/finding contract (including GitHub quota exit 12); quota-phase failures retain the meanings above.
# GitHub quota handback (all modes): exit 12, RESULT=gh_rate_limited,
# GH_RATE_LIMIT_RESOURCE/RESET/RESET_AT and GH_RETRY_AT (reset + 5s).
# Re-arm after GH_RETRY_AT; this is never readiness or unknown-streak exhaustion.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/cr-signal.sh
. "$HERE/lib/cr-signal.sh"
# shellcheck source=lib/gh-ratelimit.sh
. "$HERE/lib/gh-ratelimit.sh"
WATCH_PR_SCRIPT="${UZI_LANDER_WATCH_PR_SCRIPT:-$HERE/watch-pr.sh}"
# shellcheck source=lib/state.sh
. "$HERE/lib/state.sh"

ORIG_ARGS=("$@")
# Seconds added to a non-zero countdown before triggering (CodeRabbit rounds to minutes).
TRIGGER_MARGIN="${UZI_LANDER_CR_TRIGGER_MARGIN:-60}"
# How long to wait for CodeRabbit's reply to a posted review trigger, and how many times a
# trigger it refused as "Review rate limited" is re-queried and retried.
TRIGGER_REPLY_POLLS="${UZI_LANDER_CR_TRIGGER_REPLY_POLLS:-8}"   # x 15 s
TRIGGER_RETRIES_MAX=3
TRIGGER_ATTEMPT="${UZI_LANDER_CR_TRIGGER_ATTEMPT:-1}"
REPO=""; PR=""; ASK=0; QUERY=0; WAIT=0; TRIGGER_REVIEW=0; REQUIRE_QODO=0; MAX_WAIT=180; INTERVAL=60
while [ $# -gt 0 ]; do
  case "$1" in
    --ask) ASK=1; shift;;
    --query) QUERY=1; ASK=1; shift;;
    --wait) WAIT=1; shift;;
    --trigger-review) TRIGGER_REVIEW=1; QUERY=1; ASK=1; WAIT=1; shift;;
    --require-qodo) REQUIRE_QODO=1; shift;;
    --max-wait-min) MAX_WAIT="${2:?}"; shift 2;;
    --interval) INTERVAL="${2:?}"; shift 2;;
    -h|--help) sed -n '2,36p' "$0"; exit 3;;
    -*) echo "unknown flag: $1" >&2; exit 3;;
    *) if [ -z "$REPO" ]; then REPO="$1"; elif [ -z "$PR" ]; then PR="$1"; else echo "unexpected arg: $1" >&2; exit 3; fi; shift;;
  esac
done
[ -n "$REPO" ] && [ -n "$PR" ] || { echo "usage: cr-rate-limit.sh OWNER/REPO PR [--ask] [--query] [--wait] [--trigger-review] [--require-qodo] [--max-wait-min N] [--interval S]" >&2; exit 3; }

WATCH_ARGS=(--reviewer coderabbit)
if [ "$REQUIRE_QODO" -eq 1 ]; then
  [ "$TRIGGER_REVIEW" -eq 1 ] || { echo '--require-qodo requires --trigger-review' >&2; exit 3; }
  WATCH_ARGS+=(--require-qodo)
fi

# ISO-8601 (GitHub's "2026-09-17T05:57:46Z") -> epoch seconds, via jq so it is portable
# across BSD and GNU date. Fractional seconds are stripped first.
iso2epoch() { jq -rn --arg t "$1" '$t|sub("\\.[0-9]+";"")|fromdateiso8601' 2>/dev/null; }

# CodeRabbit's description on the PR head (status or check-run, lib/cr-signal.sh) ("Review rate limited", "Review in
# progress", "Review skipped: …", or empty when CR never touched the head).
cr_status() {
  local head
  head=$(gh pr view "$PR" --repo "$REPO" --json headRefOid -q .headRefOid 2>/dev/null) || return 1
  cr_head_desc "$REPO" "$head"
}

# Find the newest reset statement on the PR. Prints "<epoch-of-reset>\t<source>" or nothing.
# Reads the issue comments once; considers (1) the rate-limited block in the comment CR
# edits in place (base = its updated_at) and (2) the newest bot reply carrying a countdown
# or "Reviews are available now" (base = its created_at). The later base wins.
reset_from_pr() {
  local comments best_ts="" best_base="" best_src="" best_n="" b n ts base
  comments=$(gh api --paginate "repos/$REPO/issues/$PR/comments" 2>/dev/null | jq -s 'add // []') || return 1
  printf '%s' "$comments" | jq -e 'type=="array"' >/dev/null 2>&1 || return 1
  # (1) walkthrough / status comment with the rate-limited block.
  b=$(printf '%s' "$comments" | jq -r '[.[]|select(.user.login=="coderabbitai[bot]" and (.body|contains("rate limited by coderabbit.ai")))]|last|select(.!=null)|"\(.updated_at)\t\(.body)"' 2>/dev/null)
  if [ -n "$b" ]; then
    ts=$(printf '%s' "$b" | head -1 | cut -f1)
    n=$(printf '%s' "$b" | awk '/auto-generated comment: rate limited by coderabbit.ai/{f=1} f{print} /end of auto-generated comment: rate limited/{f=0}' \
        | grep -oE 'available in [0-9]+ minutes?' | tail -1 | grep -oE '[0-9]+' || true)
    if [ -n "$n" ] && [ -n "$ts" ] && base=$(iso2epoch "$ts") && [ -n "$base" ]; then
      best_base=$base; best_ts=$(( base + n*60 )); best_src="walkthrough"; best_n=$n
    fi
  fi
  # (2) the newest `rate limit` reply. The statement with the LATER base timestamp wins
  # (its countdown or immediate availability is the fresher figure), not the later reset.
  b=$(printf '%s' "$comments" | jq -r '[.[]|select(.user.login=="coderabbitai[bot]" and
    ((.body // "")|test("More reviews will be available in [0-9]+ minutes?|Reviews are available now")))]
    |last|select(.!=null)|"\(.created_at)\t\(.body)"' 2>/dev/null)
  if [ -n "$b" ]; then
    ts=$(printf '%s' "$b" | head -1 | cut -f1)
    # No-pipeline match test: `printf … | grep -qF` can return 141 (SIGPIPE) under
    # `set -o pipefail` — grep -q closes the pipe on a match before printf finishes writing,
    # so a real "Reviews are available now" reply reads as no-match (observed on #1504,
    # flaky by body size). `case` against the captured body has no pipe and no such race.
    case "$b" in
      *"Reviews are available now"*) n=0 ;;
      *) n=$(printf '%s' "$b" | grep -oE 'More reviews will be available in [0-9]+ minutes?' | tail -1 | grep -oE '[0-9]+' || true) ;;
    esac
    if [ -n "$n" ] && [ -n "$ts" ] && base=$(iso2epoch "$ts") && [ -n "$base" ]; then
      if [ -z "$best_base" ] || [ "$base" -ge "$best_base" ]; then
        best_base=$base; best_ts=$(( base + n*60 )); best_src="reply"; best_n=$n
      fi
    fi
  fi
  [ -n "$best_ts" ] && printf '%s\t%s\t%s\n' "$best_ts" "$best_src" "$best_n"
  return 0
}

# Exact query mode ignores a later-edited walkthrough: only a qualifying bot reply after
# this invocation's command can answer it. Prints "<epoch-of-reset>\treply" or nothing.
reset_from_reply_after() {
  local asked_at=$1 comments b n ts base
  comments=$(gh api --paginate "repos/$REPO/issues/$PR/comments" 2>/dev/null | jq -s 'add // []') || return 1
  printf '%s' "$comments" | jq -e 'type=="array"' >/dev/null 2>&1 || return 1
  b=$(printf '%s' "$comments" | jq -r --arg a "$asked_at" \
    '[.[]|select(.user.login=="coderabbitai[bot]" and .created_at>$a
                 and ((.body // "")|test("More reviews will be available in [0-9]+ minutes?|Reviews are available now")))]
     |last|select(.!=null)|"\(.created_at)\t\(.body)"' 2>/dev/null)
  [ -n "$b" ] || return 0
  ts=$(printf '%s' "$b" | head -1 | cut -f1)
  # No-pipeline match test: see reset_from_pr — `printf … | grep -qF` can return 141 (SIGPIPE)
  # under pipefail and misread a real "available now" reply as no-match.
  case "$b" in
    *"Reviews are available now"*) n=0 ;;
    *) n=$(printf '%s' "$b" | grep -oE 'More reviews will be available in [0-9]+ minutes?' | tail -1 | grep -oE '[0-9]+' || true) ;;
  esac
  if [ -n "$n" ] && [ -n "$ts" ] && base=$(iso2epoch "$ts") && [ -n "$base" ]; then
    printf '%s\treply\t%s\n' "$(( base + n*60 ))" "$n"
  fi
  return 0
}

report() {  # $1 = reset epoch or "", $2 = source
  local now rem
  now=$(date +%s)
  if [ -n "$1" ]; then
    rem=$(( ( $1 - now + 59 ) / 60 )); [ "$rem" -lt 0 ] && rem=0
    echo "CR_RESET_MIN=$rem"
    echo "CR_RESET_AT=$(jq -rn --argjson e "$1" '$e|todate')"
    echo "CR_RESET_SOURCE=$2"
  else
    echo "CR_RESET_MIN=unknown"
  fi
}

# Post the review trigger inside the same process that proved quota is available. The lock
# closes the concurrent-invocation window; the successful comment read fails closed and a
# recent exact trigger makes callback replay idempotent. Run in a subshell so its trap cannot
# replace the quota-query lock's cleanup trap.
trigger_review_once() (
  local sd lock marker age comments recent head marked posted_at reply reason
  sd=$(state_dir) || exit 3
  lock="$sd/locks/cr-review-${REPO//\//_}-$PR"
  marker="$sd/locks/cr-review-last-${REPO//\//_}-$PR"
  if ! atomic_mkdir "$lock" 2>/dev/null; then
    age=$(( $(date +%s) - $(stat -c %Y "$lock" 2>/dev/null || stat -f %m "$lock" 2>/dev/null || date +%s) ))
    if [ "$age" -gt 600 ]; then rm -rf "$lock"; atomic_mkdir "$lock" 2>/dev/null || { echo "review-trigger lock busy" >&2; exit 3; }
    else echo "REVIEW_TRIGGER_LOCK_HELD=1 (another invocation is posting the review trigger)"; exit 3; fi
  fi
  trap 'rm -rf "$lock"' EXIT
  head=$(gh pr view "$PR" --repo "$REPO" --json headRefOid -q .headRefOid 2>/dev/null) \
    || { gh_rate_limit_stop; echo "cannot resolve the PR head; not posting a review trigger" >&2; exit 3; }
  marked=""; [ -f "$marker" ] && marked=$(cat "$marker" 2>/dev/null || true)
  if [ "$marked" = "$head" ]; then
    echo "CR_REVIEW_TRIGGER=already_current_head"
    exit 0
  fi
  comments=$(gh api --paginate "repos/$REPO/issues/$PR/comments" 2>/dev/null | jq -s 'add // []' 2>/dev/null || true)
  printf '%s' "$comments" | jq -e 'type=="array"' >/dev/null 2>&1 || { gh_rate_limit_stop; echo "cannot read the PR comments; not posting a review trigger" >&2; exit 3; }
  recent=$(printf '%s' "$comments" | jq -r --arg asked "${asked_at:-}" '
    [.[]|select(((.user.login // "")|test("\\[bot\\]$")|not)
      and ((.body // "")|gsub("^\\s+|\\s+$";"")=="@coderabbitai review")
      and ($asked=="" or .created_at>=$asked))]|last|.created_at // ""' 2>/dev/null) \
    || { echo "cannot parse the PR comments; not posting a review trigger" >&2; exit 3; }
  if [ -n "$recent" ]; then
    printf '%s\n' "$head" > "$marker" || { echo "cannot record the review-trigger head" >&2; exit 3; }
    echo "CR_REVIEW_TRIGGER=already_recent"
    exit 0
  fi
  posted_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  gh pr comment "$PR" --repo "$REPO" --body '@coderabbitai review' >/dev/null 2>&1 \
    || { gh_rate_limit_stop; echo "could not post the CodeRabbit review trigger" >&2; exit 3; }
  # Read CodeRabbit's answer before recording the head: a refused trigger must stay
  # retryable, or the marker would make every later attempt report already_current_head.
  # A reply carries "review command invocation"; a refusal says "Action not completed".
  # No reply within the window is treated as accepted (CodeRabbit may start silently).
  reply=""
  for _ in $(seq 1 "$TRIGGER_REPLY_POLLS"); do
    sleep 15
    comments=$(gh api --paginate "repos/$REPO/issues/$PR/comments" 2>/dev/null | jq -s 'add // []' 2>/dev/null || true)
    printf '%s' "$comments" | jq -e 'type=="array"' >/dev/null 2>&1 || gh_rate_limit_stop
    reply=$(printf '%s' "$comments" | jq -r --arg t "$posted_at" '
      [.[]|select(.user.login=="coderabbitai[bot]" and .created_at>=$t
                  and ((.body // "")|contains("review command invocation")))]|last|.body // ""' 2>/dev/null || true)
    [ -n "$reply" ] && break
  done
  case "$reply" in
    *"Action not completed"*"Review rate limited"*)
      echo "CR_REVIEW_TRIGGER=refused_rate_limited"
      exit 4 ;;
    *"Action not completed"*)
      reason=$(printf '%s' "$reply" | sed -n '/Action not completed/{n;n;p;}' | head -1 | tr -cd '[:alnum:] .,:-' | cut -c1-80)
      printf '%s\n' "$head" > "$marker" || { echo "cannot record the review-trigger head" >&2; exit 3; }
      echo "CR_REVIEW_TRIGGER=refused (${reason:-unknown reason})"
      exit 0 ;;
  esac
  printf '%s\n' "$head" > "$marker" || { echo "review trigger posted but its head marker could not be recorded" >&2; exit 3; }
  echo "CR_REVIEW_TRIGGER=posted"
)

exit_safe() {
  if [ "$TRIGGER_REVIEW" -eq 1 ]; then
    local trc=0
    trigger_review_once || trc=$?
    if [ "$trc" -eq 4 ]; then
      # CodeRabbit refused: the quota had not actually reset. Start over with a fresh exact
      # query (a new countdown, a new wait), bounded so a stuck quota cannot loop forever.
      if [ -n "${ask_lock:-}" ]; then rm -rf "$ask_lock"; ask_lock=""; trap - EXIT; fi
      if [ "$TRIGGER_ATTEMPT" -ge "$TRIGGER_RETRIES_MAX" ]; then
        echo "NEXT=switch_reviewer (CodeRabbit refused $TRIGGER_ATTEMPT review triggers as rate limited)"
        exit 1
      fi
      echo "CR_TRIGGER_RETRY=$(( TRIGGER_ATTEMPT + 1 ))"
      UZI_LANDER_CR_TRIGGER_ATTEMPT=$(( TRIGGER_ATTEMPT + 1 )) exec bash "$0" "${ORIG_ARGS[@]}"
    fi
    [ "$trc" -ne 12 ] || exit 12
    [ "$trc" -eq 0 ] || exit 3
    echo "NEXT=watch_pr:coderabbit"
    # exec does not run this shell's EXIT trap. Drop the quota-query lock explicitly before
    # replacing the process with watch-pr, or every successful atomic handoff leaves a live
    # lock behind and the next invocation reads as an ask already in flight.
    if [ -n "${ask_lock:-}" ]; then rm -rf "$ask_lock"; ask_lock=""; trap - EXIT; fi
    exec "$WATCH_PR_SCRIPT" "$REPO" "$PR" 60 60 "${WATCH_ARGS[@]}"
  fi
  exit 0
}

status=$(cr_status) || { gh_rate_limit_stop; echo "gh error resolving PR $PR on $REPO" >&2; exit 3; }
echo "CR_STATUS='${status:-absent}'"
status_limited=0
case "$status" in *"rate limited"*) status_limited=1;; esac
if [ "$status_limited" -eq 0 ] && [ "$QUERY" -eq 0 ]; then echo "CR_LIMITED=0"; exit 0; fi

row=$(reset_from_pr) || { gh_rate_limit_stop; echo "gh error reading PR comments" >&2; exit 3; }
reset_ts=$(printf '%s' "$row" | cut -f1); src=$(printf '%s' "$row" | cut -f2); countdown=$(printf '%s' "$row" | cut -f3)
# --query asks for an exact live answer. Never let an inferred walkthrough timestamp satisfy it.
if [ "$QUERY" -eq 1 ]; then reset_ts=""; src=""; countdown=""; fi

if { [ "$QUERY" -eq 1 ] || [ -z "$reset_ts" ]; } && [ "$ASK" -eq 1 ]; then
  # In-flight guard, FAIL CLOSED and serialised: the post happens only under a per-PR lock
  # (mkdir in the shared state dir, 10-min TTL) so two invocations cannot both post, and
  # only after a SUCCESSFUL read of the comments proves no unanswered `@coderabbitai rate
  # limit` from the last 10 minutes exists (an unreadable listing means do not post).
  SD=$(state_dir) || exit 3
  ask_lock="$SD/locks/cr-ask-${REPO//\//_}-$PR"
  if ! atomic_mkdir "$ask_lock" 2>/dev/null; then
    lage=$(( $(date +%s) - $(stat -c %Y "$ask_lock" 2>/dev/null || stat -f %m "$ask_lock" 2>/dev/null || date +%s) ))
    if [ "$lage" -gt 600 ]; then rm -rf "$ask_lock"; atomic_mkdir "$ask_lock" 2>/dev/null || { echo "ask lock busy" >&2; exit 3; }
    else echo "ASK_LOCK_HELD=1 (another invocation is asking; re-run without --ask in a minute)"; exit 2; fi
  fi
  trap 'rm -rf "$ask_lock"' EXIT
  comments_now=$(gh api --paginate "repos/$REPO/issues/$PR/comments" 2>/dev/null | jq -s 'add // []' 2>/dev/null || true)
  printf '%s' "$comments_now" | jq -e 'type=="array"' >/dev/null 2>&1 || { gh_rate_limit_stop; echo "cannot read the PR comments; not posting a rate-limit query" >&2; exit 3; }
  pending_ask=$(printf '%s' "$comments_now" | jq -r '
    ([.[]|select(((.user.login|test("\\[bot\\]$"))|not) and ((.body|gsub("^\\s+|\\s+$";""))=="@coderabbitai rate limit"))]|last) as $a
    | if $a==null then "" else
        ([.[]|select(.user.login=="coderabbitai[bot]" and
          (.body|test("More reviews will be available|Reviews are available now")) and
          .created_at > $a.created_at)]|length) as $replied
        | if $replied>0 then "" else $a.created_at end end' 2>/dev/null) || { echo "cannot parse the PR comments; not posting" >&2; exit 3; }
  if [ -n "$pending_ask" ] && [ $(( $(date +%s) - $(iso2epoch "$pending_ask") )) -lt 600 ]; then
    asked_at="$pending_ask"; echo "ASK_IN_FLIGHT_SINCE=$asked_at (not posting again)"
  else
    asked_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    gh pr comment "$PR" --repo "$REPO" --body '@coderabbitai rate limit' >/dev/null 2>&1 || { gh_rate_limit_stop; echo "could not post the rate-limit query" >&2; exit 3; }
    echo "ASKED_AT=$asked_at"
  fi
  for _ in $(seq 1 12); do
    sleep 15
    row=$(reset_from_reply_after "$asked_at") || { gh_rate_limit_stop; continue; }
    if [ -n "$row" ]; then
      reset_ts=$(printf '%s' "$row" | cut -f1)
      src=$(printf '%s' "$row" | cut -f2)
      countdown=$(printf '%s' "$row" | cut -f3)
      break
    fi
  done
fi

# CodeRabbit states whole minutes, so "in 9 minutes" can mean up to a minute more: a review
# posted at the stated instant was refused "Review rate limited" (PR #2066, 2026-10-02). The
# trigger waits for gate_ts, the stated reset plus a margin; a zero countdown ("Reviews are
# available now") needs none. CR_RESET_MIN/CR_RESET_AT keep reporting CodeRabbit's own figure.
gate_ts="$reset_ts"
if [ -n "$reset_ts" ] && [ "${countdown:-0}" -gt 0 ] 2>/dev/null; then gate_ts=$(( reset_ts + TRIGGER_MARGIN )); fi

if [ -n "$reset_ts" ]; then
  status_limited=0
  [ "$reset_ts" -gt "$(date +%s)" ] && status_limited=1
fi
echo "CR_LIMITED=$status_limited"
report "$reset_ts" "${src:-}"

# An authoritative zero-minute reply is safe NOW. Do not sleep for one polling interval
# before triggering, which recreates the callback-latency gap this atomic mode removes.
if [ -n "$gate_ts" ] && [ "$gate_ts" -le "$(date +%s)" ]; then
  echo "CR_RESET_ELAPSED=1"
  exit_safe
fi

if [ "$WAIT" -eq 0 ]; then
  [ -z "$reset_ts" ] && exit 2
  exit 1
fi

# An exact query has already spent its ask window trying to obtain an authoritative
# countdown. Without one, or when it is outside the 20-minute CR review lane, waiting
# to the generic ceiling cannot change the reviewer decision.
if [ "$QUERY" -eq 1 ]; then
  if [ -z "$reset_ts" ]; then
    echo "NEXT=switch_reviewer (CodeRabbit reset unknown after quota query)"
    exit 2
  fi
  reset_min=$(( (reset_ts - $(date +%s) + 59) / 60 ))
  if [ "$reset_min" -gt 20 ]; then
    echo "NEXT=switch_reviewer (CodeRabbit reset $reset_min min away)"
    exit 1
  fi
fi

# --wait: poll until the reset (+2 min) elapses, CR's status changes, or the ceiling hits.
deadline=$(( $(date +%s) + MAX_WAIT*60 ))
[ -n "$reset_ts" ] && [ $(( reset_ts + 120 )) -lt "$deadline" ] && deadline=$(( reset_ts + 120 ))
reset_label=unknown
[ -n "$reset_ts" ] && reset_label=$(jq -rn --argjson e "$reset_ts" '$e|todate')
while [ "$(date +%s)" -lt "$deadline" ]; do
  sleep "$INTERVAL"
  if [ "$QUERY" -eq 1 ]; then
    now=$(date +%s)
    if [ -n "$gate_ts" ] && [ "$now" -ge "$gate_ts" ]; then echo "CR_RESET_ELAPSED=1"; exit_safe; fi
    echo "$(date +%H:%M:%S) waiting on exact quota reset at $reset_label"
    continue
  fi
  s=$(cr_status) || { gh_rate_limit_stop; continue; }
  case "$s" in
    *"rate limited"*) echo "$(date +%H:%M:%S) still limited; reset at $reset_label" ;;
    *) echo "CR_STATUS='${s:-absent}'"; echo "CR_RESUMED=1"; exit 0 ;;
  esac
done
# The wait ended: only a reset that has actually passed is "elapsed". Hitting the ceiling
# with the reset still ahead (or unknown) is NOT permission to trigger a review.
now=$(date +%s)
if [ -n "$gate_ts" ] && [ "$now" -ge "$gate_ts" ]; then echo "CR_RESET_ELAPSED=1"; exit_safe; fi
if [ -n "$reset_ts" ]; then echo "CR_WAIT_CEILING=1 (reset still $(( (reset_ts - now + 59) / 60 )) min ahead; re-run --wait)"; exit 1; fi
echo "CR_WAIT_CEILING=1 (reset unknown; re-run with --ask)"; exit 2
