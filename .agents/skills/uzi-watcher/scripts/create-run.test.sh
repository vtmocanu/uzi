#!/usr/bin/env bash
# Hermetic regression for create-run.sh: retries only the label-sync refusals.
set -eu

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/create-run.sh"
BASH_BIN="${BASH_BIN:-/bin/bash}"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fail(){ echo "FAIL: $*" >&2; exit 1; }

# Fake uzi: $MODE picks the behaviour; each call appends its argv to $CALLS.
cat > "$WORK/uzi" <<'STUB'
#!/usr/bin/env bash
if [ "$1 $2" = "repo list" ]; then echo '[{"id":"repo-1","path_with_namespace":"o/r"}]'; exit 0; fi
printf '%s\n' "$*" >> "$CALLS"
n="$(wc -l < "$CALLS" | tr -d ' ')"
echo "uzi: CLI v0.1.0 is behind server 0.2.0; some fields may be missing." >&2
case "$MODE" in
  sync-then-ok)
    if [ "$n" -le 2 ]; then
      echo "uzi: this issue is not marked as uzi's work; add the uzi label" >&2; exit 2
    fi
    echo '{"run":{"id":"r1","status":"queued"}}' ;;
  new-issue-then-ok)
    if [ "$n" -le 1 ]; then echo "uzi: issue not found on this repo's board" >&2; exit 4; fi
    echo '{"run":{"id":"r2","status":"queued"}}' ;;
  ok-uuid) echo '{"run":{"id":"0f1e2d3c-aaaa-4bbb-8ccc-123456789abc","status":"queued","repo_path":"o/r"}}' ;;
  ok-dashes) echo '{"run":{"id":"--------","status":"queued","repo_path":"o/r"}}' ;;
  ok-uuid-nopath) echo '{"run":{"id":"0f1e2d3c-aaaa-4bbb-8ccc-123456789abc","status":"queued"}}' ;;
  conflict) echo "uzi: a run is already in progress for this issue" >&2; exit 5 ;;
  never) echo "uzi: this issue is not marked as uzi's work" >&2; exit 2 ;;
esac
STUB
chmod +x "$WORK/uzi"
# Fake claims.sh: records its argv, exits $CLAIM_RC. Never the real board.
cat > "$WORK/claims" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$CLAIM_CALLS"
echo "claimed (stub)"
exit "${CLAIM_RC:-0}"
STUB
chmod +x "$WORK/claims"
export CREATE_RUN_CLAIMS="$WORK/claims" CLAIM_CALLS="$WORK/claim-calls"
: > "$WORK/claim-calls"

run() { # run <mode> <limit> -> sets RC, OUT, ERR
  : > "$WORK/calls"
  RC=0
  MODE="$1" CALLS="$WORK/calls" UZI_BIN="$WORK/uzi" CREATE_RETRY_SECS="$2" CREATE_RETRY_INTERVAL=1 \
    "$BASH_BIN" "$SCRIPT" repo-1 42 --mr-rework > "$WORK/out" 2> "$WORK/err" || RC=$?
  CALLS_N="$(wc -l < "$WORK/calls" | tr -d ' ')"
}

run sync-then-ok 30
[ "$RC" = 0 ] || fail "sync-then-ok exit $RC: $(cat "$WORK/err")"
[ "$CALLS_N" = 3 ] || fail "sync-then-ok made $CALLS_N calls, want 3"
jq -e '.run.id == "r1"' "$WORK/out" >/dev/null || fail "stdout is not the clean JSON: $(cat "$WORK/out")"
[ "$(grep -c -F "is behind server" "$WORK/err")" = 3 ] || fail "stderr warnings != 3 for 3 calls: the successful attempt dropped uzi's stderr"
[ "$(head -1 "$WORK/calls")" = "run create --repo repo-1 --issue 42 --mr-rework --json" ] \
  || fail "argv not passed through: $(head -1 "$WORK/calls")"

run new-issue-then-ok 30
[ "$RC" = 0 ] && [ "$CALLS_N" = 2 ] || fail "new-issue-then-ok rc=$RC calls=$CALLS_N"

run conflict 30
[ "$RC" = 5 ] || fail "conflict exit $RC, want uzi's 5"
[ "$CALLS_N" = 1 ] || fail "conflict retried ($CALLS_N calls): a generic error must stop at once"

run never 3
[ "$RC" = 2 ] || fail "never exit $RC, want uzi's 2"
grep -q RETRY_EXHAUSTED "$WORK/err" || fail "exhausted window not reported"
[ "$CALLS_N" -ge 2 ] && [ "$CALLS_N" -le 4 ] || fail "never made $CALLS_N calls in a 3s window"

# No extra flags: the empty-argument expansion must work under macOS bash 3.2 set -u.
: > "$WORK/calls"
MODE=sync-then-ok CALLS="$WORK/calls" UZI_BIN="$WORK/uzi" CREATE_RETRY_SECS=30 CREATE_RETRY_INTERVAL=1 \
  "$BASH_BIN" "$SCRIPT" repo-1 42 > "$WORK/out" 2> "$WORK/err" || fail "no-flags create failed: $(cat "$WORK/err")"
[ "$(head -1 "$WORK/calls")" = "run create --repo repo-1 --issue 42 --json" ] || fail "no-flags argv: $(head -1 "$WORK/calls")"

# Claim at create: one claim on the board for the new run; stdout stays uzi's JSON only.
claim_case() { # <mode> <claim-rc> [env...]
  : > "$WORK/calls"; : > "$WORK/claim-calls"; RC=0
  env MODE="$1" CLAIM_RC="$2" CALLS="$WORK/calls" UZI_BIN="$WORK/uzi" CREATE_RETRY_SECS=30 CREATE_RETRY_INTERVAL=1 "${@:3}" \
    "$BASH_BIN" "$SCRIPT" repo-1 42 > "$WORK/out" 2> "$WORK/err" || RC=$?
  CALLS_N="$(wc -l < "$WORK/calls" | tr -d ' ')"
  CLAIM_N="$(wc -l < "$WORK/claim-calls" | tr -d ' ')"
}
claim_case ok-uuid 0
[ "$RC" = 0 ] && [ "$CALLS_N" = 1 ] && [ "$CLAIM_N" = 1 ] || fail "claim ok: rc=$RC creates=$CALLS_N claims=$CLAIM_N"
[ "$(cat "$WORK/claim-calls")" = "claim run-0f1e2d3c-aaaa-4bbb-8ccc-123456789abc --repo o/r --note #42" ] \
  || fail "claim argv: $(cat "$WORK/claim-calls")"
jq -e '.run.id == "0f1e2d3c-aaaa-4bbb-8ccc-123456789abc"' "$WORK/out" >/dev/null && [ "$(wc -l < "$WORK/out" | tr -d ' ')" = 1 ] \
  || fail "claim output leaked into stdout: $(cat "$WORK/out")"

# The repo path comes from uzi repo list when the run JSON lacks it.
claim_case ok-uuid-nopath 0
grep -qF -- '--repo o/r' "$WORK/claim-calls" || fail "repo-list fallback: $(cat "$WORK/claim-calls")"

# Create succeeds, the claim fails: the original JSON, exit 0, CLAIM_FAILED, no second create.
claim_case ok-uuid 3
[ "$RC" = 0 ] || fail "claim failure changed the exit: $RC"
[ "$CALLS_N" = 1 ] || fail "claim failure re-created the run ($CALLS_N creates)"
jq -e '.run.id == "0f1e2d3c-aaaa-4bbb-8ccc-123456789abc"' "$WORK/out" >/dev/null || fail "claim failure lost stdout"
grep -qF 'CLAIM_FAILED run-0f1e2d3c-aaaa-4bbb-8ccc-123456789abc' "$WORK/err" || fail "no CLAIM_FAILED: $(cat "$WORK/err")"

# Opt-out, and an unusable run id: no claim call.
claim_case ok-uuid 0 CREATE_RUN_CLAIM=0
[ "$RC" = 0 ] && [ "$CLAIM_N" = 0 ] || fail "opt-out claimed: rc=$RC claims=$CLAIM_N"
claim_case sync-then-ok 0
[ "$RC" = 0 ] && [ "$CLAIM_N" = 0 ] || fail "bad id claimed: rc=$RC claims=$CLAIM_N"
grep -qF 'CLAIM_FAILED run-?' "$WORK/err" || fail "bad id not reported: $(cat "$WORK/err")"

# A non-UUID id (eight dashes passed the old check): JSON and exit kept, CLAIM_FAILED, no claim.
claim_case ok-dashes 0
[ "$RC" = 0 ] && [ "$CALLS_N" = 1 ] && [ "$CLAIM_N" = 0 ] || fail "malformed id: rc=$RC creates=$CALLS_N claims=$CLAIM_N"
jq -e '.run.id == "--------"' "$WORK/out" >/dev/null || fail "malformed id lost stdout"
grep -qF 'CLAIM_FAILED run-?' "$WORK/err" || fail "malformed id not reported: $(cat "$WORK/err")"

echo "create-run.test.sh: ok"
