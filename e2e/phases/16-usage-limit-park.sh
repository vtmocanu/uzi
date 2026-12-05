# shellcheck shell=bash
# phase:    usage-limit-park
# title:    PRD #35: opt-in park -> sweeper promotes -> resume SKIPS the gate -> completes
# critical: no
# lane:     gitlab
# executor: any
# requires: UZI_WORKER_TOKEN
# provides: -
# handoff:  -
# mutates:  stub compose:agent recreated with fast recovery retry spacing before the limit-park runs
# restores: prior recovery timing environment and worker recreation on success/failure (stub only); holds created by the restore recreate are left to the driver boundary
# =============================================================================
# PRD #35 M6: the usage-limit park, end to end
# =============================================================================
# The park path is unreachable here without a real exhausted subscription, so the
# stub carries UZI_STUB_LIMIT (agent/src/executor.ts) and dies on a simulated limit.
# It fires ONLY on the first attempt, keyed on plan_approved, which is what makes the
# recovery half expressible rather than just the park.
#
# THE CLOCK IS THE SERVER'S, NOT THE TEST'S. retry_not_before is floored at
# `now + jitter` with jitter 60-180s (limitwait.go), so a park here really does wait
# out the server's own computed minimum. Nothing is stubbed away and no test knob
# shortens it — the stub only reports a NEAR-FUTURE reset, which selects the
# reported-reset branch instead of the 15m exponential fallback. (The stub-only
# UZI_E2E_RECOVERY_FAST_REDRIVE knob exported below changes only the WORKER's recovery
# retry spacing, never the park clock.)
#
# 🔴 PLACEMENT IS LOAD-BEARING: this block needs the LIVE agent container, so it must
# stay AHEAD of the PRD #104 binding phase, which `compose stop`s the agent and never
# restarts it (see that phase's own note). Written at the END of the file first, and
# every scenario died on its very first assertion — `wait_status "$RUN_LW"
# awaiting_approval` timed out with the run still `queued`, because no worker was left
# to claim it (measured 2026-07-28; the harness burned 579s reaching that point). The
# symptom, a run sitting in `queued` forever, reads exactly like a credential fault
# resetting it out of `claimed` — so it points away from its cause. It had never been
# claimed at all.
#
# It also must not be the phase IMMEDIATELY BEFORE PRD #95's steer-queue leg (see the
# PRD #97 M2 placement note below, which owns that constraint) — this block ends with
# a freshly-freed warm worker, exactly the condition that phase is sensitive to. Here,
# M2 sits between them and absorbs it.
#
# Under the stub this phase now recreates the agent first (fast recovery retry spacing,
# restored on exit), so phase 17 starts on a freshly recreated agent, not on the one the
# earlier phases left running.

# secs_until RUN_JSON FIELD — whole seconds from now until .run.<FIELD>, floored.
#
# The `sub` is not defensive tidying, it is required. jq's `fromdate` is exactly
# strptime("%Y-%m-%dT%H:%M:%SZ") and REJECTS fractional seconds — it does not truncate
# them, it errors the whole filter out: `jq: error (at <stdin>:1): date
# "2026-07-27T22:17:57.70053Z" does not match format "%Y-%m-%dT%H:%M:%SZ"`, observed
# 2026-07-28 on this very field. And it fails INTERMITTENTLY by nature: Go marshals
# RFC3339Nano with trailing zeros stripped, so a stamp landing on a whole second
# carries no fraction and parses fine. A version of this that passed once proves
# nothing. Same trap the PRD #95 steer-margin print documents ~500 lines below, which
# needs sub-second resolution and so reassembles the milliseconds; here whole seconds
# are the unit of every assertion, so dropping the fraction is exact enough.
secs_until() {
  printf '%s' "$1" \
    | jq -r --arg f "$2" '((.run[$f] | sub("\\.[0-9]+";"") | fromdate) - now) | floor'
}

# --- stub-only: fast recovery retry spacing + bounded custody-hold observation ----
# Test seams (read by e2e/lib.test.sh only; neither is on run-e2e's allowlist, like
# driver.sh's E2E_BOUNDARY_TIMEOUT, so a real run always uses the defaults):
#   E2E_USAGE_PARK_READY_TIMEOUT  worker readiness budget, seconds (default 40)
#   E2E_USAGE_PARK_HOLD_TIMEOUT   hold-closure budget, seconds (default 120)
# _usage_park_now is the clock the hold wait reads; the tests replace it.
_usage_park_now() {
  printf '%s' "$SECONDS"
}

# usage_park_stamp — the database's clock_timestamp(), bounded. Taken AFTER a recreate returns.
usage_park_stamp() {
  local ts
  ts="$(db_psql_rows "SELECT clock_timestamp()" 10)" || return 1
  [ -n "$ts" ] || return 1
  printf '%s' "$ts"
}

# usage_park_worker_ready TS — the bound worker row (USAGE_PARK_WORKER) is online and has
# heartbeated after TS and within the last 15s. One deadline covers every read, and each read
# is bounded by what is left of it. A fresh heartbeat on any other row does not count.
usage_park_worker_ready() {
  local ts="$1" budget="${E2E_USAGE_PARK_READY_TIMEOUT:-40}" start=$SECONDS rem out rc
  case "$budget" in '' | *[!0-9]*) budget=40 ;; esac
  budget=$((10#$budget))
  [ "$budget" -gt 0 ] || budget=40
  while :; do
    rem=$((budget - (SECONDS - start)))
    [ "$rem" -ge 1 ] || break
    rc=0
    out="$(db_psql_rows "SELECT COALESCE(last_heartbeat_at > '$ts'::timestamptz AND last_heartbeat_at > clock_timestamp() - interval '15 seconds', false) FROM workers WHERE id = '$USAGE_PARK_WORKER' AND status = 'online'" "$rem")" || rc=$?
    # A t counts only if the read returned inside the deadline.
    if [ "$rc" -eq 0 ] && [ "$out" = t ] && [ $((SECONDS - start)) -lt "$budget" ]; then return 0; fi
    sleep 1
  done
  fail "usage-limit-park: worker $USAGE_PARK_WORKER was not online with a heartbeat newer than $ts within ${budget}s"
}

# usage_park_pin_hold RUN — record the custody hold of the run's CURRENT claim generation while
# the run is parked (promotion is floored 60s out, so no new claim can have happened yet).
usage_park_pin_hold() {
  local rows n
  rows="$(db_psql_rows "SELECT h.id, h.generation, h.state FROM recovery_custody_holds h JOIN runs r ON r.id = h.run_id WHERE h.run_id = '$1' AND h.generation = r.claim_generation" 10)" \
    || fail "usage-limit-park: could not read the park-time custody hold of $1"
  n="$(printf '%s\n' "$rows" | awk 'NF' | wc -l | tr -d ' ')"
  [ "$n" = 1 ] || fail "usage-limit-park: want exactly one park-time custody hold for $1, read $n row(s)"
  IFS='|' read -r USAGE_PARK_PIN_HOLD USAGE_PARK_PIN_GEN USAGE_PARK_PIN_STATE <<< "$rows"
  case "$USAGE_PARK_PIN_GEN" in '' | *[!0-9]*) fail "usage-limit-park: park-time hold generation is not a number: $USAGE_PARK_PIN_GEN" ;; esac
  [ -n "$USAGE_PARK_PIN_HOLD" ] && [ "$((10#$USAGE_PARK_PIN_GEN))" -ge 1 ] \
    || fail "usage-limit-park: park-time hold row is not a generation >= 1 hold: $rows"
  pass "park-time custody hold of $1 pinned: $USAGE_PARK_PIN_HOLD generation $USAGE_PARK_PIN_GEN state $USAGE_PARK_PIN_STATE"
}

# usage_park_wait_holds_clear RUN — wait for the PINNED park-time hold to be released and for no
# other new hold of the owner to be open, within the budget (a sample counts only if it returns at
# elapsed <= budget-1, so real elapsed time stays under the budget). Never selects by current
# generation. On timeout: evidence, agent logs, then fail, all before the EXIT restore.
usage_park_wait_holds_clear() {
  local run="$1" budget="${E2E_USAGE_PARK_HOLD_TIMEOUT:-120}" sql start elapsed rem rc
  local sample="" last="" last_at="n/a" errs="" pinned others ev id hrun gen state rel fin d summary wrote
  case "$budget" in '' | *[!0-9]*) budget=120 ;; esac
  budget=$((10#$budget))
  [ "$budget" -gt 0 ] || budget=120
  sql="SELECT h.id, h.run_id, h.generation, h.state, COALESCE(floor(extract(epoch FROM h.released_at))::bigint::text, ''), COALESCE(floor(extract(epoch FROM r.finished_at))::bigint::text, '') FROM recovery_custody_holds h JOIN runs r ON r.id = h.run_id WHERE h.run_id = '$run' OR (h.user_id = '$USAGE_PARK_OWNER' AND h.created_at >= '$USAGE_PARK_START_TS'::timestamptz) OR (h.user_id = '$USAGE_PARK_OWNER' AND h.state = 'open' AND h.id NOT IN ($USAGE_PARK_BASELINE_IDS)) ORDER BY h.created_at, h.id"
  start="$(_usage_park_now)"
  while :; do
    elapsed=$(($(_usage_park_now) - start))
    rem=$((budget - 1 - elapsed))
    [ "$rem" -ge 1 ] || break
    rc=0
    sample="$(db_psql_rows "$sql" "$rem")" || rc=$?
    elapsed=$(($(_usage_park_now) - start))
    if [ "$rc" -ne 0 ]; then
      errs="${errs}read failed rc=$rc at elapsed ${elapsed}s"$'\n'
    elif [ "$elapsed" -gt $((budget - 1)) ]; then
      errs="${errs}sample returned at elapsed ${elapsed}s, past the cutoff, discarded"$'\n'
    else
      last="$sample"
      last_at="$elapsed"
      pinned="$(printf '%s\n' "$sample" | awk -F'|' -v pin="$USAGE_PARK_PIN_HOLD" '$1 == pin && $4 == "released" && $5 != "" { n++ } END { print n + 0 }')"
      others="$(printf '%s\n' "$sample" | awk -F'|' -v pin="$USAGE_PARK_PIN_HOLD" '$1 != pin && $4 == "open" { n++ } END { print n + 0 }')"
      if [ "$pinned" = 1 ] && [ "$others" = 0 ]; then
        while IFS='|' read -r id hrun gen state rel fin; do
          [ -n "$id" ] || continue
          d=n/a
          if [ -n "$rel" ] && [ -n "$fin" ]; then d="$((rel - fin))s after its run finished"; fi
          echo "  hold $id (run $hrun, generation $gen, $state): completion-to-closure $d"
        done <<< "$sample"
        pass "custody holds clear: pinned park-time hold $USAGE_PARK_PIN_HOLD released, no other new open hold (waited ${elapsed}s of ${budget}s)"
        return 0
      fi
    fi
    sleep 1
  done
  elapsed=$(($(_usage_park_now) - start))
  # NOT artifacts/16-usage-limit-park/: that name would make the driver skip its FAIL dump.
  ev="$RUNROOT/artifacts/usage-limit-park-hold-wait"
  summary="$(
    printf 'reason: the pinned hold was not released with no other new open hold in a valid in-cutoff sample\n'
    printf 'run: %s\npinned hold: %s (generation %s, state at park %s)\n' "$run" "$USAGE_PARK_PIN_HOLD" "$USAGE_PARK_PIN_GEN" "${USAGE_PARK_PIN_STATE:-}"
    printf 'deadline: %ss (samples count through elapsed %ss)\nelapsed: %ss\nlast valid sample at elapsed: %s\n' "$budget" "$((budget - 1))" "$elapsed" "$last_at"
    printf 'last valid sample:\n%s\nread errors:\n%s' "$last" "$errs"
  )"
  wrote=1
  if ! mkdir -p "$ev" 2>/dev/null || ! printf '%s\n' "$summary" > "$ev/summary.txt" 2>/dev/null || [ ! -s "$ev/summary.txt" ]; then
    wrote=0
    echo "usage-limit-park: ARTIFACT WRITE FAILED for $ev/summary.txt; the summary follows"
    printf '%s\n' "$summary"
  fi
  capture_agent_logs 16-usage-limit-park hold-wait-timeout
  if [ "$wrote" = 1 ]; then
    fail "usage-limit-park: the pinned custody hold ${USAGE_PARK_PIN_HOLD} was not released, or another new hold stayed open, within ${budget}s (elapsed ${elapsed}s; evidence in artifacts/usage-limit-park-hold-wait/)"
  fi
  fail "usage-limit-park: the pinned custody hold ${USAGE_PARK_PIN_HOLD} was not released, or another new hold stayed open, within ${budget}s (elapsed ${elapsed}s; the artifact write failed, summary printed above)"
}

# usage_park_restore — EXIT trap. Restores the knob, recreates the worker and requires it to be
# ready again. The status is forced to 1 on any restore failure and never forced to 0.
usage_park_restore() {
  local status=$? ts=""
  trap - EXIT
  if [ "$USAGE_PARK_KNOB_WAS_SET" = x ]; then
    export UZI_E2E_RECOVERY_FAST_REDRIVE="$USAGE_PARK_KNOB_WAS"
  else
    unset UZI_E2E_RECOVERY_FAST_REDRIVE
  fi
  capture_agent_logs 16-usage-limit-park before-restore-recreate
  if ! "${COMPOSE[@]}" up -d --wait --no-deps --force-recreate agent >/dev/null; then
    echo 'usage-limit-park timing restore failed: worker recreation failed' >&2
    status=1
  elif ! ts="$(usage_park_stamp)"; then
    echo 'usage-limit-park timing restore failed: could not stamp the database clock' >&2
    status=1
  elif ! ( usage_park_worker_ready "$ts" ); then
    echo 'usage-limit-park timing restore failed: worker not ready after recreation' >&2
    status=1
  fi
  exit "$status"
}

if [ "$EXECUTOR" = stub ]; then
  # Owner id and the owner's open-hold baseline: holds already open now are not this phase's.
  USAGE_PARK_OWNER="$(db_psql_rows "SELECT id FROM users WHERE email='$ADMIN_EMAIL'" 10)" \
    || fail "usage-limit-park: could not read the owner id"
  [ -n "$USAGE_PARK_OWNER" ] && [ "$(printf '%s\n' "$USAGE_PARK_OWNER" | awk 'NF' | wc -l | tr -d ' ')" = 1 ] \
    || fail "usage-limit-park: owner id is not exactly one row: [$USAGE_PARK_OWNER]"
  USAGE_PARK_BASE_ROWS="$(db_psql_rows "SELECT id FROM recovery_custody_holds WHERE user_id = '$USAGE_PARK_OWNER' AND state = 'open' ORDER BY id" 10)" \
    || fail "usage-limit-park: could not read the owner's open-hold baseline"
  if printf '%s\n' "$USAGE_PARK_BASE_ROWS" | awk 'NF' | grep -qvxE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}'; then
    fail "usage-limit-park: open-hold baseline has a non-uuid row: [$USAGE_PARK_BASE_ROWS]"
  fi
  USAGE_PARK_BASELINE_IDS="$(printf '%s\n' "$USAGE_PARK_BASE_ROWS" | awk 'NF' | sed "s/.*/'&'/" | paste -sd, -)"
  [ -n "$USAGE_PARK_BASELINE_IDS" ] || USAGE_PARK_BASELINE_IDS="'00000000-0000-0000-0000-000000000000'"
  # Bind the single live worker: a fresh heartbeat on another row must never satisfy readiness.
  USAGE_PARK_WORKERS="$(db_psql_rows "SELECT id FROM workers WHERE status <> 'offline'" 10)" \
    || fail "usage-limit-park: could not read the worker rows"
  [ "$(printf '%s\n' "$USAGE_PARK_WORKERS" | awk 'NF' | wc -l | tr -d ' ')" = 1 ] \
    || fail "usage-limit-park: want exactly one non-offline worker row, read: [$USAGE_PARK_WORKERS]"
  USAGE_PARK_WORKER="$(printf '%s\n' "$USAGE_PARK_WORKERS" | awk 'NF')"
  case "$USAGE_PARK_WORKER" in *"'"*) fail "usage-limit-park: worker id carries a quote: $USAGE_PARK_WORKER" ;; esac

  # Holds the owner gets from here on, in any state, are this phase's to report.
  USAGE_PARK_START_TS="$(usage_park_stamp)" || fail "usage-limit-park: could not stamp the database clock at setup"

  USAGE_PARK_KNOB_WAS_SET="${UZI_E2E_RECOVERY_FAST_REDRIVE+x}"
  USAGE_PARK_KNOB_WAS="${UZI_E2E_RECOVERY_FAST_REDRIVE:-}"
  trap usage_park_restore EXIT
  export UZI_E2E_RECOVERY_FAST_REDRIVE=1
  capture_agent_logs 16-usage-limit-park before-fast-redrive-recreate
  "${COMPOSE[@]}" up -d --wait --no-deps --force-recreate agent >/dev/null || fail "usage-limit-park: fast recovery worker recreation failed"
  USAGE_PARK_TS="$(usage_park_stamp)" || fail "usage-limit-park: could not stamp the database clock after the recreate"
  usage_park_worker_ready "$USAGE_PARK_TS"
fi

say "PRD #35: opt-in park -> sweeper promotes -> resume SKIPS the gate -> completes"
apiput /api/me/wait-on-limit '{"enabled":true}' >/dev/null || fail "could not set the user's wait-on-limit default"
IID_LW="$(apipost "/api/repos/$REPO_ID/issues" \
  '{"title":"E2E limit park","description":"implements prds/4-agent-runtime-workers.md then hits UZI_STUB_LIMIT"}' | jq -r '.card.iid')"
RUN_LW="$(create_run "$REPO_ID" "$IID_LW")" || fail "limit-park run-create failed"
apiget "/api/runs/$RUN_LW" | jq -e '.run.wait_on_limit == true' >/dev/null \
  || fail "the run did not inherit the user's wait_on_limit default"
wait_status "$RUN_LW" awaiting_approval
apipost "/api/runs/$RUN_LW/inputs" '{"kind":"approve_plan","body":""}' >/dev/null
# The stub throws LimitReachedError after the gate, so the run parks rather than fails.
wait_status "$RUN_LW" limit_wait 120
# Pin the park-time hold now, before the promotion (floored 60s out) can claim again.
[ "$EXECUTOR" != stub ] || usage_park_pin_hold "$RUN_LW"
PARKED="$(apiget "/api/runs/$RUN_LW")"
echo "$PARKED" | jq -e '.run.rate_limit_type == "five_hour"' >/dev/null \
  || fail "parked run did not carry the allowlisted rate_limit_type (got $(echo "$PARKED" | jq -c .run.rate_limit_type))"
echo "$PARKED" | jq -e '.run.limit_wait_count == 1 and (.run.retry_not_before != null)' >/dev/null \
  || fail "parked run did not stamp limit_wait_count / retry_not_before"
# The server's own floor, observed rather than assumed: never sooner than 60s out.
PARK_S="$(secs_until "$PARKED" retry_not_before)"
[ "$PARK_S" -ge 55 ] || fail "retry_not_before is only ${PARK_S}s out; the 60s jitter floor did not apply"
pass "run parked at limit_wait (five_hour, attempt 1), promotion gated ${PARK_S}s out by the server's own jitter floor"

# The feed carries the STRUCTURED kind, not a status line with the facts in prose —
# M4 maps rate_limit_type through a known-value lookup, which prose cannot support.
apiget "/api/runs/$RUN_LW/messages" \
  | jq -e '[.messages[] | select(.kind == "limit_wait")] | length >= 1' >/dev/null \
  || fail "no structured limit_wait feed message"
pass "feed carries the structured limit_wait message"

# Now the recovery. The sweeper promotes once the clock passes; the resume must NOT
# stop at the gate again, which is the PRD's headline criterion.
wait_status "$RUN_LW" completed "$((PARK_S + 180))"
FINAL_LW="$(apiget "/api/runs/$RUN_LW")"
# 🔴 THE GATE-SKIP EVIDENCE. "It completed" is not evidence — a run that re-planned
# and re-gated would also complete, since the harness has no second approver but the
# stub self-approves nothing. What proves the skip is the worker's own feed line, and
# that the plan entered the gate exactly ONCE for this run.
apiget "/api/runs/$RUN_LW/messages" \
  | jq -e '[.messages[] | select(.payload.text // "" | test("skipping the planning turn"))] | length == 1' >/dev/null \
  || fail "the resume did not report skipping the planning turn and the gate"
# COUNTS GATE ENTRIES VIA kind='plan'. `runner.ts` emits exactly one such message as the
# FIRST line of gatePlan(), unconditionally and before any branch, so this count IS the
# number of gatePlan invocations: 1 for the original attempt, 2 if the resume re-gated.
#
# 🔴 It used to read `payload::text LIKE '%awaiting_approval%'`, which is not a weaker
# version of this — it is unmeasurable. `awaiting_approval` is a run STATUS, reported to
# the runs table via /state; it never appears in a run_messages payload. That query
# returned 0 on every run ever recorded here (7 of 7 checked), whether the run gated
# once, twice or never, so it could not discriminate the thing the comment above claims.
# It was also captured and never asserted, which is what hid it: the value only reached a
# `pass` string, so a phase printing "gate markers: 0" read as evidence for two sessions.
# Asserting the OLD query `= 1` would have reddened every green run; asserting it `= 0`
# would have pinned a constant. Both halves had to be fixed together — wiring up an
# assertion on the wrong column is how a vacuous check becomes a confidently wrong one.
# WHAT THIS CATCHES, stated narrowly because the obvious claim is wrong: it is NOT what
# catches a StubExecutor missing the Decision 6b branch. That defect strands the resume at
# awaiting_approval with nobody to approve it, so `wait_status … completed` above times out
# and this line is never reached (measured 2026-07-28). This closes the OTHER hole, the one
# the comment at the top of this block describes: a re-gate that DOES complete — autopilot,
# a future auto-approve, a verdict already queued — satisfies every other assertion here,
# including the completion and `limit_wait_count == 1`. Only the count sees it.
#
# Non-vacuous, and measured rather than assumed: across one full run of this suite the
# per-run `kind='plan'` counts were 0, 1 and 2 (the PRD #41 revise loop produces 2), so `= 1`
# discriminates. The query it replaced returned 0 for EVERY run_messages row in the whole
# database, not merely for this run.
GATES="$(db_psql "SELECT count(*) FROM run_messages WHERE run_id = '$RUN_LW' AND kind = 'plan'")"
[ "$GATES" = 1 ] \
  || fail "the plan entered the gate $GATES time(s), want exactly 1 — the resume re-planned and re-gated instead of skipping past an approval that already happened"
echo "$FINAL_LW" | jq -e '.run.limit_wait_count == 1' >/dev/null \
  || fail "the resumed run parked again (limit_wait_count moved), so the sentinel is not first-attempt-only"
pass "resume skipped the planning turn AND the gate, then completed with zero human intervention (gate entries: $GATES, asserted)"

# --- the exponential fallback, which a poller-disabled deployment uses by default --
say "PRD #35: a park with no reported reset uses the exponential fallback schedule"
# UZI_USAGE_POLL_INTERVAL is 0 in this overlay, so every gauge row classifies stale and
# neither the cross-check nor NextAvailable can contribute — the fallback is this
# deployment's ORDINARY path. Observed by reading the stamp rather than by waiting it
# out: the first-park fallback is 15m, which no one would run.
IID_NR="$(apipost "/api/repos/$REPO_ID/issues" \
  '{"title":"E2E limit noreset","description":"implements prds/4-agent-runtime-workers.md then hits UZI_STUB_LIMIT:noreset"}' | jq -r '.card.iid')"
RUN_NR="$(create_run "$REPO_ID" "$IID_NR")" || fail "noreset run-create failed"
wait_status "$RUN_NR" awaiting_approval
apipost "/api/runs/$RUN_NR/inputs" '{"kind":"approve_plan","body":""}' >/dev/null
wait_status "$RUN_NR" limit_wait 120
NR="$(apiget "/api/runs/$RUN_NR")"
echo "$NR" | jq -e '.run.limit_resets_at == null' >/dev/null \
  || fail "the noreset park reported a reset it should not have"
NR_S="$(secs_until "$NR" retry_not_before)"
# 15m base + 60-180s jitter. Bounded on both sides so a silent switch to the
# reported-reset branch (which would be ~60-180s) fails here.
[ "$NR_S" -ge 840 ] && [ "$NR_S" -le 1140 ] \
  || fail "fallback stamp is ${NR_S}s out; expected the 15m exponential base plus jitter"
pass "unknown reset took the exponential fallback: promotion stamped ${NR_S}s out (15m base + jitter)"

# --- cancel while parked ------------------------------------------------------
say "PRD #35: cancelling a PARKED run takes effect immediately, server-side"
# A parked run keeps its worker_id and that worker keeps heartbeating for other runs,
# so hasLivePoller would have called it live and enqueued a cancel nothing consumes
# until the promotion. server_side=true is the assertion that it did not.
SS_LW="$(apipost "/api/runs/$RUN_NR/inputs" '{"kind":"cancel","body":""}' | jq -r '.server_side')"
[ "$SS_LW" = true ] || fail "cancel of a PARKED run was not applied server-side (got server_side=$SS_LW)"
[ "$(apiget "/api/runs/$RUN_NR" | jq -r '.run.status')" = cancelled ] \
  || fail "parked run did not transition to cancelled immediately"
pass "parked run cancelled immediately, server-side (not deferred to the promotion)"

# --- opt-out gets a better death ----------------------------------------------
say "PRD #35: an opted-out run FAILS with the server-composed explanatory reason"
apiput /api/me/wait-on-limit '{"enabled":false}' >/dev/null || fail "could not clear the wait-on-limit default"
IID_OO="$(apipost "/api/repos/$REPO_ID/issues" \
  '{"title":"E2E limit optout","description":"implements prds/4-agent-runtime-workers.md then hits UZI_STUB_LIMIT"}' | jq -r '.card.iid')"
RUN_OO="$(create_run "$REPO_ID" "$IID_OO")" || fail "opt-out run-create failed"
apiget "/api/runs/$RUN_OO" | jq -e '.run.wait_on_limit == false' >/dev/null \
  || fail "the opted-out run should not carry wait_on_limit"
wait_status "$RUN_OO" awaiting_approval
apipost "/api/runs/$RUN_OO/inputs" '{"kind":"approve_plan","body":""}' >/dev/null
wait_status "$RUN_OO" failed 120
OO="$(apiget "/api/runs/$RUN_OO")"
# The reason is COMPOSED BY THE SERVER from its allowlisted enum (Decision 8). The
# worker sends only the structured type + reset, so this text is the proof the server
# composed it rather than echoing worker prose.
echo "$OO" | jq -r '.run.failure_reason' | grep -qi 'usage limit' \
  || fail "opt-out failure_reason does not name the usage limit (got: $(echo "$OO" | jq -r .run.failure_reason))"
echo "$OO" | jq -r '.run.failure_reason' | grep -qF 'five_hour' \
  || fail "opt-out failure_reason does not name the limit type"
echo "$OO" | jq -e '.run.status == "failed" and .run.limit_wait_count == 0' >/dev/null \
  || fail "an opted-out run must fail without parking"
pass "opted-out run failed with the server-composed reason naming the limit type, and never parked"

[ "$EXECUTOR" != stub ] || usage_park_wait_holds_clear "$RUN_LW"

