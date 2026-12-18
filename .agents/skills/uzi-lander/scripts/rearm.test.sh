#!/usr/bin/env bash
# Hermetic regression: rearm.sh tells a restarted session what it owns. A session restart
# killed a lander's poller and its claimed run sat at the plan gate unnoticed (#5175, run
# e5b9b9da); rearm.sh must name that gate, print relaunch lines for working runs, and fail
# closed on a bad lookup.
set -eu
HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/rearm.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$WORK/bin"
cat > "$WORK/bin/uzi" <<'STUB'
#!/usr/bin/env bash
case "$*" in
  "run get "*" --json") [ -f "$WORK/uzi-down" ] && exit 1
    jq -e --arg id "$3" '.[] | select(.id == $id)' "$WORK/runs.json" || exit 4 ;;
  "run logs "*" --json") [ -f "$WORK/logs-$3" ] || exit 1; cat "$WORK/logs-$3" ;;
  *) echo "unexpected uzi call: $*" >&2; exit 99 ;;
esac
STUB
cat > "$WORK/claims" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  whoami) echo "SESSION_NAME=me"; echo "SESSION_UUID=u-me"; echo "SESSION_KIND=claude" ;;
  list) cat "$WORK/claims.json" ;;
  *) exit 99 ;;
esac
STUB
cat > "$WORK/owned" <<'STUB'
#!/usr/bin/env bash
[ "$1" = --owner-only ] || { echo "owned-gates called without --owner-only: $*" >&2; exit 99; }
cat "$WORK/owned.out"; exit "$(cat "$WORK/owned.rc")"
STUB
chmod +x "$WORK/bin/uzi" "$WORK/claims" "$WORK/owned"
export PATH="$WORK/bin:$PATH" WORK REARM_CLAIMS="$WORK/claims" REARM_OWNED_GATES="$WORK/owned"
printf 'RESULT=none COUNT=0\n' > "$WORK/owned.out"; echo 0 > "$WORK/owned.rc"

claims() { jq -n "$1" > "$WORK/claims.json"; }
runs() { jq -n "$1" > "$WORK/runs.json"; }
run_it() { set +e; out="$("$SCRIPT" test/repo 2>&1)"; rc=$?; set -e; }

# 1. The incident: a claimed run at its plan gate, a working one, a finished one.
claims '[{key:"run-g1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"},
         {key:"run-a1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"},
         {key:"run-d1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"},
         {key:"run-x1",repo:"test/repo",owner:"other",owner_uuid:"u-x",live:"live"},
         {key:"run-o1",repo:"test/other",owner:"me",owner_uuid:"u-me",live:"live"}]'
runs '[{id:"g1",status:"awaiting_approval",status_since:"2026-01-01T00:00:00Z"},
       {id:"a1",status:"running",budget_total_seconds:3600,budget_used_seconds:1000},
       {id:"d1",status:"completed"},
       {id:"x1",status:"awaiting_approval"},{id:"o1",status:"awaiting_approval"}]'
run_it
[ "$rc" -eq 1 ] || fail "incident: rc=$rc out=$out"
grep -qF 'GATE key=run-g1 run=g1 status=awaiting_approval since=2026-01-01T00:00:00Z' <<<"$out" || fail "gate missing: $out"
grep -qE "^REARM key=run-a1 run=a1 status=running: '[^']*/uzi-watcher/scripts/watch-run.sh' 'a1' 'completed,failed,cancelled,awaiting_approval,awaiting_input,paused,awaiting_followup' 60 44\$" <<<"$out" \
  || fail "rearm line wrong (quoted, stop set with awaiting_followup, MAX=ceil((3600-1000)/60)=44, no plan seq): $out"
grep -qE "^NEXT key=run-d1 run=d1 status=completed: '[^']*/uzi-lander/scripts/takeover.sh' 'd1' --repo 'test/repo'\$" <<<"$out" || fail "terminal NEXT missing: $out"
# The printed REARM command runs as printed: it parses back into exactly five arguments.
cmd="$(sed -n 's/^REARM key=run-a1 run=a1 status=running: //p' <<<"$out")"
eval "set -- $cmd"; [ "$#" -eq 5 ] && [ "$2" = a1 ] && [ "$5" = 44 ] || fail "REARM command does not parse back: $cmd"
! grep -qE 'run=(x1|o1)' <<<"$out" || fail "listed another owner's or repo's claim: $out"
grep -qF 'RESULT=items COUNT=3' <<<"$out" || fail "count: $out"

# 1b. A plan gate whose lead is re-planning after a revise is not waiting on a person.
claims '[{key:"run-v1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"}]'
runs '[{id:"v1",status:"awaiting_approval",is_revising:true,budget_total_seconds:120,budget_used_seconds:60}]'
run_it
# The race: the revised plan (9) lands after is_revising was read; the watermark is the
# plan_revising marker (6), so plan 9 still stops the watcher.
printf '%s\n' '{"seq":5,"kind":"plan"}' '{"seq":6,"kind":"plan_revising"}' '{"seq":9,"kind":"plan"}' > "$WORK/logs-v1"
run_it
grep -qE "^REARM key=run-v1 run=v1 status=awaiting_approval: .* 60 1 '6'\$" <<<"$out" || fail "revising gate not re-armed with its plan_revising watermark: $out"
printf '%s\n' '{"seq":5,"kind":"plan"}' > "$WORK/logs-v1"; run_it
[ "$rc" -eq 3 ] || fail "revising gate without a plan_revising marker must fail closed: rc=$rc out=$out"
rm -f "$WORK/logs-v1"; run_it
[ "$rc" -eq 3 ] || fail "revising gate with unreadable logs must fail closed: rc=$rc out=$out"

# 2. A timed park is not a gate (relaunch the poller); an owner-held one is. Missing budget
#    fields fall back to a positive MAX.
claims '[{key:"run-t1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"},
         {key:"run-m1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"}]'
runs '[{id:"t1",status:"recovery_wait",recovery_wait_cause:"data_volume_full",recovery_retry_not_before:"2026-01-01T00:10:00Z"},
       {id:"m1",status:"recovery_wait",recovery_wait_cause:"worker_memory_pressure"}]'
run_it
grep -qE '^REARM key=run-t1 .* 60 240$' <<<"$out" || fail "timed park not re-armed with fallback MAX: $out"
grep -qF 'GATE key=run-m1 run=m1 status=recovery_wait' <<<"$out" || fail "memory hold not a gate: $out"
# A codex_idle_stall park is owner-held only with its retry stamp present and null.
claims '[{key:"run-c1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"},
         {key:"run-c2",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"}]'
runs '[{id:"c1",status:"recovery_wait",recovery_wait_cause:"codex_idle_stall",recovery_retry_not_before:null},
       {id:"c2",status:"recovery_wait",recovery_wait_cause:"codex_idle_stall",recovery_retry_not_before:"2026-01-01T00:10:00Z"}]'
run_it
grep -qF 'GATE key=run-c1 run=c1 status=recovery_wait since=- cause=codex_idle_stall' <<<"$out" || fail "owner-held codex_idle_stall not a gate: $out"
grep -qE '^REARM key=run-c2 ' <<<"$out" || fail "stamped codex_idle_stall not re-armed: $out"

# 3. A claimed PR: re-snapshot, plus any owner gate on it from owned-gates.sh --owner-only.
claims '[{key:"#42",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"}]'
printf 'GATE key=#42 run=cf1 kind=ci_fix status=awaiting_approval since=t title=x\nRESULT=gates COUNT=1\n' > "$WORK/owned.out"
echo 1 > "$WORK/owned.rc"
run_it
cmd="$(sed -n 's/^NEXT key=#42: //p' <<<"$out")"
eval "set -- $cmd"
[ "$#" -eq 4 ] && [ "$1" = "$HERE/takeover.sh" ] && [ "$2" = 42 ] && [ "$3" = --repo ] && [ "$4" = test/repo ] \
  || fail "PR NEXT does not parse back: $cmd"
grep -qF 'GATE key=#42 run=cf1 kind=ci_fix status=awaiting_approval' <<<"$out" || fail "PR gate missing: $out"
printf 'RESULT=none COUNT=0\n' > "$WORK/owned.out"; echo 0 > "$WORK/owned.rc"

# 4. A restart that changed identity: same name, dead old uuid -> ORPHANED, plain claim.
#    A live same-name owner is someone else's session: never listed.
claims '[{key:"run-z1",repo:"test/repo",owner:"me",owner_uuid:"u-old",live:"dead"},
         {key:"run-z2",repo:"test/repo",owner:"me",owner_uuid:"u-twin",live:"live"}]'
runs '[]'
run_it
[ "$rc" -eq 1 ] || fail "orphan: rc=$rc out=$out"
cmd="$(sed -n 's/^ORPHANED key=run-z1 old_owner_uuid=u-old: confirm it is yours, then //p' <<<"$out")"
eval "set -- $cmd"
[ "$#" -eq 5 ] && [ "$1" = "$REARM_CLAIMS" ] && [ "$2" = claim ] && [ "$3" = run-z1 ] && [ "$4" = --repo ] && [ "$5" = test/repo ] \
  || fail "orphan line does not parse back: $cmd"
! grep -qF -- '--force' <<<"$out" || fail "suggested --force: $out"
! grep -qF 'run-z2' <<<"$out" || fail "listed a live same-name session's claim: $out"

# 5. Nothing owned: none.
claims '[]'
run_it
{ [ "$rc" -eq 0 ] && grep -qF 'RESULT=none COUNT=0' <<<"$out"; } || fail "none: rc=$rc out=$out"

# 6. Failed or malformed lookups are unknown, never none.
claims '[{key:"run-g1",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"}]'
runs '[{id:"g1",status:"awaiting_approval"}]'
touch "$WORK/uzi-down"; run_it; rm -f "$WORK/uzi-down"
[ "$rc" -eq 3 ] || fail "uzi down: rc=$rc out=$out"
runs '[{id:"g1"}]'; run_it
[ "$rc" -eq 3 ] || fail "run without status: rc=$rc out=$out"
# A response for another run never yields a command for this claim.
printf '#!/usr/bin/env bash\necho %s\n' "'{\"id\":\"other\",\"status\":\"running\"}'" > "$WORK/bin/uzi"
runs '[{id:"g1",status:"running"}]'; run_it
[ "$rc" -eq 3 ] || fail "mismatched run id: rc=$rc out=$out"
claims '[{key:"#42",repo:"test/repo",owner:"me",owner_uuid:"u-me",live:"live"}]'
echo 3 > "$WORK/owned.rc"; run_it
[ "$rc" -eq 3 ] || fail "owned-gates unknown: rc=$rc out=$out"
echo 0 > "$WORK/owned.rc"
echo 'not json' > "$WORK/claims.json"; run_it
[ "$rc" -eq 3 ] || fail "bad claims: rc=$rc out=$out"

echo "rearm.test.sh: ok"
