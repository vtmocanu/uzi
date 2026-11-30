#!/usr/bin/env bash
# watch-run-ci.sh — poll GitHub Actions at JOB level and surface a failed job the moment
# it appears, instead of waiting for the whole run to conclude.
#
# Three targets, one classifier:
#   <run-id>        one specific run (a release commit's ci.yml, a rerun).
#   --branch NAME   the LATEST run of --workflow on a branch, re-resolved each tick so a
#                   run minted by a concurrent push is picked up (release flow).
#   --sha SHA       the GATING workflow runs for one commit on --branch (default main): the
#                   post-merge watch, pinned to the merge SHA so a supersession by a newer
#                   push is reported as such (exit 4), not as red. SHA is 7-40 hex digits;
#                   it is resolved through GitHub before polling, so a typo fails fast.
#                   Runs whose event is `schedule` or `workflow_dispatch` are ADVISORY: they
#                   are reported in an ADVISORY block but never gate the verdict. Every other
#                   event (and a missing or malformed one) is gating. Watch a manual dispatch
#                   that must gate by its run ID instead.
#
# Usage:
#   watch-run-ci.sh <run-id> [--interval SECS] [--max-ticks N] [--repo OWNER/REPO]
#   watch-run-ci.sh --branch main [--workflow ci.yml] [--interval SECS] [--max-ticks N]
#   watch-run-ci.sh --sha <sha> [--follow] [--branch main] [--interval SECS] [--max-ticks N]
#
#   --interval     seconds between polls (default 120, or 60 with --sha: a release or
#                  post-merge gate waits on its result, so a 120s tick reports green late).
#   --max-ticks    give up after N polls (default 40, or 80 with --sha -> ~80 min either way).
#   --repo         OWNER/REPO (default: inferred by gh from the checkout).
#   --follow       --sha only: on supersession, watch the current --branch head within
#                  the original tick budget. Print each SHA switch; return its verdict.
#
# Use a verified native callback or consented completion adapter; background execution
# alone does not establish owner re-entry. Do not block a
# foreground turn on it. Polling the whole-run `status` and reacting only at `completed`
# is the bug this replaces: a long job (test-codex-refresh-lostreply-e2e) keeps the run in_progress for
# minutes after a fast job (validate-api) has already gone red. Each pending tick prints
# one `[tick N] pending after Ns: ...` line, so an empty output means no tick finished yet.
#
# Exit codes (callers branch on these; keep them stable):
#   0  every job terminal and none failed (green). In --sha mode: at least one GATING run
#      exists and every gating run in a listing of at most 50 runs (fetched with
#      --limit 51) is green; schedule/workflow_dispatch runs are printed as ADVISORY and
#      never decide. A listing that reaches 51 rows never yields a verdict. A docs-only or
#      skip-ci-adjacent push can dispatch a PARTIAL workflow set (measured 2026-09-02,
#      f015f1f: only CodeQL ran), so a green here does not prove validate-* ran; confirm a
#      gate fix another way (run the gate locally, or wait for the next real code-change
#      dispatch).
#   1  a job completed with a failing conclusion (name + url printed) — react now
#   2  timed out: still pending after --max-ticks. In --sha mode, if the last tick's
#      listing reached --limit 51 the closing line says so: that exit is NOT cleared by
#      re-arming; watch the gating ci.yml/kind-smoke.yml runs by run ID instead.
#   3  usage / gh error; in --sha mode also an invalid/unresolvable SHA or "no GATING run
#      appeared for the SHA" (a push to main sometimes spawns none, or only schedule/
#      workflow_dispatch runs: re-point at a descendant commit rather than waiting)
#   4  --sha mode only: the SHA's runs were cancelled by concurrency (a newer commit
#      superseded it) and no non-superseded run failed (a superseded run may still show
#      a failed aggregator job). A run not yet concluded whose jobs are all
#      terminal with at least one cancelled counts as superseded too, never green; a run
#      GitHub already concluded keeps its own verdict (success green, failure exit 1). A
#      failed job beside cancelled ones (an aggregator needing its cancelled shards) waits
#      for the run's conclusion: cancelled is superseded (exit 4), anything else exit 1.
#      `git fetch origin main` and re-watch the CURRENT head, whose run exercises this
#      change plus the newer one. Not a failure. With --follow, re-resolve the branch
#      instead; an unchanged head waits another tick, an unreadable head exits 3.
#
# Design notes:
#  - Parses `gh run view --json jobs` with jq, then classifies with awk -F'\t' (this
#    host's grep is ugrep, whose POSIX modes mishandle negated classes and brace
#    intervals — see repo CLAUDE.md — so load-bearing field parsing uses awk, never a
#    grep pattern).
#  - A job is FAILURE only when status==completed AND conclusion is a failure state.
#    `gh run view --json jobs` can briefly report an in_progress job with a non-null
#    (often failure/cancelled) conclusion right after a run starts (the stale-first-tick
#    read), so gating on status==completed filters that, and a failure is still CONFIRMED
#    with one immediate re-query before exiting.
#  - FAILURE conclusions: failure timed_out action_required startup_failure, plus
#    cancelled in run-id mode (you asked to watch that specific run). In --branch and
#    --sha mode a cancelled RUN is supersession, handled at run level before jobs; a
#    cancelled JOB under a run not yet concluded is classified CANCELLED, never GREEN.
#    OK-TERMINAL: success skipped neutral (path-filtered build-* jobs report skipped).
#    NON-TERMINAL: any job whose status != completed.
#  - Early-exit on the first failure is the whole point: one red job means the run
#    cannot go green, so there is nothing to gain by waiting for the rest.
#  - --sha classification happens inside jq (event -> advisory:schedule |
#    advisory:workflow_dispatch | gating), so only fixed tokens cross the shell boundary.
#    The listing is fetched with --limit 51; 51 rows means the listing may be truncated,
#    so that tick makes no verdict and no advisory-cache update. A non-zero listing
#    status is an unreadable tick, never a partial verdict. The ADVISORY block is printed
#    before exits 0, 1, 2, 3 (no gating run) and 4; on the closing exits it names the
#    tick it was cached from. It is not printed before the other exit 3 paths or exit 12.
# GitHub quota handback (all modes): exit 12, RESULT=gh_rate_limited,
# GH_RATE_LIMIT_RESOURCE/RESET/RESET_AT and GH_RETRY_AT (reset + 5s).
# Re-arm after GH_RETRY_AT; this is never readiness or unknown-streak exhaustion.
set -uo pipefail

RUN=""; BRANCH=""; SHA=""; WORKFLOW="ci.yml"; INTERVAL=""; MAX_TICKS=""; REPO=""; FOLLOW=0
while [ $# -gt 0 ]; do
  case "$1" in
    --branch) BRANCH="${2:?}"; shift 2;;
    --sha) SHA="${2:?}"; shift 2;;
    --follow) FOLLOW=1; shift;;
    --workflow) WORKFLOW="${2:?}"; shift 2;;
    --interval) INTERVAL="${2:?}"; shift 2;;
    --max-ticks) MAX_TICKS="${2:?}"; shift 2;;
    --repo) REPO="${2:?}"; shift 2;;
    -h|--help) sed -n '2,62p' "$0"; exit 3;;
    *)
      if [ -z "$RUN" ]; then RUN="$1"; shift
      else echo "unexpected arg: $1" >&2; exit 3
      fi
      ;;
  esac
done
if [ -z "$RUN" ] && [ -z "$BRANCH" ] && [ -z "$SHA" ]; then
  echo "usage: watch-run-ci.sh <run-id> | --branch <name> [--workflow ci.yml] | --sha <sha> [--follow] [--branch main]  [--interval S] [--max-ticks N] [--repo OWNER/REPO]" >&2
  exit 3
fi
case "$RUN" in
  ''|*[!0-9]*) [ -z "$RUN" ] || { echo "watch-run-ci: <run-id> must be a numeric Actions run id (got '$RUN'); pass the repository as --repo OWNER/REPO" >&2; exit 3; } ;;
esac
if [ -n "$SHA" ] && [ -n "$RUN" ]; then echo "--sha and <run-id> are exclusive" >&2; exit 3; fi
if [ "$FOLLOW" -eq 1 ] && [ -z "$SHA" ]; then echo "--follow requires --sha" >&2; exit 3; fi
# --sha defaults the branch to main; --branch alone keeps its latest-run semantics.
SHA_MODE=0
if [ -n "$SHA" ]; then SHA_MODE=1; BRANCH="${BRANCH:-main}"; fi
if [ "$SHA_MODE" -eq 1 ]; then INTERVAL="${INTERVAL:-60}"; MAX_TICKS="${MAX_TICKS:-80}"
else INTERVAL="${INTERVAL:-120}"; MAX_TICKS="${MAX_TICKS:-40}"; fi

# shellcheck source=lib/sanitize.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/sanitize.sh"
# shellcheck source=lib/gh-ratelimit.sh
. "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib/gh-ratelimit.sh"

# gh repo flag, spliced as an array so an empty value adds no argument (zsh does not
# word-split, and bash would pass an empty string).
GHR=()
[ -n "$REPO" ] && GHR=(--repo "$REPO")

# Resolve an abbreviated or full SHA through GitHub before the poll starts. Without this,
# a mistyped 40-hex value is indistinguishable from a workflow that has not appeared yet and
# burns the whole wait budget printing "no run yet". One retry absorbs a transient API blip;
# two unreadable results fail closed. Canonicalizing also lets every invocation use gh's
# server-side --commit filter instead of the capped branch-list prefix fallback.
if [ "$SHA_MODE" -eq 1 ]; then
  case "$SHA" in
    *[!0-9A-Fa-f]*|'') echo "watch-run-ci: --sha must be 7-40 hexadecimal digits (got '$SHA')" >&2; exit 3 ;;
  esac
  if [ "${#SHA}" -lt 7 ] || [ "${#SHA}" -gt 40 ]; then
    echo "watch-run-ci: --sha must be 7-40 hexadecimal digits (got ${#SHA})" >&2
    exit 3
  fi
  repo_path="$REPO"
  if [ -z "$repo_path" ]; then
    repo_path="$(gh repo view --json nameWithOwner --jq '.nameWithOwner' 2>/dev/null)"
    if [ -z "$repo_path" ]; then
      gh_rate_limit_stop
      echo "watch-run-ci: could not infer OWNER/REPO to resolve --sha (pass --repo)" >&2
      exit 3
    fi
  fi
  resolved_sha=""
  for attempt in 1 2; do
    resolved_sha="$(gh api "repos/${repo_path}/commits/${SHA}" --jq '.sha' 2>/dev/null)"
    [[ "$resolved_sha" =~ ^[0-9A-Fa-f]{40}$ ]] && break
    gh_rate_limit_stop
    if [ "$attempt" -lt 2 ]; then
      echo "watch-run-ci: --sha '$SHA' did not resolve on attempt $attempt/2; retrying in 2s" >&2
      sleep 2
    fi
  done
  if ! [[ "$resolved_sha" =~ ^[0-9A-Fa-f]{40}$ ]]; then
    echo "watch-run-ci: --sha '$SHA' did not resolve to a commit in $repo_path after 2 attempts; check the value, auth, and network" >&2
    exit 3
  fi
  SHA="$resolved_sha"
fi

# Resolve the latest run id on a branch (used when --branch given and RUN not fixed).
resolve_run() {
  gh run list "${GHR[@]}" --branch "$BRANCH" --workflow "$WORKFLOW" --limit 1 \
    --json databaseId --jq '.[0].databaseId // empty' 2>/dev/null
}

# --sha mode: every run whose head matches the canonical 40-hex SHA, one line per run:
# databaseId<TAB>status<TAB>conclusion<TAB>workflowName<TAB>class. GitHub's server-side
# --commit filter means a busy main cannot push it out of a capped branch-list window.
# No field is ever empty (`-` stands in), so a tab-IFS read splits exactly. The event is
# classified inside jq against the original JSON value: only the fixed class tokens
# advisory:schedule, advisory:workflow_dispatch and gating reach the shell. A null,
# non-string or malformed event is gating. The caller reads this function's exit status.
runs_for_sha() {
  gh run list "${GHR[@]}" --branch "$BRANCH" --commit "$SHA" --limit 51 \
    --json databaseId,status,conclusion,workflowName,event \
    --jq 'def f: if type=="string" and .!="" then . else "-" end; .[] | [(.databaseId|tostring), (.status|f), (.conclusion|f), (.workflowName|f), (if .event=="schedule" then "advisory:schedule" elif .event=="workflow_dispatch" then "advisory:workflow_dispatch" else "gating" end)] | @tsv' \
    2>/dev/null
}

# Print the cached advisory (schedule/workflow_dispatch) runs before every verdict exit. $1 == 1
# marks a closing exit: the header then names the tick the cache came from. An empty cache is
# always stated explicitly. Names and states are untrusted text.
print_advisory() {
  if [ -z "$adv_cache" ]; then
    echo "ADVISORY: none observed in a complete listing"
    return 0
  fi
  adv_hdr='ADVISORY (schedule/workflow_dispatch: reported, never gating)'
  [ "${1:-0}" = 1 ] && adv_hdr="$adv_hdr from tick $adv_cache_tick"
  echo "$adv_hdr"
  while IFS=$'\t' read -r a_id a_status a_concl a_name a_class; do
    [ -z "$a_id" ] && continue
    [ "$a_concl" = "-" ] && a_concl=""
    a_state="$a_status"
    [ "$a_status" = "completed" ] && a_state="${a_concl:-completed}"
    printf '  ADVISORY  %s  %s  %s  %s\n' \
      "$(printf '%s' "$a_state" | sanitize_untrusted 40)" "$(printf '%s' "$a_id" | sanitize_untrusted 20)" \
      "$(printf '%s' "${a_class#advisory:}" | sanitize_untrusted 40)" "$(printf '%s' "$a_name" | sanitize_untrusted 200)"
  done <<< "$adv_cache"
}

# Classify one run's jobs (jq TSV on stdin:
# status<TAB>conclusion<TAB>name<TAB>url<TAB>databaseId).
# Prints FAIL / PENDING / GREEN, then the failing rows (name<TAB>url<TAB>id) when FAIL.
# $1 == "1" excludes `cancelled` from the failure set: in --branch/--sha mode a cancelled
# run means it was superseded by a newer push (ci.yml concurrency), NOT a failure, and the
# run-level guard handles it before jobs are read. In explicit run-id mode a cancelled job
# IS a failure (you asked to watch that specific run). In --branch/--sha mode a
# cancelled job yields CANCELLED (no failure, nothing pending): the run is being
# superseded but its own conclusion has not landed yet, so it is never GREEN. A failure
# beside a cancelled job yields FAIL_WITH_CANCELLED: an aggregator job that requires its
# cancelled shards fails while concurrency supersedes the run, so the caller waits for
# the run's own conclusion (cancelled = superseded, anything else = failure) instead of
# exiting 1 early. A matrix fail-fast cancellation is then reported at run conclusion.
classify() {
  awk -F'\t' -v bmode="${1:-0}" '
    function isfail(c){
      if (c=="failure"||c=="timed_out"||c=="action_required"||c=="startup_failure") return 1
      if (c=="cancelled" && bmode!="1") return 1
      return 0
    }
    {
      status=$1; concl=$2; name=$3; url=$4; id=$5
      if (status!="completed") { pend++; next }        # non-terminal job
      if (isfail(concl)) { fails[nf++]=name "\t" url "\t" id }  # completed AND failed
      else if (concl=="cancelled") canc++                        # bmode only: superseded
    }
    END {
      if (nf>0){ print (canc>0 ? "FAIL_WITH_CANCELLED" : "FAIL"); for(i=0;i<nf;i++) print fails[i] }
      else if (pend>0) print "PENDING"
      else if (canc>0) print "CANCELLED"
      else print "GREEN"
    }'
}

# Dump one run's jobs as jq TSV into DUMP_OUT; RETURN gh's exit status so the caller
# can tell a real gh failure (bad run id, auth, API down) from an empty-but-successful
# read. stderr is folded into DUMP_OUT (empty on success), so on failure DUMP_OUT
# carries the gh error text for the log. Do NOT call inside a $(...) subshell — that
# would discard the rc this function exists to return.
dump() {
  DUMP_OUT="$(gh run view "${GHR[@]}" "$1" --json jobs \
    --jq '.jobs[] | [.status, (.conclusion // ""), .name, .url, .databaseId] | @tsv' 2>&1)"
}

print_fails() {  # $1 = run id, $2 = workflow name (optional), $3 = verdict text
  run_id="$1"
  workflow="$2"
  label="run $run_id"
  [ -n "$workflow" ] && label="$label ($(printf '%q' "$workflow"))"
  printf '=== %s: FAILED JOB(S) — react now; each completed job has a live log command below ===\n' "$label"
  printf '%s\n' "$3" | tail -n +2 | while IFS=$'\t' read -r name url job_id; do
    repo_path="$REPO"
    if [ -z "$repo_path" ]; then
      repo_path="$(printf '%s\n' "$url" | awk -F/ 'NF >= 5 { print $4 "/" $5; exit }')"
    fi
    [ -n "$repo_path" ] || repo_path="OWNER/REPO"
    safe_name="$(printf '%q' "$name")"
    safe_endpoint="$(printf '%q' "repos/$repo_path/actions/jobs/$job_id/logs")"
    safe_repo="$(printf '%q' "$repo_path")"
    safe_run="$(printf '%q' "$run_id")"
    safe_job="$(printf '%q' "$job_id")"
    printf '  FAIL  %s  %s\n' "$safe_name" "$url"
    printf '    live log: gh api --allow-escape-sequences %s\n' "$safe_endpoint"
    printf '    after run terminal: gh run view %s --repo %s --job %s --log-failed\n' "$safe_run" "$safe_repo" "$safe_job"
  done
}

tick=0; gh_errs=0; seen_any=0
# --sha mode state: advisory_only_seen (an earlier complete listing held only advisory
# runs), limit_hit (the LAST tick's listing reached --limit 51), adv_cache/adv_cache_tick
# (advisory rows of the last complete non-empty listing and the tick they came from).
advisory_only_seen=0; limit_hit=0; adv_cache=""; adv_cache_tick=""
while [ "$tick" -lt "$MAX_TICKS" ]; do

  if [ "$SHA_MODE" -eq 1 ]; then
    # ---- --sha mode: aggregate over every GATING run for the commit ------------------
    limit_hit=0
    runs_rc=0
    runs="$(runs_for_sha)" || runs_rc=$?
    if [ "$runs_rc" -ne 0 ]; then
      # A non-zero listing status may carry partial rows: discard them, no verdict.
      gh_rate_limit_stop
      echo "[tick $tick] run listing failed for sha=${SHA:0:8}; retrying"
      sleep "$INTERVAL"; tick=$((tick+1)); continue
    fi
    if [ -z "$runs" ]; then
      gh_rate_limit_stop
      if [ "$seen_any" -eq 1 ]; then
        echo "[tick $tick] workflow listing temporarily empty after runs were seen for sha=${SHA:0:8}; retrying"
      elif [ "$advisory_only_seen" -eq 1 ]; then
        echo "[tick $tick] only advisory (schedule/workflow_dispatch) runs seen for sha=${SHA:0:8}; waiting for a gating run"
      else
        echo "[tick $tick] no run yet for sha=${SHA:0:8} on $BRANCH; retrying"
      fi
      sleep "$INTERVAL"; tick=$((tick+1)); continue
    fi
    # awk, not grep: every row has a non-empty id field, so this is the run count.
    nrows="$(printf '%s\n' "$runs" | awk 'NF{n++} END{print n+0}')"
    if [ "$nrows" -ge 51 ]; then
      # The listing may be truncated: a failed run could sit beyond the window. No
      # verdict and no advisory-cache update; runs do exist for the SHA.
      echo "[tick $tick] run listing for sha=${SHA:0:8} reached --limit 51 (may be truncated); no verdict this tick"
      seen_any=1; gh_errs=0; limit_hit=1
      sleep "$INTERVAL"; tick=$((tick+1)); continue
    fi
    # One pre-pass splits the complete listing into gating and advisory rows.
    gating_rows=""; adv_rows=""
    while IFS=$'\t' read -r rid rstatus rconcl wname rclass; do
      [ -z "$rid" ] && continue
      row="$(printf '%s\t%s\t%s\t%s\t%s' "$rid" "$rstatus" "$rconcl" "$wname" "${rclass:-gating}")"
      case "${rclass:-gating}" in
        advisory:schedule|advisory:workflow_dispatch) adv_rows="${adv_rows}${row}"$'\n' ;;
        *) gating_rows="${gating_rows}${row}"$'\n' ;;
      esac
    done <<< "$runs"
    adv_cache="$adv_rows"; adv_cache_tick="$tick"
    if [ -z "$gating_rows" ]; then
      advisory_only_seen=1
      echo "[tick $tick] only advisory (schedule/workflow_dispatch) runs for sha=${SHA:0:8}; waiting for a gating run"
      sleep "$INTERVAL"; tick=$((tick+1)); continue
    fi
    seen_any=1
    runs="${gating_rows%$'\n'}"
    pending=0; superseded=0; failed=0
    while IFS=$'\t' read -r rid rstatus rconcl wname rclass; do
      [ -z "$rid" ] && continue
      [ "$rconcl" = "-" ] && rconcl=""
      if [ "$rstatus" = "completed" ] && [ "$rconcl" = "cancelled" ]; then
        superseded=$((superseded+1)); echo "[tick $tick] $wname run $rid cancelled (superseded)"; continue
      fi
      if ! dump "$rid"; then
        gh_rate_limit_stop
        gh_errs=$((gh_errs+1))
        echo "[tick $tick] gh run view failed for run $rid (consecutive failure $gh_errs): $DUMP_OUT" >&2
        if [ "$gh_errs" -ge 2 ]; then echo "gh keeps failing on run $rid; giving up (exit 3)" >&2; exit 3; fi
        pending=1; continue
      fi
      gh_errs=0
      if [ -z "$DUMP_OUT" ]; then pending=1; continue; fi
      verdict="$(printf '%s\n' "$DUMP_OUT" | classify 1)"
      head1="$(printf '%s\n' "$verdict" | head -1)"
      if [ "$head1" = FAIL_WITH_CANCELLED ]; then
        if [ "$rstatus" != "completed" ]; then
          echo "[tick $tick] run $rid has a failed job beside cancelled jobs; waiting for the run's own conclusion (cancelled = superseded)"
          pending=1; continue
        fi
      fi
      case "$head1" in
        FAIL|FAIL_WITH_CANCELLED)
          # Confirm with one immediate re-query to shake off a stale first-tick read.
          if dump "$rid"; then
            verdict2="$(printf '%s\n' "$DUMP_OUT" | classify 1)"
            head2="$(printf '%s\n' "$verdict2" | head -1)"
            if [ "$head2" = FAIL ] || { [ "$head2" = FAIL_WITH_CANCELLED ] && [ "$rstatus" = "completed" ]; }; then
              print_fails "$rid" "$wname" "$verdict2"; failed=1; break
            fi
            if [ "$head2" = FAIL_WITH_CANCELLED ]; then
              echo "[tick $tick] run $rid has a failed job beside cancelled jobs; waiting for the run's own conclusion (cancelled = superseded)"
            else
              echo "[tick $tick] $wname: a fail cleared on re-query (stale read); continuing"
            fi
            pending=1
          else
            gh_rate_limit_stop
            pending=1
          fi
          ;;
        PENDING) pending=1 ;;
        CANCELLED)
          # Supersession is inferred only for a run not yet concluded. A concluded run
          # keeps GitHub's own verdict: success/skipped/neutral is green, anything else
          # (failure, timed_out, ...) is a failure. A cancelled RUN was handled above.
          if [ "$rstatus" != "completed" ]; then
            superseded=$((superseded+1)); echo "[tick $tick] run $rid jobs cancelled before the run concluded (superseded)"
          else
            case "$rconcl" in
              success|skipped|neutral) : ;;
              *) echo "=== sha ${SHA:0:8}: run $rid concluded $(printf '%s' "$rconcl" | tr -cd 'a-z_') with a cancelled job (exit 1) ==="; failed=1; break ;;
            esac
          fi ;;
        GREEN) : ;;
      esac
    done <<< "$runs"
    if [ "$failed" -eq 1 ]; then print_advisory; exit 1; fi
    if [ "$pending" -eq 0 ]; then
      if [ "$superseded" -gt 0 ]; then
        if [ "$FOLLOW" -eq 1 ]; then
          branch_ref="$(printf '%s' "$BRANCH" | jq -sRr @uri)"
          if ! next_sha="$(gh api "repos/${repo_path}/commits/${branch_ref}" --jq '.sha' 2>/dev/null)" ||
             ! [[ "$next_sha" =~ ^[0-9A-Fa-f]{40}$ ]]; then
            gh_rate_limit_stop
            echo 'watch-run-ci: could not resolve branch head for --follow (exit 3)' >&2
            exit 3
          fi
          if [ "$next_sha" != "$SHA" ]; then
            printf 'FOLLOW sha=%s -> %s\n' "$SHA" "$next_sha"
            SHA="$next_sha"; seen_any=0; gh_errs=0
            adv_cache=""; adv_cache_tick=""; advisory_only_seen=0
          else
            printf '[tick %s] superseded sha=%s is still the branch head; retrying\n' "$tick" "$SHA"
          fi
          sleep "$INTERVAL"; tick=$((tick+1)); continue
        fi
        echo "=== sha ${SHA:0:8}: $superseded run(s) cancelled by concurrency, none failed — superseded; re-watch the current $BRANCH head (exit 4) ==="
        print_advisory
        exit 4
      fi
      echo "=== sha ${SHA:0:8}: every gating run terminal, none failed after $((tick*INTERVAL))s ==="
      printf '%s\n' "$runs" | awk -F'\t' '{c=$3; if (c=="-") c=""; printf "  %-10s %-9s %s\n",c,$1,$4}'
      print_advisory
      exit 0
    fi
    # Heartbeat: workflow names are untrusted (anyone who can push a workflow names one).
    open_runs="$(printf '%s\n' "$runs" | awk -F'\t' '$2!="completed"{printf "%s%s", sep, $4; sep=", "}' \
      | sanitize_untrusted 200)"
    printf '[tick %s] pending after %ss: %s\n' "$tick" "$((tick*INTERVAL))" "${open_runs:-runs completed, rechecking jobs}"
    sleep "$INTERVAL"; tick=$((tick+1)); continue
  fi

  # ---- run-id / --branch mode -------------------------------------------------------
  # With --branch and no fixed run id, re-resolve each tick (a concurrent push mints a
  # newer run; a rerun keeps the same id). With an explicit run id, keep it.
  cur="$RUN"
  if [ -z "$cur" ] || [ -n "$BRANCH" ]; then
    r="$(resolve_run)" || gh_rate_limit_stop
    [ -n "$r" ] && cur="$r"
  fi
  if [ -z "$cur" ]; then echo "[tick $tick] no run found for branch=$BRANCH workflow=$WORKFLOW; retrying"; sleep "$INTERVAL"; tick=$((tick+1)); continue; fi

  # A nonzero gh rc is a real error (bad run id, auth, API down), NOT empty jobs.
  # Tolerate one transient blip, then honor the documented exit 3 rather than silently
  # waiting out every tick and exiting 2.
  if ! dump "$cur"; then
    gh_rate_limit_stop
    gh_errs=$((gh_errs+1))
    echo "[tick $tick] gh run view failed for run $cur (consecutive failure $gh_errs): $DUMP_OUT" >&2
    if [ "$gh_errs" -ge 2 ]; then echo "gh keeps failing on run $cur; giving up (exit 3)" >&2; exit 3; fi
    sleep "$INTERVAL"; tick=$((tick+1)); continue
  fi
  gh_errs=0
  out="$DUMP_OUT"
  if [ -z "$out" ]; then echo "[tick $tick] run $cur reported no jobs yet (transient?); retrying"; sleep "$INTERVAL"; tick=$((tick+1)); continue; fi

  # Branch mode only: a run cancelled by ci.yml concurrency was superseded by a newer
  # push — re-resolve to the newer run next tick instead of reporting a red. (In
  # explicit run-id mode a cancelled run is a genuine failure and falls through.)
  # The run's status gates every conclusion-based decision: an in-progress run can carry a
  # stale non-empty conclusion, which must never count as GitHub's final verdict.
  rstat=""; concl=""
  if [ -n "$BRANCH" ]; then
    IFS=$'\t' read -r rstat concl < <(gh run view "${GHR[@]}" "$cur" --json status,conclusion \
      --jq '[.status, (.conclusion // "")] | @tsv' 2>/dev/null) || true
    [ -n "$rstat" ] || gh_rate_limit_stop
    [ "$rstat" = "completed" ] || concl=""
    if [ "$concl" = "cancelled" ]; then
      echo "[tick $tick] run $cur cancelled (superseded by a newer push); re-resolving next tick"
      sleep "$INTERVAL"; tick=$((tick+1)); continue
    fi
  fi

  bmode=0; [ -n "$BRANCH" ] && bmode=1
  verdict="$(printf '%s\n' "$out" | classify "$bmode")"
  head1="$(printf '%s\n' "$verdict" | head -1)"
  if [ "$head1" = FAIL_WITH_CANCELLED ] && [ "$rstat" != "completed" ]; then
    echo "[tick $tick] run $cur has a failed job beside cancelled jobs; waiting for the run's own conclusion (cancelled = superseded)"
    sleep "$INTERVAL"; tick=$((tick+1)); continue
  fi
  case "$head1" in
    FAIL|FAIL_WITH_CANCELLED)
      # Confirm with one immediate re-query to shake off a stale first-tick read. If the
      # re-query itself gh-errors, skip confirmation this tick rather than exit 1 on a
      # fail we could not reconfirm.
      if dump "$cur"; then
        verdict2="$(printf '%s\n' "$DUMP_OUT" | classify "$bmode")"
        head2="$(printf '%s\n' "$verdict2" | head -1)"
        if [ "$head2" = FAIL ] || { [ "$head2" = FAIL_WITH_CANCELLED ] && [ "$rstat" = "completed" ]; }; then
          print_fails "$cur" "" "$verdict2"; exit 1
        fi
        if [ "$head2" = FAIL_WITH_CANCELLED ]; then
          echo "[tick $tick] run $cur has a failed job beside cancelled jobs; waiting for the run's own conclusion (cancelled = superseded)"
        else
          echo "[tick $tick] a fail cleared on re-query (stale read); continuing"
        fi
      else
        gh_rate_limit_stop
      fi
      ;;
    GREEN)
      echo "=== run $cur: all jobs terminal, none failed after $((tick*INTERVAL))s ==="
      exit 0
      ;;
    CANCELLED)
      # Supersession is inferred only for a run not yet concluded (concl is read above in
      # branch mode). A concluded run keeps GitHub's own verdict.
      case "${concl:-}" in
        "") echo "[tick $tick] run $cur jobs cancelled before the run concluded (superseded); re-resolving next tick" ;;
        success|skipped|neutral)
          echo "=== run $cur: concluded ${concl} (a cancelled job inside it), none failed after $((tick*INTERVAL))s ==="
          exit 0 ;;
        *)
          echo "=== run $cur: concluded $(printf '%s' "$concl" | tr -cd 'a-z_') with a cancelled job (exit 1) ==="
          exit 1 ;;
      esac
      ;;
    PENDING)
      open_jobs="$(printf '%s\n' "$out" | awk -F'\t' '$1!="completed"{n++} END{print n+0}')"
      printf '[tick %s] pending after %ss: run %s, %s job(s) not completed\n' "$tick" "$((tick*INTERVAL))" "$cur" "$open_jobs"
      ;;
  esac

  sleep "$INTERVAL"; tick=$((tick+1))
done

if [ "$SHA_MODE" -eq 1 ] && [ "$seen_any" -eq 0 ]; then
  echo "=== sha ${SHA:0:8}: NO GATING RUN APPEARED on $BRANCH within $((MAX_TICKS*INTERVAL))s (the push may have spawned no workflow run, or only schedule/workflow_dispatch runs; re-point at a descendant commit) ==="
  print_advisory 1
  exit 3
fi
if [ "$SHA_MODE" -eq 1 ]; then
  if [ "$limit_hit" -eq 1 ]; then
    echo "=== sha ${SHA:0:8}: run listing reached --limit 51 on the last tick (may be truncated): no verdict; re-arming will not clear this, watch the gating ci.yml/kind-smoke.yml runs by run ID (exit 2) ==="
  else
    echo "=== sha ${SHA:0:8}: still pending after $((MAX_TICKS*INTERVAL))s (max-ticks reached) ==="
  fi
  print_advisory 1
  exit 2
fi
echo "=== ${RUN:-${SHA:+sha:${SHA:0:8}}}${RUN:-${SHA:-branch:$BRANCH}}: still pending after $((MAX_TICKS*INTERVAL))s (max-ticks reached) ==="
exit 2
