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
    echo "$*" >> "$FAKE/posts"; [ "${POST_FAIL:-0}" = 1 ] && exit 1; echo '{}' ;;
  'api repos/o/r/pulls/7 --jq .head.sha') [ "${PR_FAIL:-0}" = 1 ] && exit 1; echo "$LIVE" ;;
  'api --paginate repos/o/r/issues/7/comments?per_page=100 --jq .[]') jq -c '.[]' "$FAKE/comments.json" ;;
  'api repos/o/r/commits/'*' --jq .commit.committer.date') echo 2026-12-25T10:00:00Z ;;
  *) echo "unexpected gh call: $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/gh"

run() { # name expect_rc expect_line [env...]
  local name=$1 rc_want=$2 line=$3 rc=0; shift 3
  env PATH="$WORK/bin:$PATH" FAKE="$WORK" LIVE="$H" UZI_LANDER_STATE_DIR="$WORK/state" "$@" \
    bash "$SCRIPT" o/r 7 --expect-head "$H" > "$WORK/out" 2>&1 || rc=$?
  [ "$rc" = "$rc_want" ] || fail "$name: rc=$rc want $rc_want: $(cat "$WORK/out")"
  grep -q "^$line" "$WORK/out" || fail "$name: want '$line': $(cat "$WORK/out")"
}
posts() { [ -f "$WORK/posts" ] && wc -l < "$WORK/posts" | tr -d ' ' || echo 0; }

echo '[]' > "$WORK/comments.json"
run moved 3 'QODO_TRIGGER=failed reason=head_moved' LIVE=2222222222222222222222222222222222222222
[ "$(posts)" = 0 ] || fail "moved head posted"
run pr-unreadable 3 'QODO_TRIGGER=failed reason=head_unreadable' PR_FAIL=1
[ "$(posts)" = 0 ] || fail "unreadable head posted"

run post-fails 4 'QODO_TRIGGER=failed reason=post_failed' POST_FAIL=1
[ "$(posts)" = 1 ] || fail "failed post not attempted once"
run first 0 'QODO_TRIGGER=posted reason=new_head'
[ "$(posts)" = 2 ] || fail "retry after a failed post did not post"
grep -q 'body=/agentic_review' "$WORK/posts" || fail "wrong comment body: $(cat "$WORK/posts")"
run again 0 'QODO_TRIGGER=skipped reason=already_posted'
[ "$(posts)" = 2 ] || fail "second call for the same head posted"

rm -rf "$WORK/state" "$WORK/posts"
cat > "$WORK/comments.json" <<'JSON'
[{"id":1,"user":{"login":"dev","type":"User"},"body":"  /agentic_review ","created_at":"2026-12-25T10:05:00Z","updated_at":"2026-12-25T10:05:00Z"}]
JSON
run pending 0 'QODO_TRIGGER=skipped reason=pending_trigger'
[ "$(posts)" = 0 ] || fail "pending human trigger still posted"

cat > "$WORK/comments.json" <<'JSON'
[{"id":1,"user":{"login":"dev","type":"User"},"body":"/agentic_review","created_at":"2026-12-25T09:00:00Z","updated_at":"2026-12-25T09:00:00Z"},
 {"id":2,"user":{"login":"helper[bot]","type":"Bot"},"body":"/agentic_review","created_at":"2026-12-25T10:05:00Z","updated_at":"2026-12-25T10:05:00Z"}]
JSON
run older-or-bot-trigger 0 'QODO_TRIGGER=posted reason=new_head'
[ "$(posts)" = 1 ] || fail "an older human or a bot trigger suppressed the post"

echo "PASS qodo-trigger: once per head, refuses moved/unreadable heads, honours a pending human trigger, retries after a failed post"
