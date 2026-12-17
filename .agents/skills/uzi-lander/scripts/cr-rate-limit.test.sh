#!/usr/bin/env bash
# Hermetic regressions for cr-rate-limit.sh: exact quota queries and reset formatting.
set -eu

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/cr-rate-limit.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

# Resolve the real stat before the stubs shadow it: it is /usr/bin/stat on macOS but
# /bin/stat on some Linux images (the uzi worker), where a hard-coded path made the stub
# fail and the script fall through to the fake BSD output ("File: unbound variable").
REAL_STAT=$(command -v stat) || { echo "BROKEN: no stat on PATH" >&2; exit 2; }
REAL_DATE=$(command -v date) || { echo "BROKEN: no date on PATH" >&2; exit 2; }
export REAL_STAT REAL_DATE
mkdir -p "$WORK/bin" "$WORK/state"
export TEST_CLOCK="$WORK/clock"
"$REAL_DATE" +%s > "$TEST_CLOCK"
cat > "$WORK/bin/date" <<'STUB'
#!/usr/bin/env bash
set -eu
# Only the clock reads used by cr-rate-limit.sh are virtual; preserve other date forms.
if [ "$#" -eq 1 ] && [ "$1" = '+%s' ]; then
  cat "$TEST_CLOCK"
  exit 0
fi
if [ "$#" -eq 2 ] && [ "$1" = -u ] && [ "$2" = '+%Y-%m-%dT%H:%M:%SZ' ]; then
  jq -nr --argjson e "$(cat "$TEST_CLOCK")" '$e|todate'
  exit 0
fi
if [ "$#" -eq 1 ] && [ "$1" = '+%H:%M:%S' ]; then
  jq -nr --argjson e "$(cat "$TEST_CLOCK")" '$e|strftime("%H:%M:%S")'
  exit 0
fi
exec "$REAL_DATE" "$@"
STUB
cat > "$WORK/bin/sleep" <<'STUB'
#!/usr/bin/env bash
set -eu
# Advance only the future-reset exact-query wait; other scenarios keep a no-op sleep.
if [ "${EXACT_WAIT_CLOCK_STEP:-0}" -gt 0 ]; then
  now=$(cat "$TEST_CLOCK")
  printf '%s\n' "$((now + EXACT_WAIT_CLOCK_STEP))" > "$TEST_CLOCK"
fi
exit 0
STUB
cat > "$WORK/bin/stat" <<'STUB'
#!/usr/bin/env bash
set -eu
# Model GNU stat: `-c %Y` returns a numeric mtime, while BSD-first `-f %m` succeeds
# with filesystem text and is therefore not a portable feature probe.
if [ "${1:-}" = -c ]; then
  last="${!#}"
  if [ "$(uname -s)" = Darwin ]; then "$REAL_STAT" -f %m "$last"; else "$REAL_STAT" -c %Y "$last"; fi
  exit 0
fi
if [ "${1:-}" = -f ]; then
  echo '  File: "%m"'
  echo '    ID: deadbeef Namelen: 255 Type: ext2/ext3'
  exit 0
fi
exec "$REAL_STAT" "$@"
STUB
cat > "$WORK/bin/gh" <<'STUB'
#!/usr/bin/env bash
set -eu

advance_clock() {
  now=$(cat "$TEST_CLOCK")
  printf '%s\n' "$((now + $1))" > "$TEST_CLOCK"
}

if [ "${1:-}" = pr ] && [ "${2:-}" = view ]; then
  echo "${HEAD_OID:-deadbeef}"
  exit 0
fi
if [ "${1:-}" = pr ] && [ "${2:-}" = comment ]; then
  body=""
  while [ $# -gt 0 ]; do
    [ "$1" = --body ] && { body="${2:-}"; break; }
    shift
  done
  printf '%s\n' "$body" >> "$POSTED"
  [ -n "${POSTED_AT:-}" ] && printf '%s %s\n' "$(cat "$TEST_CLOCK")" "$body" >> "$POSTED_AT"
  if [ "$body" = '@coderabbitai review' ]; then
    review_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    jq --arg t "$review_at" '. + [{user:{login:"tester"},body:"@coderabbitai review",created_at:$t,updated_at:$t}]' \
      "$COMMENTS" > "$COMMENTS.next"
    mv "$COMMENTS.next" "$COMMENTS"
    # REFUSALS_LEFT (a file holding a count) makes CodeRabbit answer the trigger with its
    # "Review rate limited" refusal that many times, as it did on PR #2066.
    if [ -n "${REFUSALS_LEFT:-}" ] && [ "$(cat "$REFUSALS_LEFT")" -gt 0 ]; then
      echo $(( $(cat "$REFUSALS_LEFT") - 1 )) > "$REFUSALS_LEFT"
      refusal='<!-- This is an auto-generated reply by CodeRabbit -->
<!-- CodeRabbit review command invocation: v2:abc -->
<details>
<summary>⚠️ Action not completed</summary>

Review rate limited.

> Note: CodeRabbit is an incremental review system and does not re-review already reviewed commits. This command is applicable only when automatic reviews are paused.

</details>'
      jq --arg t "$review_at" --arg b "$refusal" '. + [{user:{login:"coderabbitai[bot]"},body:$b,created_at:$t,updated_at:$t}]' \
        "$COMMENTS" > "$COMMENTS.next"
      mv "$COMMENTS.next" "$COMMENTS"
    fi
    exit 0
  fi
  asked=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  if [ "${NO_CR_REPLY:-0}" = 1 ]; then
    jq -n --arg a "$asked" '[{user:{login:"tester"},body:"@coderabbitai rate limit",created_at:$a,updated_at:$a}]' > "$COMMENTS"
    exit 0
  fi
  if [ "${SINGULAR_MINUTE:-0}" = 1 ]; then
    advance_clock 1
    replied=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    reply='<!-- This is an auto-generated reply by CodeRabbit -->
Your [plan](https://docs.coderabbit.ai/management/plans#fair-usage-limits-policy) includes PR reviews subject to [rate limits](https://docs.coderabbit.ai/management/plans#rate-limits). More reviews will be available in 1 minute.'
  elif [ "${AVAILABLE_NOW:-0}" = 1 ]; then
    advance_clock 1
    replied=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    reply='<!-- This is an auto-generated reply by CodeRabbit -->
Your [plan](https://docs.coderabbit.ai/management/plans#fair-usage-limits-policy) includes PR reviews subject to [rate limits](https://docs.coderabbit.ai/management/plans#rate-limits). Reviews are available now.'
  else
    advance_clock 1
    replied=$(date -u +%Y-%m-%dT%H:%M:%SZ)
    reply="More reviews will be available in ${RESET_MIN:-12} minutes"
  fi
  # A large body AFTER the match phrase forces the `printf … | grep -qF` SIGPIPE the fix
  # removed: grep -q matches near the top and closes the pipe before printf finishes writing
  # the (>64 KiB pipe-buffer) tail, so under pipefail the old match test returned 141 (false).
  # The big body is fed to jq via --rawfile, NOT --arg: a 500 KB value passed as one argv
  # element exceeds Linux MAX_ARG_STRLEN (~128 KiB) and execve(jq) fails there (it passed only
  # on macOS). The file still yields a >pipe-buffer body, so it exercises the same SIGPIPE.
  if [ "${BIG_BODY:-0}" = 1 ]; then
    { printf '%s\n' "$reply"; head -c 500000 </dev/zero | tr '\0' x; } > "$COMMENTS.big"
    jq -n --arg a "$asked" --arg r "$replied" --rawfile reply "$COMMENTS.big" '[
      {user:{login:"tester"},body:"@coderabbitai rate limit",created_at:$a,updated_at:$a},
      {user:{login:"coderabbitai[bot]"},body:$reply,created_at:$r,updated_at:$r}
    ]' > "$COMMENTS"
  else
    jq -n --arg a "$asked" --arg r "$replied" --arg reply "$reply" '[
      {user:{login:"tester"},body:"@coderabbitai rate limit",created_at:$a,updated_at:$a},
      {user:{login:"coderabbitai[bot]"},body:$reply,created_at:$r,updated_at:$r}
    ]' > "$COMMENTS"
  fi
  if [ "${LATER_WALKTHROUGH:-0}" = 1 ]; then
    later=$(jq -nr --argjson e "$(cat "$TEST_CLOCK")" '$e+4|todate')
    jq --arg t "$later" '. + [{
      user:{login:"coderabbitai[bot]"},
      body:"<!-- auto-generated comment: rate limited by coderabbit.ai -->\nNext included review available in 60 minutes\n<!-- end of auto-generated comment: rate limited -->",
      created_at:$t,
      updated_at:$t
    }]' "$COMMENTS" > "$COMMENTS.next"
    mv "$COMMENTS.next" "$COMMENTS"
  fi
  exit 0
fi
if [ "${1:-}" = api ]; then
  case "$*" in
    *'/issues/'*'/comments'*) cat "$COMMENTS"; exit 0 ;;
    *'/commits/'*'/check-runs'*) echo '{"check_runs":[]}'; exit 0 ;;
    *'/commits/'*'/status'*)
      # lib/cr-signal.sh reads the raw status JSON.
      st() { jq -nc --arg d "$1" '{statuses:[{context:"CodeRabbit",description:$d,updated_at:"2026-01-01T00:00:00Z"}]}'; }
      if [ "$MODE" = query ]; then
        st 'Review completed'
      elif [ "$MODE" = available ]; then
        st 'Review rate limited'
      else
        n=0; [ -f "$STATUS_COUNT" ] && n=$(cat "$STATUS_COUNT")
        n=$((n + 1)); echo "$n" > "$STATUS_COUNT"
        # --interval 0 uses a no-op sleep, so move the bounded wait clock on polls.
        if [ "$MODE" = wait ]; then advance_clock 15; fi
        if [ "$n" -le 2 ]; then st 'Review rate limited'; else st 'Review completed'; fi
      fi
      exit 0 ;;
  esac
fi
echo "unexpected gh call: $*" >&2
exit 1
STUB
chmod +x "$WORK/bin/date" "$WORK/bin/gh" "$WORK/bin/sleep" "$WORK/bin/stat"
cat > "$WORK/bin/watch-pr-stub" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$WATCHED"
echo "WATCH_RESULT=${WATCH_RESULT:-ready}"
exit "${WATCH_EXIT:-0}"
STUB
chmod +x "$WORK/bin/watch-pr-stub"

export PATH="$WORK/bin:$PATH"
export UZI_LANDER_STATE_DIR="$WORK/state"
export COMMENTS="$WORK/comments.json"
export POSTED="$WORK/posted"
export STATUS_COUNT="$WORK/status-count"
export WATCHED="$WORK/watched"
export UZI_LANDER_WATCH_PR_SCRIPT="$WORK/bin/watch-pr-stub"

# A stale success status and later-edited walkthrough must not suppress or override the exact reply.
MODE="query"; LATER_WALKTHROUGH=1; export MODE LATER_WALKTHROUGH
printf '[]\n' > "$COMMENTS"
set +e
bash "$SCRIPT" test/repo 42 --query > "$WORK/query.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 1 ] || fail "exact query returned rc=$rc, want 1: $(cat "$WORK/query.out")"
[ "$(cat "$POSTED")" = '@coderabbitai rate limit' ] || fail "exact query was not posted once"
grep -q '^CR_LIMITED=1$' "$WORK/query.out" || fail "fresh quota reply did not override stale success status"
grep -q '^CR_RESET_SOURCE=reply$' "$WORK/query.out" || fail "fresh reply was not authoritative"

# Exact-query waits cannot infer a reset when CR never answers. The fake clock advances
# through the ask window and a would-be wait interval, so the old ceiling loop terminates
# quickly and fails this assertion instead of hanging the test.
MODE="query"; NO_CR_REPLY=1; EXACT_WAIT_CLOCK_STEP=70; export MODE NO_CR_REPLY EXACT_WAIT_CLOCK_STEP
for mode in trigger query-wait; do
  printf '[]\n' > "$COMMENTS"
  rm -f "$POSTED" "$WATCHED"
  set +e
  if [ "$mode" = trigger ]; then
    bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/$mode.out" 2>&1
  else
    bash "$SCRIPT" test/repo 42 --query --wait --interval 0 --max-wait-min 1 > "$WORK/$mode.out" 2>&1
  fi
  rc=$?
  set -e
  [ "$rc" -eq 2 ] || fail "$mode no-reply rc=$rc, want 2: $(cat "$WORK/$mode.out")"
  grep -q '^CR_RESET_MIN=unknown$' "$WORK/$mode.out" || fail "$mode lost unknown-reset header: $(cat "$WORK/$mode.out")"
  grep -q '^NEXT=switch_reviewer' "$WORK/$mode.out" || fail "$mode did not switch reviewer: $(cat "$WORK/$mode.out")"
  if grep -q 'waiting on exact quota reset\|^CR_WAIT_CEILING=' "$WORK/$mode.out"; then
    fail "$mode entered the ceiling wait with no exact reset: $(cat "$WORK/$mode.out")"
  fi
  [ "$(cat "$POSTED")" = '@coderabbitai rate limit' ] || fail "$mode posted an unexpected comment: $(cat "$POSTED")"
  [ ! -e "$WATCHED" ] || fail "$mode entered watch-pr without an authoritative reset"
done
unset NO_CR_REPLY EXACT_WAIT_CLOCK_STEP

# A wait progress line must print one RFC3339 value, never RFC3339+epoch concatenation.
MODE="wait"; export MODE
rm -f "$STATUS_COUNT"
now=$(date -u +%Y-%m-%dT%H:%M:%SZ)
jq -n --arg t "$now" '[{
  user:{login:"coderabbitai[bot]"},
  body:"<!-- auto-generated comment: rate limited by coderabbit.ai -->\nNext included review available in 1 minutes\n<!-- end of auto-generated comment: rate limited -->",
  created_at:$t,
  updated_at:$t
}]' > "$COMMENTS"
bash "$SCRIPT" test/repo 42 --wait --interval 0 --max-wait-min 2 > "$WORK/wait.out" 2>&1
grep -Eq 'still limited; reset at [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:]+Z$' "$WORK/wait.out" \
  || fail "wait progress did not end in one RFC3339 timestamp: $(cat "$WORK/wait.out")"
if grep -Eq 'reset at .*Z[0-9]+' "$WORK/wait.out"; then
  fail "wait progress concatenated the epoch onto RFC3339: $(cat "$WORK/wait.out")"
fi

# In exact-query mode a stale Review completed status must not end the wait early.
MODE="query"; RESET_MIN=0; export MODE RESET_MIN
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
bash "$SCRIPT" test/repo 42 --query --wait --interval 0 --max-wait-min 1 > "$WORK/exact-wait.out" 2>&1
grep -q '^CR_RESET_ELAPSED=1$' "$WORK/exact-wait.out" || fail "exact reset did not release the wait"
if grep -q '^CR_RESUMED=1$' "$WORK/exact-wait.out"; then fail "stale status ended exact wait early"; fi

# A future exact reply must enter the query wait arm despite stale Review completed status.
RESET_MIN=1; export RESET_MIN
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
EXACT_WAIT_CLOCK_STEP=20 bash "$SCRIPT" test/repo 42 --query --wait --interval 0 --max-wait-min 2 > "$WORK/exact-future-wait.out" 2>&1
grep -q '^CR_RESET_MIN=1$' "$WORK/exact-future-wait.out" || fail "future exact reset was not one minute: $(cat "$WORK/exact-future-wait.out")"
grep -q 'waiting on exact quota reset at ' "$WORK/exact-future-wait.out" || fail "future exact reset did not enter query wait: $(cat "$WORK/exact-future-wait.out")"
grep -q '^CR_RESET_ELAPSED=1$' "$WORK/exact-future-wait.out" || fail "future exact reset did not release the wait: $(cat "$WORK/exact-future-wait.out")"
if grep -q '^CR_RESUMED=1$' "$WORK/exact-future-wait.out"; then fail "stale status ended future exact wait early"; fi

# A live countdown of 20 minutes stays in the CodeRabbit lane. All time is
# virtual: the query poll advances 30 s, preserving each rounded live minute value.
minutes=20
MODE=query; RESET_MIN=$minutes; HEAD_OID="boundary-$minutes"; EXACT_WAIT_CLOCK_STEP=30
export MODE RESET_MIN HEAD_OID EXACT_WAIT_CLOCK_STEP
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
if ! bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 30 > "$WORK/boundary-$minutes.out" 2>&1; then
  fail "$minutes-minute live reset rejected the wait: $(cat "$WORK/boundary-$minutes.out")"
fi
grep -q "^CR_RESET_MIN=$minutes\$" "$WORK/boundary-$minutes.out" || fail "$minutes-minute live reset header wrong: $(cat "$WORK/boundary-$minutes.out")"
grep -q 'waiting on exact quota reset at ' "$WORK/boundary-$minutes.out" || fail "$minutes-minute reset did not wait: $(cat "$WORK/boundary-$minutes.out")"
grep -q '^CR_RESET_ELAPSED=1$' "$WORK/boundary-$minutes.out" || fail "$minutes-minute reset did not elapse: $(cat "$WORK/boundary-$minutes.out")"
grep -q '^CR_REVIEW_TRIGGER=posted$' "$WORK/boundary-$minutes.out" || fail "$minutes-minute reset did not trigger review: $(cat "$WORK/boundary-$minutes.out")"
[ "$(cat "$WATCHED")" = 'test/repo 42 60 60 --reviewer coderabbit' ] || fail "$minutes-minute reset did not hand off to CodeRabbit"
unset HEAD_OID EXACT_WAIT_CLOCK_STEP RESET_MIN

# A live reset of 21 minutes is outside the 20-minute lane and switches immediately.
# The query poll advances 70 s, so a stated 22-minute reply reports 21 live minutes.
RESET_MIN=22; EXACT_WAIT_CLOCK_STEP=70; export RESET_MIN EXACT_WAIT_CLOCK_STEP
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
set +e
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/long-reset.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 1 ] || fail "long reset rc=$rc, want 1: $(cat "$WORK/long-reset.out")"
grep -q '^CR_RESET_MIN=21$' "$WORK/long-reset.out" || fail "long reset header wrong: $(cat "$WORK/long-reset.out")"
grep -q '^NEXT=switch_reviewer' "$WORK/long-reset.out" || fail "long reset did not switch reviewer: $(cat "$WORK/long-reset.out")"
if grep -q 'waiting on exact quota reset\|^CR_WAIT_CEILING=' "$WORK/long-reset.out"; then
  fail "long reset waited despite the reviewer-switch rule: $(cat "$WORK/long-reset.out")"
fi
unset EXACT_WAIT_CLOCK_STEP RESET_MIN
"$REAL_DATE" +%s > "$TEST_CLOCK" # restore wall-clock alignment for the lock-mtime cases below

# "Reviews are available now" is an authoritative zero-minute reply, even with stale limited status.
MODE="available"; AVAILABLE_NOW=1; export MODE AVAILABLE_NOW
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
set +e
bash "$SCRIPT" test/repo 42 --query > "$WORK/available.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 0 ] || fail "available-now reply returned rc=$rc, want 0: $(cat "$WORK/available.out")"
grep -q '^CR_LIMITED=0$' "$WORK/available.out" || fail "available-now reply left stale limited state"
grep -q '^CR_RESET_ELAPSED=1$' "$WORK/available.out" || fail "available-now reply did not release the query"

# CodeRabbit grammatically uses singular "1 minute"; it is the same authoritative countdown.
MODE="singular"; SINGULAR_MINUTE=1; unset AVAILABLE_NOW; export MODE SINGULAR_MINUTE
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
set +e
bash "$SCRIPT" test/repo 42 --query > "$WORK/singular.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 1 ] || fail "singular-minute reply returned rc=$rc, want 1: $(cat "$WORK/singular.out")"
grep -q '^CR_LIMITED=1$' "$WORK/singular.out" || fail "singular-minute reply did not keep the active limit"
grep -q '^CR_RESET_MIN=1$' "$WORK/singular.out" || fail "singular-minute reply did not produce a one-minute reset"
grep -q '^CR_RESET_SOURCE=reply$' "$WORK/singular.out" || fail "singular-minute reply was not authoritative"

# A LARGE available-now reply must still be recognized: the old `printf … | grep -qF` match
# test returned 141 (SIGPIPE) under pipefail on a body past the pipe buffer, silently missing a
# real immediate reset (observed on #1504). The no-pipeline `case` reads it deterministically.
MODE="available"; AVAILABLE_NOW=1; BIG_BODY=1; unset SINGULAR_MINUTE; export MODE AVAILABLE_NOW BIG_BODY
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
set +e
bash "$SCRIPT" test/repo 42 --query > "$WORK/available-big.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 0 ] || fail "large available-now reply returned rc=$rc, want 0 (SIGPIPE miss?): $(cat "$WORK/available-big.out")"
grep -q '^CR_LIMITED=0$' "$WORK/available-big.out" || fail "large available-now reply left stale limited state: $(cat "$WORK/available-big.out")"
grep -q '^CR_RESET_ELAPSED=1$' "$WORK/available-big.out" || fail "large available-now reply did not release the query: $(cat "$WORK/available-big.out")"
unset BIG_BODY

# Atomic mode owns the callback: an immediate authoritative reset posts the quota query and
# the review trigger in one process, with no extra polling interval or agent turn between them.
MODE="available"; AVAILABLE_NOW=1; export MODE AVAILABLE_NOW
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
rm -f "$WATCHED"
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger.out" 2>&1
[ "$(awk 'NR==1{print; exit}' "$POSTED")" = '@coderabbitai rate limit' ] || fail "atomic mode did not query quota first: $(cat "$POSTED")"
[ "$(awk 'NR==2{print; exit}' "$POSTED")" = '@coderabbitai review' ] || fail "atomic mode did not post the review trigger: $(cat "$POSTED")"
[ "$(wc -l < "$POSTED" | tr -d ' ')" = 2 ] || fail "atomic mode posted an unexpected number of comments: $(cat "$POSTED")"
grep -q '^CR_REVIEW_TRIGGER=posted$' "$WORK/trigger.out" || fail "atomic mode did not report the trigger: $(cat "$WORK/trigger.out")"
[ "$(cat "$WATCHED")" = 'test/repo 42 60 60 --reviewer coderabbit' ] || fail "atomic mode did not enter the CodeRabbit watcher: $(cat "$WATCHED")"
grep -q '^NEXT=watch_pr:coderabbit$' "$WORK/trigger.out" || fail "atomic mode did not report the reviewer handoff: $(cat "$WORK/trigger.out")"

# The durable current-head marker makes callback replay idempotent: the script still obtains the
# authoritative quota reply, then declines to post a second review command for that head.
MODE="available"; AVAILABLE_NOW=1; export MODE AVAILABLE_NOW
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
rm -f "$WATCHED"
bash "$SCRIPT" test/repo 42 --trigger-review --require-qodo --interval 0 --max-wait-min 1 > "$WORK/trigger-replay.out" 2>&1
[ "$(cat "$POSTED")" = '@coderabbitai rate limit' ] || fail "callback replay posted a duplicate review command: $(cat "$POSTED")"
grep -q '^CR_REVIEW_TRIGGER=already_current_head$' "$WORK/trigger-replay.out" || fail "callback replay did not report current-head idempotence: $(cat "$WORK/trigger-replay.out")"
[ "$(cat "$WATCHED")" = 'test/repo 42 60 60 --reviewer coderabbit --require-qodo' ] || fail "callback replay did not preserve the Qodo requirement: $(cat "$WATCHED")"

# A new head is a new review target, so the prior head marker must not suppress its trigger.
MODE="available"; AVAILABLE_NOW=1; HEAD_OID=feedface; export MODE AVAILABLE_NOW HEAD_OID
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED"
rm -f "$WATCHED"
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger-new-head.out" 2>&1
[ "$(awk 'NR==2{print; exit}' "$POSTED")" = '@coderabbitai review' ] || fail "new head did not receive its own review trigger: $(cat "$POSTED")"
grep -q '^CR_REVIEW_TRIGGER=posted$' "$WORK/trigger-new-head.out" || fail "new-head trigger was not reported: $(cat "$WORK/trigger-new-head.out")"
unset HEAD_OID

# Once triggered, watch-pr owns the final outcome; findings and readiness propagate without a
# second agent callback or polling process.
MODE="available"; AVAILABLE_NOW=1; HEAD_OID=watchfail; WATCH_EXIT=3; WATCH_RESULT=findings
export MODE AVAILABLE_NOW HEAD_OID WATCH_EXIT WATCH_RESULT
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
set +e
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger-findings.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 3 ] || fail "atomic mode did not propagate watch-pr findings rc=3 (got $rc): $(cat "$WORK/trigger-findings.out")"
grep -q '^WATCH_RESULT=findings$' "$WORK/trigger-findings.out" || fail "atomic mode did not execute the findings watcher: $(cat "$WORK/trigger-findings.out")"
unset HEAD_OID WATCH_EXIT WATCH_RESULT

# A fresh review-trigger lock fails closed without posting; once that exact lock is stale,
# GNU-mode mtime detection reclaims it and completes the atomic trigger + watcher handoff.
review_lock="$WORK/state/locks/cr-review-test_repo-42"
mkdir -p "$review_lock"
MODE="available"; AVAILABLE_NOW=1; HEAD_OID=locktest; export MODE AVAILABLE_NOW HEAD_OID
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
set +e
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger-lock-fresh.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 3 ] || fail "fresh review-trigger lock did not fail closed (rc=$rc): $(cat "$WORK/trigger-lock-fresh.out")"
grep -q '^REVIEW_TRIGGER_LOCK_HELD=1 ' "$WORK/trigger-lock-fresh.out" || fail "fresh lock refusal was not reported: $(cat "$WORK/trigger-lock-fresh.out")"
[ "$(cat "$POSTED")" = '@coderabbitai rate limit' ] || fail "fresh lock still posted a review trigger: $(cat "$POSTED")"

touch -t 200001010000 "$review_lock"
HEAD_OID=stalelock; export HEAD_OID
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger-lock-stale.out" 2>&1
[ "$(awk 'NR==2{print; exit}' "$POSTED")" = '@coderabbitai review' ] || fail "stale GNU-mode lock was not reclaimed: $(cat "$POSTED")"
grep -q '^WATCH_RESULT=ready$' "$WORK/trigger-lock-stale.out" || fail "stale-lock recovery did not enter the watcher: $(cat "$WORK/trigger-lock-stale.out")"
unset HEAD_OID

"$REAL_DATE" +%s > "$TEST_CLOCK"

# PR #2066: CodeRabbit states whole minutes, so a trigger posted at the stated instant was
# refused. A non-zero countdown is waited out plus the 60 s margin before the review trigger.
MODE="query"; RESET_MIN=1; HEAD_OID=marginhead; EXACT_WAIT_CLOCK_STEP=20; POSTED_AT="$WORK/posted-at"
unset AVAILABLE_NOW; export MODE RESET_MIN HEAD_OID EXACT_WAIT_CLOCK_STEP POSTED_AT
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED" "$POSTED_AT"
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 5 > "$WORK/trigger-margin.out" 2>&1
asked=$(awk '$2=="@coderabbitai" && $3=="rate"{print $1; exit}' "$POSTED_AT")
reviewed=$(awk '$2=="@coderabbitai" && $3=="review"{print $1; exit}' "$POSTED_AT")
[ -n "$reviewed" ] || fail "margin case never posted the review trigger: $(cat "$WORK/trigger-margin.out")"
# The stub replies 1 s after the ask with "1 minutes": the stated reset is asked+61.
[ $(( reviewed - asked )) -ge $(( 61 + 60 )) ] \
  || fail "review trigger posted $(( reviewed - asked ))s after the ask, before the stated reset plus the 60 s margin"
grep -q '^CR_RESET_MIN=1$' "$WORK/trigger-margin.out" || fail "margin changed the reported CodeRabbit countdown: $(cat "$WORK/trigger-margin.out")"
unset RESET_MIN EXACT_WAIT_CLOCK_STEP POSTED_AT
"$REAL_DATE" +%s > "$TEST_CLOCK"

# A trigger CodeRabbit refuses as "Review rate limited" is not recorded as done: the script
# re-queries the quota and posts again, then hands off to the watcher once one is accepted.
MODE="available"; AVAILABLE_NOW=1; HEAD_OID=refusedonce; REFUSALS_LEFT="$WORK/refusals"
export MODE AVAILABLE_NOW HEAD_OID REFUSALS_LEFT
echo 1 > "$REFUSALS_LEFT"
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger-refused.out" 2>&1
grep -q '^CR_REVIEW_TRIGGER=refused_rate_limited$' "$WORK/trigger-refused.out" || fail "refused trigger was not detected: $(cat "$WORK/trigger-refused.out")"
grep -q '^CR_TRIGGER_RETRY=2$' "$WORK/trigger-refused.out" || fail "refused trigger was not retried: $(cat "$WORK/trigger-refused.out")"
[ "$(tr '\n' '|' < "$POSTED")" = '@coderabbitai rate limit|@coderabbitai review|@coderabbitai rate limit|@coderabbitai review|' ] \
  || fail "refusal retry did not re-query then re-trigger: $(cat "$POSTED")"
grep -q '^CR_REVIEW_TRIGGER=posted$' "$WORK/trigger-refused.out" || fail "accepted retry was not reported: $(cat "$WORK/trigger-refused.out")"
[ "$(cat "$WATCHED")" = 'test/repo 42 60 60 --reviewer coderabbit' ] || fail "accepted retry did not enter the watcher: $(cat "$WATCHED" 2>/dev/null)"

# A quota that keeps refusing stops after 3 attempts and switches reviewer. The head stays
# unrecorded, so a later run on the same head is not blocked as already_current_head.
HEAD_OID=refusedalways; export HEAD_OID
echo 99 > "$REFUSALS_LEFT"
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
set +e
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger-refused-always.out" 2>&1
rc=$?
set -e
[ "$rc" -eq 1 ] || fail "exhausted refusals rc=$rc, want 1: $(cat "$WORK/trigger-refused-always.out")"
grep -q '^NEXT=switch_reviewer (CodeRabbit refused 3 review triggers' "$WORK/trigger-refused-always.out" \
  || fail "exhausted refusals did not switch reviewer: $(cat "$WORK/trigger-refused-always.out")"
[ "$(grep -c '^@coderabbitai review$' "$POSTED")" = 3 ] || fail "expected exactly 3 review triggers: $(cat "$POSTED")"
[ ! -e "$WATCHED" ] || fail "exhausted refusals entered the watcher"
echo 0 > "$REFUSALS_LEFT"
printf '[]\n' > "$COMMENTS"
rm -f "$POSTED" "$WATCHED"
bash "$SCRIPT" test/repo 42 --trigger-review --interval 0 --max-wait-min 1 > "$WORK/trigger-after-refusals.out" 2>&1
grep -q '^CR_REVIEW_TRIGGER=posted$' "$WORK/trigger-after-refusals.out" \
  || fail "a refused head was recorded and blocked the next trigger: $(cat "$WORK/trigger-after-refusals.out")"
unset HEAD_OID REFUSALS_LEFT

echo "PASS cr-rate-limit: exact query, unknown/long reset switch, singular minute, available-now, atomic review trigger, stale status, reset formatting, trigger margin, refused-trigger retry"
