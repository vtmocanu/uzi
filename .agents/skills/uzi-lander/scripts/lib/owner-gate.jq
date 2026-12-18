# owner-gate.jq: is this uzi run waiting for a person (its owner or lander), not for a timer?
# Shared by owned-gates.sh --owner-only, rearm.sh and the tower's gates check, so all three
# agree on what an owner gate is. Input: one run object from `uzi run get|list --json`.
# A timed park (a stamped retry, an auto-resuming disk or provider park) is not a gate; an
# owner-held park is recognised only when its retry field is PRESENT and explicitly null, so
# a row from an older server that lacks the field never reads as owner-held. A plan gate
# whose lead is re-planning after a revise (is_revising) waits on the lead, not on a person.
def owner_gate:
  .status as $s
  | if $s == "awaiting_approval" then (.is_revising != true)
    elif ($s == "awaiting_input" or $s == "paused") then true
    elif $s == "awaiting_followup" then true
    elif $s == "recovery_wait" then
      ((.recovery_wait_cause // "") as $c
       | ($c == "worker_requeue_exhausted" or $c == "retained_recovery_adoption_failed"
          or $c == "retained_continuation_unwitnessed" or $c == "worker_memory_pressure"
          or $c == "anthropic_spend_limit")
         or (($c == "retained_recovery_exhausted" or $c == "data_volume_full" or $c == "codex_idle_stall")
             and has("recovery_retry_not_before") and .recovery_retry_not_before == null))
    elif $s == "limit_wait" then
      .rate_limit_type == "provider_gateway_limit" and has("retry_not_before") and .retry_not_before == null
    else false end;
