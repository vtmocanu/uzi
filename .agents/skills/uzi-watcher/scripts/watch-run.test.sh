#!/usr/bin/env bash
# Hermetic regression: watch-run.sh's attention stop and its owner-decision recovery_wait stop. A dead run can read `running`, so a
# persistent non-ok health or a stale worker heartbeat must stop the poll with exit 4 and
# the evidence, while a transient single poll, a healthy run, `slow`, and the existing stop
# statuses keep their old behaviour (exit 0); coverage expiry is exit 3.
set -eu

HERE="$(cd "$(dirname "$0")" && pwd)"
SCRIPT="$HERE/watch-run.sh"
WORK="$(mktemp -d)"; export WORK
trap 'rm -rf "$WORK"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$WORK/bin"
# The stub reads scenario files from $WORK: STATUS (one status per poll, last repeats),
# HEALTH (same per-poll cadence), RUN_JSON template pieces, WORKERS (json array).
cat > "$WORK/bin/uzi" <<'STUB'
#!/usr/bin/env bash
set -eu
pollfile() { # pollfile NAME -> the line for the current poll (last line repeats)
  n=$(cat "$WORK/poll" 2>/dev/null || echo 0)
  line=$(sed -n "$((n + 1))p" "$WORK/$1"); [ -n "$line" ] || line=$(tail -n1 "$WORK/$1")
  printf '%s' "$line"
}
case "$*" in
  "run get "*" --field status") pollfile status; echo; echo $(( $(cat "$WORK/poll" 2>/dev/null || echo 0) + 1 )) > "$WORK/poll.next" ;;
  "run get "*" --json")
    jq -n --arg h "$(pollfile health)" --arg w "$(cat "$WORK/worker_id")" --arg since "$(cat "$WORK/since" 2>/dev/null || true)" \
      --arg c "$(cat "$WORK/cause" 2>/dev/null || true)" \
      --arg rn "$(cat "$WORK/retry" 2>/dev/null || true)" \
      --arg rl "$(cat "$WORK/rlt" 2>/dev/null || true)" \
      --arg nb "$(cat "$WORK/nb" 2>/dev/null || true)" \
      --arg hr "$(cat "$WORK/hold" 2>/dev/null || true)" \
      --arg mh "$(cat "$WORK/memory" 2>/dev/null || echo OMIT)" \
      --arg dp "$(pollfile parks 2>/dev/null || true)" \
      '{status:"running",hold_reason:(if $hr=="" then null else $hr end),recovery_wait_cause:(if $c=="" then null else $c end),recovery_retry_not_before:(if $rn=="" then null elif $rn=="EMPTY" then "" elif $rn=="FALSE" then false else $rn end),disk_park_count:(if $dp=="" then null else ($dp|tonumber) end),health:$h,health_reason:(if $h=="stalled" then "no progress 20m" else null end),health_since:(if $h=="ok" then null else ($since|if .=="" then null else . end) end),worker_id:(if $w=="" then null else $w end)} | .rate_limit_type=(if $rl=="" then null else $rl end) | .retry_not_before=(if $nb=="" then null else $nb end) | (if $rn=="OMIT" then del(.recovery_retry_not_before) else . end) | if $mh=="OMIT" then . else .memory_hold=($mh|fromjson) end'
    mv "$WORK/poll.next" "$WORK/poll" ;;
  "worker list --json") cat "$WORK/workers" ;;
  "run logs "*" --json") if [ -f "$WORK/planlog" ]; then # one line per logs read, last repeats
      n=$(cat "$WORK/planlog.n" 2>/dev/null || echo 0); echo $((n + 1)) > "$WORK/planlog.n"
      line=$(sed -n "$((n + 1))p" "$WORK/planlog"); [ -n "$line" ] || line=$(tail -n1 "$WORK/planlog")
      printf '%s\n' "$line"; exit 0; fi
    [ -f "$WORK/logs" ] || exit 1; cat "$WORK/logs" ;;
  *) echo "unexpected uzi call: $*" >&2; exit 1 ;;
esac
STUB
chmod +x "$WORK/bin/uzi"

# scenario NAME STATUSES HEALTHS WORKER_ID WORKERS_JSON
reset() { rm -f "$WORK/planlog" "$WORK/planlog.n" "$WORK/rlt" "$WORK/nb" "$WORK/since" "$WORK/cause" "$WORK/retry" "$WORK/hold" "$WORK/logs" "$WORK/memory"; : > "$WORK/parks"; printf '%s\n' "$1" > "$WORK/status"; printf '%s\n' "$2" > "$WORK/health"; printf '%s' "$3" > "$WORK/worker_id"; printf '%s\n' "$4" > "$WORK/workers"; rm -f "$WORK/poll" "$WORK/poll.next"; echo 0 > "$WORK/poll"; }
run() { PATH="$WORK/bin:$PATH" bash "$SCRIPT" rid completed,failed,cancelled 0 "${1:-6}" 2>/dev/null; }
fresh=$(date -u +%Y-%m-%dT%H:%M:%S.123456Z)
old=$(date -u -d '-1 hour' +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -v-1H +%Y-%m-%dT%H:%M:%SZ)

# 1. persistent stalled health -> exit 4 with evidence
reset running stalled "" '[]'
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 4 ] || fail "persistent stalled: want exit 4, got $rc: $out"
case "$out" in *STOP=needs_attention*"health=stalled"*"no progress 20m"*) ;; *) fail "evidence missing: $out";; esac
case "$out" in *"does not prove the run is dead"*) ;; *) fail "wording missing: $out";; esac

# 2. a single stalled poll amid ok polls does not fire
reset running "$(printf 'ok\nstalled\nok\nok\nok\nok')" "" '[]'
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 3 ] || fail "transient stalled: want coverage-expired exit 3, got $rc: $out"
case "$out" in *"RESULT=elapsed") ;; *) fail "expiry result missing: $out";; esac
case "$out" in *needs_attention*) fail "transient poll fired: $out";; esac

# 3. stale worker heartbeat on a running run -> exit 4, worker evidence
reset running ok w1 "[{\"id\":\"w1\",\"status\":\"online\",\"last_heartbeat_at\":\"$old\"}]"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 4 ] || fail "stale heartbeat: want exit 4, got $rc: $out"
case "$out" in *"worker=w1"*"heartbeat_age_secs="[0-9]*) ;; *) fail "heartbeat evidence missing: $out";; esac

# 4. fresh heartbeat -> no stop (ELAPSED, exit 3)
reset running ok w1 "[{\"id\":\"w1\",\"status\":\"online\",\"last_heartbeat_at\":\"$fresh\"}]"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 3 ] || fail "fresh heartbeat: want exit 3, got $rc: $out"
case "$out" in *ELAPSED*) ;; *) fail "fresh heartbeat should poll to ELAPSED: $out";; esac

# 5. unreadable worker list is no signal
reset running ok w1 'not json'
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 3 ] || fail "unreadable worker list should expire: $rc: $out"

# 6. slow health is ignored by default
reset running slow "" '[]'
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 3 ] || fail "slow health should expire: $rc: $out"

# 7. WATCH_ATTENTION_POLLS=0 disables
reset running stalled "" '[]'
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 3 ] || fail "disabled check should expire: $rc: $out"

# 8. existing stop status still exits 0 with STOP=<status>
reset "$(printf 'running\ncompleted')" ok "" '[]'
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 0 ] || fail "completed stop: want exit 0, got $rc: $out"
case "$out" in *"STOP=completed"*) ;; *) fail "completed stop line missing: $out";; esac
case "$out" in *"RESULT=stop:completed") ;; *) fail "completed result missing: $out";; esac

# 9. exit 4 prints a REARM line acking the observed episode, reusing the same watch arguments
reset running stalled "" '[]'
echo "2026-10-09T05:03:06Z" > "$WORK/since"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 4 ] || fail "episode stall: want exit 4, got $rc: $out"
rearm=$(printf '%s\n' "$out" | sed -n 's/^REARM=//p')
case "$rearm" in "WATCH_ATTENTION_ACK=stalled@2026-10-09T05:03:06Z WATCH_ATTENTION_POLLS=3 WATCH_HEARTBEAT_STALE_SECS=180 WATCH_ATTENTION_IGNORE_HEALTH=slow "*"watch-run.sh rid completed\,failed\,cancelled 0 6"*) ;; *) fail "REARM line wrong: $out";; esac

# 10. the acked episode no longer fires (polls to ELAPSED), a NEW episode still does
reset running stalled "" '[]'
echo "2026-10-09T05:03:06Z" > "$WORK/since"
rc=0; out=$(WATCH_ATTENTION_ACK=stalled@2026-10-09T05:03:06Z run) || rc=$?
[ "$rc" -eq 3 ] || fail "acked episode should expire: $rc: $out"
case "$out" in *ELAPSED*) ;; *) fail "acked episode should poll to ELAPSED: $out";; esac
echo "2026-10-09T06:00:00Z" > "$WORK/since"
rc=0; out=$(WATCH_ATTENTION_ACK=stalled@2026-10-09T05:03:06Z run) || rc=$?
[ "$rc" -eq 4 ] || fail "new episode: want exit 4, got $rc: $out"
case "$out" in *"REARM=WATCH_ATTENTION_ACK=stalled@2026-10-09T05:03:06Z\,stalled@2026-10-09T06:00:00Z "*) ;; *) fail "REARM should accumulate acks: $out";; esac

# 10b. executing the emitted REARM keeps non-default WATCH_* settings
reset running looping "" '[]'
echo "2026-10-09T07:00:00Z" > "$WORK/since"
rc=0; out=$(WATCH_ATTENTION_POLLS=2 WATCH_HEARTBEAT_STALE_SECS=999 WATCH_ATTENTION_IGNORE_HEALTH=slow,approval_idle run) || rc=$?
[ "$rc" -eq 4 ] || fail "looping episode: want exit 4, got $rc: $out"
case "$out" in *"consecutive_polls=2"*) ;; *) fail "polls override ignored: $out";; esac
rearm=$(printf '%s\n' "$out" | sed -n 's/^REARM=//p')
case "$rearm" in *"WATCH_ATTENTION_POLLS=2 WATCH_HEARTBEAT_STALE_SECS=999 "*) ;; *) fail "REARM dropped overrides: $rearm";; esac
reset running stalled "" '[]'
echo "2026-10-09T08:00:00Z" > "$WORK/since"
rc=0; out=$(PATH="$WORK/bin:$PATH" bash -c "$rearm" 2>/dev/null) || rc=$?
[ "$rc" -eq 4 ] || fail "executed REARM: want exit 4 on new episode, got $rc: $out"
case "$out" in *"stale after 999s) consecutive_polls=2"*"WATCH_ATTENTION_IGNORE_HEALTH=slow\\,approval_idle "*) ;; *) fail "executed REARM lost overrides: $out";; esac

# 11. a stale heartbeat is never acked: it still fires under an ack, and REARM adds no episode
reset running ok w1 "[{\"id\":\"w1\",\"status\":\"online\",\"last_heartbeat_at\":\"$old\"}]"
rc=0; out=$(WATCH_ATTENTION_ACK=stalled@x run) || rc=$?
[ "$rc" -eq 4 ] || fail "stale heartbeat under ack: want exit 4, got $rc: $out"
case "$out" in *"REARM=WATCH_ATTENTION_ACK=stalled@x "*) ;; *) fail "heartbeat REARM must keep only prior acks: $out";; esac
case "$out" in *"RESULT=attention") ;; *) fail "attention result missing: $out";; esac

# Unreadable status is not a terminal stop, even when the stop set is defaulted.
reset "" ok "" '[]'
rc=0; out=$(PATH="$WORK/bin:$PATH" WATCH_ATTENTION_POLLS=0 bash "$SCRIPT" rid "" 0 1) || rc=$?
[ "$rc" -eq 3 ] || fail "unreadable status must expire, got $rc: $out"
case "$out" in *"RESULT=elapsed") ;; *) fail "unknown status expiry missing: $out";; esac

# 12. recovery_wait + worker_requeue_exhausted always stops (exit 0), even outside the stop set
#     and with the attention check disabled: it never resumes without an owner decision.
reset recovery_wait ok "" '[]'
echo worker_requeue_exhausted > "$WORK/cause"
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 0 ] || fail "requeue exhausted: want exit 0, got $rc: $out"
case "$out" in *"STOP=recovery_wait:worker_requeue_exhausted"*"owner decision"*) ;; *) fail "requeue-exhausted stop line missing: $out";; esac
case "$out" in *"RESULT=stop:recovery_wait") ;; *) fail "requeue-exhausted result missing: $out";; esac

# 12b. reached after running polls, with the attention check on
reset "$(printf 'running\nrunning\nrecovery_wait')" ok "" '[]'
echo worker_requeue_exhausted > "$WORK/cause"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 0 ] || fail "requeue exhausted after running: want exit 0, got $rc: $out"
case "$out" in *"status=recovery_wait"*"STOP=recovery_wait:worker_requeue_exhausted"*) ;; *) fail "transition stop missing: $out";; esac

# 12c. an explicit stop set naming recovery_wait still gets the cause-specific stop and guidance
reset recovery_wait ok "" '[]'
echo worker_requeue_exhausted > "$WORK/cause"
rc=0; out=$(PATH="$WORK/bin:$PATH" bash "$SCRIPT" rid completed,failed,cancelled,recovery_wait 0 6 2>/dev/null) || rc=$?
[ "$rc" -eq 0 ] || fail "explicit recovery_wait stop set: want exit 0, got $rc: $out"
case "$out" in *"STOP=recovery_wait:worker_requeue_exhausted"*"owner decision"*) ;; *) fail "explicit stop set lost the cause-specific stop: $out";; esac

# 12d. an owner-held retained_recovery_exhausted park (NULL retry stamp, #3495) always stops too
reset recovery_wait ok "" '[]'
echo retained_recovery_exhausted > "$WORK/cause"
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 0 ] || fail "held retained park: want exit 0, got $rc: $out"
case "$out" in *"STOP=recovery_wait:retained_recovery_exhausted"*"owner decision"*"RESULT=stop:recovery_wait") ;; *) fail "held retained stop missing: $out";; esac

# 12e. a stamped retained_recovery_exhausted park is an automatic retry: keep polling to ELAPSED
reset recovery_wait ok "" '[]'
echo retained_recovery_exhausted > "$WORK/cause"
echo 2026-10-27T03:00:00Z > "$WORK/retry"
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 3 ] || fail "timed retained park should expire: $rc: $out"
case "$out" in *STOP=*) fail "timed retained park stopped: $out";; esac

# 12e2. a running run that later parks owner-held on codex_idle_stall (NULL stamp) stops there;
#       a stamped codex_idle_stall park is a scheduled retry and keeps polling.
reset "$(printf 'running\nrunning\nrecovery_wait')" ok "" '[]'
echo codex_idle_stall > "$WORK/cause"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 0 ] || fail "held codex_idle_stall: want exit 0, got $rc: $out"
case "$out" in *"status=running"*"STOP=recovery_wait:codex_idle_stall"*"owner decision"*"RESULT=stop:recovery_wait") ;; *) fail "held codex_idle_stall stop missing: $out";; esac
reset "$(printf 'running\nrecovery_wait')" ok "" '[]'
echo codex_idle_stall > "$WORK/cause"
echo 2026-10-27T03:00:00Z > "$WORK/retry"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 3 ] || fail "timed codex_idle_stall park should expire: $rc: $out"
case "$out" in *STOP=*) fail "timed codex_idle_stall park stopped: $out";; esac

# 12f. only an explicit null stamp is a hold: an omitted, empty or false stamp keeps polling
for v in OMIT EMPTY FALSE; do
  reset recovery_wait ok "" '[]'
  echo retained_recovery_exhausted > "$WORK/cause"
  echo "$v" > "$WORK/retry"
  rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
  [ "$rc" -eq 3 ] || fail "retained park with $v stamp should expire: $rc: $out"
  case "$out" in *STOP=*) fail "retained park with $v stamp stopped: $out";; esac
done

# Adoption refusal always stops once, including inconsistent or absent retry timing.
for v in NULL 2099-01-02T03:04:05Z OMIT FALSE; do
  reset recovery_wait stalled "" '[]'
  echo retained_recovery_adoption_failed > "$WORK/cause"
  [ "$v" = NULL ] || echo "$v" > "$WORK/retry"
  rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
  [ "$rc" -eq 0 ] || fail "adoption $v: want exit 0, got $rc: $out"
  case "$out" in *"STOP=recovery_wait:retained_recovery_adoption_failed"*"owner decision"*"integrity hold"*"remediation record refused source use"*"local work and custody preserved"*"no automatic retry"*"RESULT=stop:recovery_wait") ;; *) fail "adoption guidance missing: $out";; esac
  [ "$(cat "$WORK/poll")" -eq 1 ] || fail "adoption hold polled again"
done

# Unwitnessed continuation: owner decision regardless of retry timing; not an integrity refusal.
for v in NULL 2099-01-02T03:04:05Z OMIT FALSE; do
  reset recovery_wait stalled "" '[]'
  echo retained_continuation_unwitnessed > "$WORK/cause"
  [ "$v" = NULL ] || echo "$v" > "$WORK/retry"
  rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
  [ "$rc" -eq 0 ] || fail "unwitnessed $v: want exit 0, got $rc: $out"
  case "$out" in *"STOP=recovery_wait:retained_continuation_unwitnessed"*"owner decision"*"never witnessed"*"local work and custody preserved"*"no automatic retry"*"RESULT=stop:recovery_wait") ;; *) fail "unwitnessed guidance missing: $out";; esac
  case "$out" in *integrity*) fail "unwitnessed must not claim integrity: $out";; esac
  [ "$(cat "$WORK/poll")" -eq 1 ] || fail "unwitnessed hold polled again"
done

# Every memory-pressure park requires an owner decision, regardless of remaining
# interventions or DTO shape, attention checks, or whether recovery_wait is in the stop set.
for memory in '{"used":3,"max":3,"remaining":0}' '{"used":2,"max":3,"remaining":1}' OMIT null false '"bad"' '[]' '{}' \
  '{"remaining":null}' '{"remaining":"1"}' '{"remaining":true}' '{"remaining":-1}' '{"remaining":0.5}'; do
  reset recovery_wait ok "" '[]'
  echo worker_memory_pressure > "$WORK/cause"
  printf '%s\n' "$memory" > "$WORK/memory"
  rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
  [ "$rc" -eq 0 ] || fail "owner-held memory park ($memory): want exit 0, got $rc: $out"
  case "$out" in *"STOP=recovery_wait:worker_memory_pressure"*"back up"*"owner"*"resume or cancel"*"RESULT=stop:recovery_wait") ;; *) fail "memory owner guidance missing ($memory): $out";; esac
done

# Transition detection and explicit stop sets retain the cause-specific guidance.
reset "$(printf 'running\nrecovery_wait')" ok "" '[]'
echo worker_memory_pressure > "$WORK/cause"
echo '{"used":3,"max":3,"remaining":0}' > "$WORK/memory"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 0 ] || fail "memory park after running: want exit 0, got $rc: $out"
case "$out" in *"status=recovery_wait"*"STOP=recovery_wait:worker_memory_pressure"*) ;; *) fail "memory transition missing: $out";; esac
reset recovery_wait ok "" '[]'
echo worker_memory_pressure > "$WORK/cause"
echo '{"remaining":0}' > "$WORK/memory"
rc=0; out=$(PATH="$WORK/bin:$PATH" bash "$SCRIPT" rid completed,recovery_wait 0 2) || rc=$?
[ "$rc" -eq 0 ] || fail "explicit memory stop: want exit 0, got $rc: $out"
case "$out" in *"STOP=recovery_wait:worker_memory_pressure"*"resume or cancel"*) ;; *) fail "explicit memory stop lost guidance: $out";; esac

# 12b. anthropic_spend_limit (#3767) always stops as an owner decision, in the default and an explicit stop set
reset recovery_wait ok "" '[]'
echo anthropic_spend_limit > "$WORK/cause"
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 0 ] || fail "spend-limit park: want exit 0, got $rc: $out"
case "$out" in *"STOP=recovery_wait:anthropic_spend_limit"*"resume"*"set-token"*"RESULT=stop:recovery_wait") ;; *) fail "spend-limit stop missing: $out";; esac
rc=0; out=$(PATH="$WORK/bin:$PATH" bash "$SCRIPT" rid completed 0 2) || rc=$?
[ "$rc" -eq 0 ] || fail "spend-limit park outside stop set: want exit 0, got $rc: $out"
case "$out" in *"STOP=recovery_wait:anthropic_spend_limit"*) ;; *) fail "spend-limit outside stop set: $out";; esac

# 12c. a stale anthropic_spend_limit cause on a run that is no longer recovery_wait (set-token re-queued
#      it) must not stop the poller: the cause is only read while the status is recovery_wait
reset queued ok "" '[]'
echo anthropic_spend_limit > "$WORK/cause"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 3 ] || fail "queued run with stale spend-limit cause should keep polling to ELAPSED: $rc: $out"
case "$out" in *STOP=*) fail "queued run with stale spend-limit cause stopped: $out";; esac

# 13. any other recovery_wait cause keeps its existing behaviour: keep polling to ELAPSED
reset recovery_wait ok "" '[]'
echo provider_outage > "$WORK/cause"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 3 ] || fail "timed recovery_wait should expire: $rc: $out"
case "$out" in *STOP=*) fail "timed recovery_wait stopped: $out";; esac

# 13b. an owner-held provider gateway limit_wait (null retry_not_before) always stops; a stamped one keeps polling
reset limit_wait ok "" '[]'
echo provider_gateway_limit > "$WORK/rlt"
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 0 ] || fail "owner-held gateway limit_wait: want exit 0, got $rc: $out"
case "$out" in *"STOP=limit_wait:provider_gateway_limit"*"RESULT=stop:limit_wait") ;; *) fail "gateway limit_wait stop missing: $out";; esac
echo 2099-01-01T00:00:00Z > "$WORK/nb"
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 3 ] || fail "stamped gateway limit_wait should keep polling to ELAPSED: $rc: $out"
rm -f "$WORK/rlt" "$WORK/nb"; echo five_hour > "$WORK/rlt"
rc=0; out=$(WATCH_ATTENTION_POLLS=0 run) || rc=$?
[ "$rc" -eq 3 ] || fail "vendor limit_wait should keep polling to ELAPSED: $rc: $out"

# 14. paused always stops (exit 0) with its hold_reason, even outside the stop set:
#     a paused run never resumes on its own (#3304/#3303 parks sat unseen behind a terminal-only watch).
reset "$(printf 'running\npaused')" ok "" '[]'
echo budget_exhausted > "$WORK/hold"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 0 ] || fail "paused: want exit 0, got $rc: $out"
case "$out" in *"status=paused"*"STOP=paused"*"hold_reason=budget_exhausted"*) ;; *) fail "paused stop line missing: $out";; esac
case "$out" in *"RESULT=stop:paused") ;; *) fail "paused result missing: $out";; esac

# 14a. rearm.sh's relaunch stop set stops at awaiting_followup (an interactive run parked for
#      its owner), which watch-run.sh does not stop on by itself.
reset "$(printf 'running\nawaiting_followup')" ok "" '[]'
rc=0; out=$(PATH="$WORK/bin:$PATH" bash "$SCRIPT" rid completed,failed,cancelled,awaiting_approval,awaiting_input,paused,awaiting_followup 0 6) || rc=$?
[ "$rc" -eq 0 ] || fail "awaiting_followup: want exit 0, got $rc: $out"
case "$out" in *"RESULT=stop:awaiting_followup") ;; *) fail "awaiting_followup result missing: $out";; esac

# 14c. rearm.sh's re-plan relaunch (min-plan-seq = the newest plan when the lead began
#      re-planning) stays through the old gate and stops only once the revised plan exists.
reset awaiting_approval ok "" '[]'
printf '%s\n' '{"seq":5,"kind":"plan"}' '{"seq":5,"kind":"plan"}' '{"seq":5,"kind":"plan"}' '{"seq":9,"kind":"plan"}' > "$WORK/planlog"
rc=0; out=$(PATH="$WORK/bin:$PATH" bash "$SCRIPT" rid completed,failed,cancelled,awaiting_approval,awaiting_input,paused,awaiting_followup 0 10 5) || rc=$?
[ "$rc" -eq 0 ] || fail "re-plan watch: want exit 0, got $rc: $out"
case "$out" in *"STOP=awaiting_approval (revised plan seq=9 > 5)"*"RESULT=stop:awaiting_approval") ;; *) fail "re-plan watch stopped on the old gate: $out";; esac
[ "$(cat "$WORK/planlog.n")" -eq 4 ] || fail "re-plan watch did not poll through the old gate: reads=$(cat "$WORK/planlog.n") $out"

# 14d. the race: the revised plan (9) already exists when the watcher starts with rearm.sh's
#      plan_revising watermark (6): it stops at once on plan 9, never ignoring it.
reset awaiting_approval ok "" '[]'
printf '%s\n' '{"seq":5,"kind":"plan"}' '{"seq":6,"kind":"plan_revising"}' '{"seq":9,"kind":"plan"}' > "$WORK/logs"
rc=0; out=$(PATH="$WORK/bin:$PATH" bash "$SCRIPT" rid completed,failed,cancelled,awaiting_approval,awaiting_input,paused,awaiting_followup 0 3 6) || rc=$?
[ "$rc" -eq 0 ] || fail "race watch: want exit 0, got $rc: $out"
case "$out" in *"STOP=awaiting_approval (revised plan seq=9 > 6)"*) ;; *) fail "race watch missed plan 9: $out";; esac

# 14b. the defaulted stop set stops on paused too
reset paused ok "" '[]'
rc=0; out=$(PATH="$WORK/bin:$PATH" WATCH_ATTENTION_POLLS=0 bash "$SCRIPT" rid "" 0 3) || rc=$?
[ "$rc" -eq 0 ] || fail "default stop set paused: want exit 0, got $rc: $out"
case "$out" in *"hold_reason=unknown"*"RESULT=stop:paused") ;; *) fail "default paused stop missing: $out";; esac

# 15. a persistent data_volume_full park (a counted disk park) -> exit 4, with the park count in the
#     evidence and the park episode in REARM: an unattended loop of disk parks must not pass silently.
reset recovery_wait ok "" '[]'
echo data_volume_full > "$WORK/cause"; echo 2 > "$WORK/parks"
rc=0; out=$(run) || rc=$?
[ "$rc" -eq 4 ] || fail "disk park: want exit 4, got $rc: $out"
case "$out" in *STOP=needs_attention*"recovery_wait_cause=data_volume_full disk_park_count=2"*) ;; *) fail "disk park evidence missing: $out";; esac
case "$out" in *"REARM=WATCH_ATTENTION_ACK=data_volume_full@park2 "*) ;; *) fail "disk park episode missing from REARM: $out";; esac

# 15b. the acked park keeps polling to ELAPSED
reset recovery_wait ok "" '[]'
echo data_volume_full > "$WORK/cause"; echo 2 > "$WORK/parks"
rc=0; out=$(PATH="$WORK/bin:$PATH" WATCH_ATTENTION_ACK=data_volume_full@park2 bash "$SCRIPT" rid completed,failed,cancelled 0 6 2>/dev/null) || rc=$?
[ "$rc" -eq 3 ] || fail "acked disk park should expire: $rc: $out"

# 15c. a NEW park after the acked one alerts again
reset recovery_wait ok "" '[]'
echo data_volume_full > "$WORK/cause"; printf '2\n3\n' > "$WORK/parks"
rc=0; out=$(PATH="$WORK/bin:$PATH" WATCH_ATTENTION_ACK=data_volume_full@park2 bash "$SCRIPT" rid completed,failed,cancelled 0 6 2>/dev/null) || rc=$?
[ "$rc" -eq 4 ] || fail "new disk park: want exit 4, got $rc: $out"
case "$out" in *"disk_park_count=3"*) ;; *) fail "new park evidence missing: $out";; esac

# 16. min-question-seq: only a newest question positively equal to the answered seq keeps
#     polling; a newer, missing, unreadable or lower seq stops; attention checks still run.
qrun() { PATH="$WORK/bin:$PATH" WATCH_ATTENTION_POLLS="${QPOLLS:-0}" bash "$SCRIPT" rid "" 0 4 "" "$1" 2>/dev/null; }
qstop() { # qstop DESC LOGS-or-"-" -> must stop at awaiting_input with exit 0
  reset awaiting_input ok "" '[]'
  [ "$2" = - ] || printf '%s' "$2" > "$WORK/logs"
  rc=0; out=$(qrun 5) || rc=$?
  [ "$rc" -eq 0 ] || fail "$1: want exit 0, got $rc: $out"
  case "$out" in *"STOP=awaiting_input"*"RESULT=stop:awaiting_input") ;; *) fail "$1: stop missing: $out";; esac
}
reset "$(printf 'awaiting_input\nrunning')" ok "" '[]'
printf '%s\n' '{"seq":5,"kind":"question"}' '{"seq":9,"kind":"text"}' > "$WORK/logs"
rc=0; out=$(qrun 5) || rc=$?
[ "$rc" -eq 3 ] || fail "answered question: want exit 3, got $rc: $out"
case "$out" in *STOP=*) fail "answered question stopped the watch: $out";; esac
qstop "newer question" "$(printf '%s\n' '{"seq":5,"kind":"question"}' '{"seq":12,"kind":"question"}')"
case "$out" in *"newest question seq=12, answered=5"*) ;; *) fail "newer question evidence missing: $out";; esac
qstop "unreadable logs" -
qstop "empty logs" ""
qstop "text-only logs" '{"seq":9,"kind":"text"}'
qstop "question without seq" '{"kind":"question"}'
qstop "regressed question seq" '{"seq":3,"kind":"question"}'
qstop "answered plus seq-less question" "$(printf '%s\n' '{"seq":5,"kind":"question"}' '{"kind":"question"}')"
qstop "answered plus string seq" "$(printf '%s\n' '{"seq":5,"kind":"question"}' '{"seq":"12","kind":"question"}')"
qstop "answered plus fractional seq" "$(printf '%s\n' '{"seq":5,"kind":"question"}' '{"seq":4.5,"kind":"question"}')"
reset awaiting_input stalled "" '[]'
printf '%s\n' '{"seq":5,"kind":"question"}' > "$WORK/logs"
rc=0; out=$(QPOLLS=3 qrun 5) || rc=$?
[ "$rc" -eq 4 ] || fail "answered question + stalled health: want exit 4, got $rc: $out"
case "$out" in *STOP=needs_attention*) ;; *) fail "attention skipped on answered question: $out";; esac
case "$out" in *"REARM="*" '' 5"*) ;; *) fail "REARM lost min-question-seq: $out";; esac

# 12. publication_withheld never clears by itself: its ack expires after WATCH_WITHHELD_ACK_MAX_SECS
#     (default 1800s) of this watch, then stops again with ack_expired=1. A fake clock advances
#     STEP seconds per `date +%s` call; other date calls pass through.
mkdir -p "$WORK/clockbin"
cat > "$WORK/clockbin/date" <<'CLOCK'
#!/usr/bin/env bash
if [ "$*" = "+%s" ]; then
  n=$(cat "$WORK/clock"); printf '%s\n' "$n"; echo $(( n + $(cat "$WORK/clock_step") )) > "$WORK/clock"
else
  PATH="${PATH#"$WORK/clockbin:"}" exec date "$@"
fi
CLOCK
chmod +x "$WORK/clockbin/date"
clock() { echo 1000000 > "$WORK/clock"; echo "$1" > "$WORK/clock_step"; }
crun() { PATH="$WORK/clockbin:$WORK/bin:$PATH" bash "$SCRIPT" rid completed,failed,cancelled 0 "${1:-6}" 2>/dev/null; }
W=publication_withheld@2026-11-28T21:43:30Z
wreset() { reset running publication_withheld "" '[]'; echo "2026-11-28T21:43:30Z" > "$WORK/since"; }

# 12a. acked withheld past the default window -> exit 4, ack_expired, REARM keeps one ack and the setting
wreset; clock 1000
rc=0; out=$(WATCH_ATTENTION_ACK=$W crun) || rc=$?
[ "$rc" -eq 4 ] || fail "expired withheld ack: want exit 4, got $rc: $out"
case "$out" in *STOP=needs_attention*"health=publication_withheld"*"ack_expired=1"*) ;; *) fail "ack_expired evidence missing: $out";; esac
rearm=$(printf '%s\n' "$out" | sed -n 's/^REARM=//p')
case "$rearm" in "WATCH_ATTENTION_ACK=publication_withheld@2026-11-28T21:43:30Z WATCH_ATTENTION_POLLS=3 WATCH_HEARTBEAT_STALE_SECS=180 WATCH_ATTENTION_IGNORE_HEALTH=slow WATCH_WITHHELD_ACK_MAX_SECS=1800 "*) ;; *) fail "REARM after expiry wrong (duplicate ack or lost setting): $rearm";; esac

# 12b. executing that REARM starts a fresh window: quiet until 1800s of the NEW watch, then stops again.
#      At 500s per clock read the window ends on poll 4, so the 3-poll threshold stops on poll 6,
#      not on poll 3 (which a window carried over from the first watch or from health_since would give).
wreset; clock 500
rc=0; out=$(PATH="$WORK/clockbin:$WORK/bin:$PATH" bash -c "$rearm" 2>/dev/null) || rc=$?
[ "$rc" -eq 4 ] || fail "re-armed expired ack: want exit 4, got $rc: $out"
case "$out" in *"ack_expired=1"*) ;; *) fail "re-armed stop lacks ack_expired: $out";; esac
[ "$(cat "$WORK/poll")" -eq 6 ] || fail "re-armed watch should stay quiet for the new window, stopped at poll $(cat "$WORK/poll")"

# 12c. inside the window the acked withheld episode keeps polling
wreset; clock 1
rc=0; out=$(WATCH_ATTENTION_ACK=$W crun) || rc=$?
[ "$rc" -eq 3 ] || fail "withheld ack inside window: want exit 3, got $rc: $out"

# 12d. other acked health never expires
reset running stalled "" '[]'; echo "2026-10-09T05:03:06Z" > "$WORK/since"; clock 1000
rc=0; out=$(WATCH_ATTENTION_ACK=stalled@2026-10-09T05:03:06Z crun) || rc=$?
[ "$rc" -eq 3 ] || fail "acked stalled must not expire: want exit 3, got $rc: $out"

# 12e. WATCH_WITHHELD_ACK_MAX_SECS=0 disables expiry; a non-integer value refuses to start
wreset; clock 1000
rc=0; out=$(WATCH_ATTENTION_ACK=$W WATCH_WITHHELD_ACK_MAX_SECS=0 crun) || rc=$?
[ "$rc" -eq 3 ] || fail "disabled expiry: want exit 3, got $rc: $out"
wreset; clock 1
rc=0; out=$(WATCH_ATTENTION_ACK=$W WATCH_WITHHELD_ACK_MAX_SECS=30m crun) || rc=$?
[ "$rc" -eq 2 ] || fail "bad WATCH_WITHHELD_ACK_MAX_SECS: want exit 2, got $rc: $out"

# 12g. the expiry marker is per poll: an expired withheld poll, then ok, then a NEW stalled
#      episode must stop without ack_expired (that episode was never acked)
reset running "$(printf 'publication_withheld\nok\nstalled\nstalled\nstalled\nstalled')" "" '[]'
echo "2026-11-28T21:43:30Z" > "$WORK/since"; clock 2000
rc=0; out=$(WATCH_ATTENTION_ACK=$W crun) || rc=$?
[ "$rc" -eq 4 ] || fail "withheld then stalled: want exit 4, got $rc: $out"
case "$out" in *"health=stalled"*) ;; *) fail "stalled evidence missing: $out";; esac
case "$out" in *ack_expired*) fail "ack_expired leaked onto an unacked episode: $out";; esac
wreset; clock 1
rc=0; out=$(WATCH_ATTENTION_ACK=$W WATCH_WITHHELD_ACK_MAX_SECS=99999999999999999999 crun) || rc=$?
[ "$rc" -eq 2 ] || fail "out-of-range WATCH_WITHHELD_ACK_MAX_SECS: want exit 2, got $rc: $out"

# 12f. an override is honoured and carried in REARM
wreset; clock 100
rc=0; out=$(WATCH_ATTENTION_ACK=$W WATCH_WITHHELD_ACK_MAX_SECS=150 crun) || rc=$?
[ "$rc" -eq 4 ] || fail "override window: want exit 4, got $rc: $out"
case "$out" in *"WATCH_WITHHELD_ACK_MAX_SECS=150 "*) ;; *) fail "REARM lost override: $out";; esac

echo "PASS: watch-run attention stop"
