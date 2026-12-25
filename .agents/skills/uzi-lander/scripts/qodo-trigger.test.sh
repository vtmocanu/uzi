#!/usr/bin/env bash
# Hermetic regression: qodo-trigger.sh posts `/agentic_review` once per head, and never on a
# moved head, an already pending human trigger, or an unreadable lookup.
set -eu

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/qodo-trigger.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

H=1111111111111111111111111111111111111111
mkdir -p "$WORK/bin"
cat > "$WORK/bin/gh" <<'STUB'
#!/usr/bin/env bash
set -eu
case "$*" in
  *'-X POST repos/o/r/issues/7/comments'*)
    echo "$*" >> "$FAKE/posts"
    if [ "${POST_KILL:-0}" = 1 ]; then kill -TERM "$PPID"; exit 1; fi
    [ "${POST_FAIL:-0}" = 1 ] && exit 1; echo '{}' ;;
  'api repos/o/r/pulls/7 --jq .head.sha')
    [ "${PR_FAIL:-0}" = 1 ] && exit 1
    n=$(cat "$FAKE/reads" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" > "$FAKE/reads"
    if [ "$n" -ge 2 ] && [ -n "${LIVE2:-}" ]; then echo "$LIVE2"; else echo "$LIVE"; fi ;;
  'api graphql '*) cat "$FAKE/pushes.json" ;;
  'api --paginate repos/o/r/issues/7/comments?per_page=100 --jq .[]') jq -c '.[]' "$FAKE/comments.json" ;;
  'api repos/o/r/commits/'*' --jq .commit.committer.date') echo 2026-12-25T10:00:00Z ;;
  *) echo "unexpected gh call: $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/gh"

run() { # name expect_rc expect_line [env...]
  local name=$1 rc_want=$2 line=$3 rc=0; shift 3
  rm -f "$WORK/reads"
  env PATH="$WORK/bin:$PATH" FAKE="$WORK" LIVE="$H" UZI_LANDER_STATE_DIR="$WORK/state" "$@" \
    bash "$SCRIPT" o/r 7 --expect-head "$H" > "$WORK/out" 2>&1 || rc=$?
  [ "$rc" = "$rc_want" ] || fail "$name: rc=$rc want $rc_want: $(cat "$WORK/out")"
  grep -q "^$line" "$WORK/out" || fail "$name: want '$line': $(cat "$WORK/out")"
}
posts() { [ -f "$WORK/posts" ] && wc -l < "$WORK/posts" | tr -d ' ' || echo 0; }

pushes() { # the force-push events GraphQL returns: "" or "<createdAt> <afterOid>"
  if [ -z "$1" ]; then echo '{"data":{"repository":{"pullRequest":{"timelineItems":{"nodes":[]}}}}}'
  else printf '%s\n' "$@" | jq -R 'split(" ") | {createdAt:.[0],afterCommit:{oid:.[1]}}' | jq -s \
    '{data:{repository:{pullRequest:{timelineItems:{nodes:.}}}}}'; fi > "$WORK/pushes.json"
}
pushes ""
echo '[]' > "$WORK/comments.json"
run moved 3 'QODO_TRIGGER=failed reason=head_moved' LIVE=2222222222222222222222222222222222222222
[ "$(posts)" = 0 ] || fail "moved head posted"
run pr-unreadable 3 'QODO_TRIGGER=failed reason=head_unreadable' PR_FAIL=1
[ "$(posts)" = 0 ] || fail "unreadable head posted"

run moved-before-post 3 'QODO_TRIGGER=failed reason=head_moved' LIVE2=3333333333333333333333333333333333333333
[ "$(posts)" = 0 ] || fail "head moved before the post, still posted"
run post-fails 4 'QODO_TRIGGER=failed reason=post_failed' POST_FAIL=1
[ "$(posts)" = 1 ] || fail "failed post not attempted once"
rc=0; env PATH="$WORK/bin:$PATH" FAKE="$WORK" LIVE="$H" UZI_LANDER_STATE_DIR="$WORK/state" POST_KILL=1 \
  bash "$SCRIPT" o/r 7 --expect-head "$H" > "$WORK/out" 2>&1 || rc=$?
[ "$rc" = 143 ] || fail "interrupted post: rc=$rc want 143: $(cat "$WORK/out")"
[ "$(posts)" = 2 ] || fail "interrupted post not attempted once"
run first 0 'QODO_TRIGGER=posted reason=new_head'
[ "$(posts)" = 3 ] || fail "retry after a failed or interrupted post did not post"
grep -q 'body=/agentic_review' "$WORK/posts" || fail "wrong comment body: $(cat "$WORK/posts")"
run again 0 'QODO_TRIGGER=skipped reason=already_posted'
[ "$(posts)" = 3 ] || fail "second call for the same head posted"

rm -rf "$WORK/state" "$WORK/posts"
cat > "$WORK/comments.json" <<'JSON'
[{"id":1,"user":{"login":"dev","type":"User"},"body":"  /agentic_review ","created_at":"2026-12-25T10:05:00Z","updated_at":"2026-12-25T10:05:00Z"}]
JSON
run ff-trigger-after-commit 5 'QODO_TRIGGER=ambiguous reason=pending_trigger_unproven'
[ "$(posts)" = 0 ] || fail "unprovable pending trigger still posted"
pushes "2026-12-25T10:03:00Z $H"
run pending-after-force-push 0 'QODO_TRIGGER=skipped reason=pending_trigger'
[ "$(posts)" = 0 ] || fail "pending trigger for this head still posted"
pushes "2026-12-25T10:10:00Z $H"
run old-commit-pushed-after-trigger 0 'QODO_TRIGGER=posted reason=new_head'
[ "$(posts)" = 1 ] || fail "an older commit pushed after the previous head's trigger did not post"
rm -rf "$WORK/state" "$WORK/posts"
pushes "2026-12-25T10:10:00Z 4444444444444444444444444444444444444444"
run force-push-to-other-head 5 'QODO_TRIGGER=ambiguous reason=pending_trigger_unproven'
# Force-pushed to H, then reset to ancestor A (the latest event), a review was requested while
# A was live, then fast-forwarded back to H: the stale event for H must not prove the trigger.
pushes "2026-12-25T10:01:00Z $H" "2026-12-25T10:02:00Z 5555555555555555555555555555555555555555"
run stale-force-push-to-head 5 'QODO_TRIGGER=ambiguous reason=pending_trigger_unproven'
[ "$(posts)" = 0 ] || fail "stale force-push event for the head proved a trigger"

rm -rf "$WORK/state" "$WORK/posts"
pushes ""
cat > "$WORK/comments.json" <<'JSON'
[{"id":1,"user":{"login":"dev","type":"User"},"body":"/agentic_review","created_at":"2026-12-25T09:00:00Z","updated_at":"2026-12-25T09:00:00Z"},
 {"id":2,"user":{"login":"helper[bot]","type":"Bot"},"body":"/agentic_review","created_at":"2026-12-25T10:05:00Z","updated_at":"2026-12-25T10:05:00Z"}]
JSON
run older-or-bot-trigger 0 'QODO_TRIGGER=posted reason=new_head'
[ "$(posts)" = 1 ] || fail "an older human or a bot trigger suppressed the post"

echo "PASS qodo-trigger: once per head, refuses moved/unreadable heads (also right before posting), ties a pending trigger to the force push of this head or reports it ambiguous, retries after a failed or interrupted post"
