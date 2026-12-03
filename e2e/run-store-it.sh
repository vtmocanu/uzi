#!/usr/bin/env bash
# Live-DB coverage for the behavior the fake-store unit tests cannot exercise:
# the SQL itself, and the transaction semantics around it.
#
#   * the PRD #24 MR-close watcher's candidate selection (ListMRWatchCandidates)
#   * the PRD #6 pipeline-status cache (ListWatchedRunRefsForRepo window/cap/
#     DISTINCT-ON, the per-card most-recent-run join, default-branch projection,
#     upsert-latest-per-ref, reconcile eviction)
#   * the PRD #58 hosted-worker quota: a guarded insert under a per-user advisory
#     lock. A fake store has no snapshot isolation and no locks, so it cannot
#     exhibit the TOCTOU this gate exists to catch — it would go green against a
#     quota that lets four workers through here.
#
# Spins up a THROWAWAY Postgres, points UZI_TEST_DATABASE_URL at it, applies the
# real goose migrations, seeds fixtures, and runs every *LiveDB test in the thirteen
# packages that carry one (store, handler, forgesvc, evalsvc, schedsvc, workersvc, recovery, poller,
# hostedsvc, issuetrackersvc, runlifecycle, weeklywarn, analyticsprecompute -- the ALL_PKGS list below). ci.yml splits that list across two jobs with UZI_STORE_IT_GROUP:
# `task test:livedb-workersvc` (group workersvc: workersvc then handler) and `task test:codex-refresh-lostreply-e2e` (group rest);
# `test-api-store-it` requires both.
# Isolated: unique container + published loopback port, torn down on exit; never
# touches the user's own stacks or DBs.
#
# M4 acceptance (lead-owned; run from repository root):
# UZI_TASK_CHECKPOINT_RECOVERY_E2E=1 ./e2e/run-store-it.sh
# ReviewRunner's existing review-runner.test.ts push/fetch-back counter regression
# also covers the read-only review policy; the target field alone does not prove it.
#
# Focused proof (not the full sweep): UZI_STORE_IT_PKG=<bare name from ALL_PKGS, e.g.
# weeklywarn> narrows the run to that one package; UZI_STORE_IT_RUN=<go -run regex>
# narrows it further (top-level test names only, no `/`; requires PKG; default
# `LiveDB$`). Refused with exit 2 before Docker: an unknown or path-form PKG, an
# empty or `/`-containing RUN, RUN without PKG, PKG with UZI_STORE_IT_GROUP, or PKG
# with any opt-in proof env var below. RUN's regex syntax is NOT pre-validated: Go
# rejects a malformed pattern after the database has started.
# The regex can match a non-LiveDB test, so the "every top-level test ends in LiveDB"
# check runs AFTER the tests and fails the proof then. The focused log is retained
# on success and failure; its path is printed when it is created (and again as `Log:`
# on success). A focused pass is never the required sweep: CI's groups are.
# Scratch setup keeping temp files in the worktree:
#   mkdir -p "$root/.uzi/scratch/tmp"; TMPDIR="$root/.uzi/scratch/tmp" ...
# TMPDIR moves $LOG and the test binaries' os.TempDir files and go-link-*; Go's
# go-build work dir follows GOTMPDIR when set (uzi workers inject a run-owned one;
# leave it inherited) and falls back to TMPDIR only when unset. GOCACHE/GOMODCACHE
# are untouched.
#
# Run standalone, or alongside ./e2e/run-e2e.sh as the full store-SQL E2E gate.
set -euo pipefail
# The Go suites and agent fixtures below create host-side repos: they must not read
# host git config, where a global core.fsmonitor=true leaves a detached daemon per repo.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
NAME="uzi-store-it-$$"
PORT="$(( 20000 + (RANDOM % 20000) ))"
PGPASS="$(openssl rand -hex 16)"
PGIMAGE="${UZI_STORE_IT_PG_IMAGE:-postgres:18.7}"
# How long to wait for the throwaway Postgres to accept connections. Widened from
# a hard-coded 30 (issue #171): on a daemon busy with mutation containers, 30s
# timed out and produced a RUN=0 PASS=0 FAIL=0 log that reads exactly like the
# false-green .claude/rules/go.md documents. Env-overridable for a very busy host.
PGWAIT="${UZI_STORE_IT_PG_WAIT_SECS:-120}"

say() { printf '\n\033[1m==> %s\033[0m\n' "$1"; }

# ALL_PKGS is the ONE list of packages carrying *LiveDB tests (see the sweep comment
# below). UZI_STORE_IT_GROUP splits it for CI's two LiveDB jobs (#4232, #4142):
#   unset      every package (the local default; unchanged behavior)
#   workersvc  WORKERSVC_GROUP below, in that order: ./internal/workersvc/... then
#              ./internal/handler/... (handler moved here from rest by #4142 to
#              balance the two jobs)
#   rest       every ALL_PKGS entry not in the workersvc group, in list order; the opt-in combined proofs below
#              follow this group's sweep on the same database (ADR-1766 amendment)
# Any other value, the empty string included, refuses before Docker starts: a typo
# must not quietly run nothing or everything. The opt-in proofs are refused with
# `workersvc`, so a proof never runs after a partial sweep it was not designed to follow.
ALL_PKGS=(
  ./internal/store/...
  ./internal/handler/...
  ./internal/forgesvc/...
  ./internal/evalsvc/...
  ./internal/schedsvc/...
  ./internal/workersvc/...
  ./internal/recovery/...
  ./internal/poller/...
  ./internal/hostedsvc/...
  ./internal/issuetrackersvc/...
  ./internal/runlifecycle/...
  ./internal/weeklywarn/...
  ./internal/analyticsprecompute/...
)
# The workersvc group's members, in run order (workersvc first keeps its established
# fresh-database starting state). Each must match exactly one ALL_PKGS entry.
WORKERSVC_GROUP=(
  ./internal/workersvc/...
  ./internal/handler/...
)
# A duplicate entry would sweep a package twice (and the aggregate guard would count it twice).
for ((i = 0; i < ${#ALL_PKGS[@]}; i++)); do
  for ((j = i + 1; j < ${#ALL_PKGS[@]}; j++)); do
    if [ "${ALL_PKGS[i]}" = "${ALL_PKGS[j]}" ]; then
      echo "run-store-it: ALL_PKGS lists ${ALL_PKGS[i]} more than once" >&2
      exit 2
    fi
  done
done
# Opt-in combined proofs; refused with the workersvc group and with a focused package.
OPT_PROOF_ENVS=(
  UZI_TASK_CHECKPOINT_RECOVERY_E2E UZI_CODEX_REFRESH_LOSTREPLY_E2E
  UZI_HEARTBEAT_PROTOCOL_REFRESH_E2E UZI_CI_ARTIFACTS_E2E UZI_STALE_WORKER_CANCEL_E2E
)
if [ -z "${UZI_STORE_IT_GROUP+set}" ]; then
  PKGS=("${ALL_PKGS[@]}")
else
  case "$UZI_STORE_IT_GROUP" in
    workersvc | rest)
      # Both groups derive from ALL_PKGS and the one named member list above, never a
      # second copy of the package strings. Each member must match exactly one entry, and
      # the rest group (the complement) must be nonempty; any failure refuses before
      # Docker starts.
      # The group is pinned to exactly these two members in this order, so shortening or
      # reordering it refuses instead of silently moving a package into the rest group.
      if [ "${#WORKERSVC_GROUP[@]}" -ne 2 ] ||
        [ "${WORKERSVC_GROUP[0]}" != ./internal/workersvc/... ] ||
        [ "${WORKERSVC_GROUP[1]}" != ./internal/handler/... ]; then
        echo "run-store-it: UZI_STORE_IT_GROUP=$UZI_STORE_IT_GROUP: WORKERSVC_GROUP must be exactly ./internal/workersvc/... then ./internal/handler/... (got: ${WORKERSVC_GROUP[*]})" >&2
        exit 2
      fi
      WS_PKGS=()
      REST_PKGS=()
      for m in "${WORKERSVC_GROUP[@]}"; do
        n=0
        for p in "${ALL_PKGS[@]}"; do
          [ "$p" != "$m" ] || n=$((n + 1))
        done
        if [ "$n" -ne 1 ]; then
          echo "run-store-it: UZI_STORE_IT_GROUP=$UZI_STORE_IT_GROUP: workersvc group member $m matched $n ALL_PKGS entries (want exactly 1)" >&2
          exit 2
        fi
        WS_PKGS+=("$m")
      done
      for p in "${ALL_PKGS[@]}"; do
        in_ws=0
        for m in "${WORKERSVC_GROUP[@]}"; do
          [ "$p" != "$m" ] || in_ws=1
        done
        [ "$in_ws" -eq 1 ] || REST_PKGS+=("$p")
      done
      # With unique ALL_PKGS and each member matching once, the groups partition the list;
      # the one remaining way to break that is an empty rest group.
      if [ "${#REST_PKGS[@]}" -eq 0 ]; then
        echo "run-store-it: the rest group is empty (ALL_PKGS holds only the workersvc group members)" >&2
        exit 2
      fi
      if [ "$UZI_STORE_IT_GROUP" = workersvc ]; then
        PKGS=("${WS_PKGS[@]}")
        for opt in "${OPT_PROOF_ENVS[@]}"; do
          if [ -n "${!opt:-}" ]; then
            echo "run-store-it: $opt is not allowed with UZI_STORE_IT_GROUP=workersvc (combined proofs follow the rest group or the full sweep)" >&2
            exit 2
          fi
        done
      else
        PKGS=("${REST_PKGS[@]}")
      fi
      ;;
    *)
      echo "run-store-it: invalid UZI_STORE_IT_GROUP='$UZI_STORE_IT_GROUP' (want workersvc or rest; unset it to run every package)" >&2
      exit 2
      ;;
  esac
fi

# Focused selection (UZI_STORE_IT_PKG / UZI_STORE_IT_RUN): validated before any docker
# call. ALL_PKGS stays the only package inventory.
FOCUS=
FOCUS_PKG=
RUN_RE='LiveDB$'
if [ -n "${UZI_STORE_IT_PKG+set}" ] || [ -n "${UZI_STORE_IT_RUN+set}" ]; then
  if [ -z "${UZI_STORE_IT_PKG+set}" ]; then
    echo "run-store-it: UZI_STORE_IT_RUN requires UZI_STORE_IT_PKG" >&2
    exit 2
  fi
  focus_matches=()
  for p in "${ALL_PKGS[@]}"; do
    [ "$p" != "./internal/${UZI_STORE_IT_PKG}/..." ] || focus_matches+=("$p")
  done
  if [ "${#focus_matches[@]}" -ne 1 ]; then
    focus_names=
    for p in "${ALL_PKGS[@]}"; do
      p="${p#./internal/}"
      focus_names+=" ${p%/...}"
    done
    echo "run-store-it: invalid UZI_STORE_IT_PKG='$UZI_STORE_IT_PKG' (want a bare package name, not a path; valid:${focus_names})" >&2
    exit 2
  fi
  if [ -n "${UZI_STORE_IT_GROUP+set}" ]; then
    echo "run-store-it: UZI_STORE_IT_PKG cannot be combined with UZI_STORE_IT_GROUP" >&2
    exit 2
  fi
  for opt in "${OPT_PROOF_ENVS[@]}"; do
    if [ -n "${!opt:-}" ]; then
      echo "run-store-it: $opt is not allowed with UZI_STORE_IT_PKG (focused runs execute no combined proofs)" >&2
      exit 2
    fi
  done
  if [ -n "${UZI_STORE_IT_RUN+set}" ]; then
    case "$UZI_STORE_IT_RUN" in
      "" | */*)
        echo "run-store-it: invalid UZI_STORE_IT_RUN='$UZI_STORE_IT_RUN' (want a non-empty top-level go -run regex without '/')" >&2
        exit 2
        ;;
    esac
    RUN_RE="$UZI_STORE_IT_RUN"
  fi
  FOCUS=1
  FOCUS_PKG="$UZI_STORE_IT_PKG"
  PKGS=("${focus_matches[0]}")
  FOCUS_BANNER="focused selection (package $FOCUS_PKG, -run $RUN_RE): NOT the full LiveDB sweep"
  say "$FOCUS_BANNER"
fi

cleanup() {
  local code=$?
  docker rm -f -v "$NAME" >/dev/null 2>&1 || true
  exit $code
}
trap cleanup EXIT

# Make sure the image is present BEFORE we start the container, so an image-fetch
# fault gets the same loud, framed INFRASTRUCTURE-FAILURE treatment as a readiness
# timeout (issue #171's contract) instead of dying at `docker run` with a raw
# daemon error — both are "no tests ran", not a test result. `docker image inspect`
# is a local no-op when the image is already cached (no registry call), so an
# offline host with the image present is unaffected; the pull only happens when the
# image is genuinely absent, and its progress is now visible rather than a silent
# stall behind the "starting throwaway Postgres" line.
if ! docker image inspect "$PGIMAGE" >/dev/null 2>&1; then
  say "pulling $PGIMAGE (not present locally)"
  if ! docker pull "$PGIMAGE"; then
    printf '\n\033[1;31m==> INFRASTRUCTURE FAILURE: could not pull %s. NO TESTS RAN.\033[0m\n' "$PGIMAGE" >&2
    printf '\033[1;31m==> This is NOT a test result. The throwaway Postgres image is unavailable\033[0m\n' >&2
    printf '\033[1;31m==> (registry unreachable, or an offline host with the image not cached).\033[0m\n' >&2
    exit 1
  fi
fi

say "starting throwaway Postgres ($NAME) on 127.0.0.1:$PORT"
# Give PostgreSQL dynamic shared memory headroom for concurrent readers.
docker run -d --rm --shm-size=1g --name "$NAME" \
  -e POSTGRES_USER=uzi -e POSTGRES_DB=uzi -e POSTGRES_PASSWORD="$PGPASS" \
  --mount "type=bind,source=$ROOT/e2e/test-database-marker.sql,target=/docker-entrypoint-initdb.d/10-uzi-test-database-marker.sql,readonly" \
  -p "127.0.0.1:$PORT:5432" "$PGIMAGE" >/dev/null

DSN="postgres://uzi:$PGPASS@127.0.0.1:$PORT/uzi?sslmode=disable"

say "waiting for Postgres to accept connections (up to ${PGWAIT}s)"
# -h 127.0.0.1 IS LOAD-BEARING (issue #2304): the postgres image's initdb runs a
# temporary server on the Unix socket only, so a socket probe can pass on it and
# the recheck below then lands in its shutdown, a false "never became ready" after
# a few seconds. TCP is up only on the final server.
for _ in $(seq 1 "$PGWAIT"); do
  docker exec "$NAME" pg_isready -h 127.0.0.1 -U uzi -d uzi >/dev/null 2>&1 && break
  sleep 1
done
if ! docker exec "$NAME" pg_isready -h 127.0.0.1 -U uzi -d uzi >/dev/null 2>&1; then
  # LOUD, unmistakable banner: a readiness timeout is an INFRASTRUCTURE fault,
  # not a test result. Without it the run ends with no package times and, to
  # whoever tallies the log, RUN=0 PASS=0 FAIL=0 — indistinguishable from the
  # false-green .claude/rules/go.md documents (unset UZI_TEST_DATABASE_URL, or a
  # -v-less grep). Keep this wording in sync with that passage.
  printf '\n\033[1;31m==> INFRASTRUCTURE FAILURE: throwaway Postgres never became ready within %ss. NO TESTS RAN.\033[0m\n' "$PGWAIT" >&2
  printf '\033[1;31m==> This is NOT a test result. A RUN=0 PASS=0 FAIL=0 tally here means the database never came up\033[0m\n' >&2
  printf '\033[1;31m==> (usually daemon contention), NOT that the suite passed or was skipped. Retry, or raise\033[0m\n' >&2
  printf '\033[1;31m==> UZI_STORE_IT_PG_WAIT_SECS (currently %s) to give a busy host more headroom.\033[0m\n' "$PGWAIT" >&2
  exit 1
fi

# The combined task proof uses the same isolated database, but stays outside the
# normal LiveDB$ sweep and requires Node only when explicitly enabled.
say "running the live-DB integration tests"
cd "$ROOT/api"
# -buildvcs=false: this linked worktree confuses go's VCS stamping (git run from
# $HOME); it only affects the embedded commit hash, never compile/test behavior.
#
# ./internal/handler/... joined ./internal/store/... for PRD #58 M2: the hosted
# provision quota is enforced by an advisory lock plus a guarded insert ACROSS one
# transaction, which lives in the handler (Handler.pool/.q are concrete types, so
# there is no fake-store seam) and whose race a fake store could never exhibit. -run
# filters by name, so only the *LiveDB tests run here — the rest of the handler
# suite stays in `go test ./...`.
#
# ./internal/forgesvc/... ./internal/schedsvc/... ./internal/workersvc/... joined
# 2026-09-02: 17 *LiveDB tests in those three packages were swept by NOTHING -- not
# here, not by ci.yml -- while their own skip messages named this script. A *LiveDB
# test in a package this line does not list never runs anywhere, and `go test
# ./...` prints `ok` for it all the same. When a *LiveDB test lands in a new
# package, add the package to ALL_PKGS (the one list; ci.yml carries none), in the
# same commit.
#
# -p 1 IS LOAD-BEARING, NOT A SPEED KNOB — do not drop it to parallelize the run.
# go test runs PACKAGE binaries concurrently by default, and these packages share
# one database (there is exactly one throwaway Postgres above). Concurrently: they
# all call store.Migrate, and goose races itself into "relation already exists";
# worse, the handler suite's resetUsers() TRUNCATEs users mid-flight under the store
# suite's fixtures, failing tests that have nothing to do with the change being
# made. Both were observed the first time this line swept two packages. -p 1
# serializes the binaries; tests within a package are already sequential.
#
# The shared database also means fixtures must not reuse literal UNIQUE values
# across packages: nothing truncates `workers` between binaries, so a worker row
# inserted with a fixed token_hash by one package's test is still there when the
# next package's test inserts the same literal (measured 2026-09-02: handler's
# denied_cli_dismiss and workersvc's task_review both used `[]byte{0x2}`, and the
# second one failed on the UNIQUE constraint). Derive token hashes from a fresh
# uuid, the way handler/hosted_provision_livedb_test.go documents.
#
# ALL_PKGS (near the top) is the ONE list (ci.yml runs this script, not a copy), and the
# per-package check below is what makes a stale list visible: a listed package that
# contributes zero *LiveDB tests prints `ok <pkg> 0.01s [no tests to run]`, which the
# aggregate exit code and the aggregate PASS count both read as green.
#
# PKGS, the selected group, is chosen before the database starts (UZI_STORE_IT_GROUP),
# so the per-package guards check exactly the group that ran. A new package lands in
# the `rest` group automatically.
# EXPLICIT XXXXXX template, NOT `mktemp -t <name>`: GNU coreutils rejects a `-t`
# template with too few X's (it needs >=3 consecutive; this one had none) with "too
# few X's in template", while BSD/macOS accepts it, so that form fails only on the
# Linux worker/CI, never a contributor's mac. Matches the idiom in
# scripts/scan-secrets.sh (commit f0e3c438) and is enforced by check:mktemp-portability.
LOG="$(mktemp "${TMPDIR:-/tmp}/uzi-store-it-log.XXXXXX")" || {
  echo "run-store-it: mktemp failed" >&2
  exit 1
}
# A focused log is retained on success and failure alike, so name it up front.
if [ -n "$FOCUS" ]; then
  printf 'Focused log (retained): %s\n' "$LOG"
fi
# Keep local LiveDB deadlines bounded per package. The integrated #3120 sweep
# exhausted workersvc's cumulative 30m budget before completion (the last test
# passes in isolation); allow 45m for the complete inventory. The #3343 baseline
# also exhausted store's 10m budget after 525 passing cases; its then-running test
# passes in isolation, so store got 20m (handler already had 20m from #3055).
# #4502 then saw store hit that
# 20m cap twice on main CI (runs 44541811624 at b2ae51d5 and 44561146162 at
# b4ebbd33, both ~1200.1s) while recent successful samples took 704.1-1162.9s, seven
# of nine at least 987s, prompting a 30m cap. Main at 9f93c988 then took 1732s
# for the same store tree that took 1152s at c7332170, and #4594 hit 30m twice.
# Allow 35m for store as headroom while #4142 tracks runtime reduction. Main at ddb179cd
# (v0.87.0-rc.28) then took 2020.3s of that 2100s budget, and later trees add more store
# LiveDB tests, so store gets 45m, as workersvc has.
# Handler then hit its 20m cap on main CI run 45915026653 (6eb2acf0, no test hung:
# the package ran out of time) after green main samples of 709-1005s and 862s
# on the PR run; allow 30m for handler as the same kind of headroom.
# Selection, assertions, race/skip checks and serialization stay the same. Other
# packages reset to 10m each iteration.
for p in "${PKGS[@]}"; do
  timeout=10m
  if [ "$p" = "./internal/store/..." ]; then
    timeout=45m
  elif [ "$p" = "./internal/handler/..." ]; then
    timeout=30m
  elif [ "$p" = "./internal/workersvc/..." ]; then
    timeout=45m
  fi
  UZI_TEST_DATABASE_URL="$DSN" go test -buildvcs=false -count=1 -v -race -p 1 \
    -timeout "$timeout" -run "$RUN_RE" "$p" 2>&1 | tee -a "$LOG"
done

FOCUS_NAMES=()
if [ -n "$FOCUS" ]; then
  # Top-level test names only (subtests carry a `/`). An empty grep must not abort
  # under pipefail, so it is tolerated and the empty result is checked explicitly.
  focus_raw="$(grep -E '^=== RUN   [^/[:space:]]+$' "$LOG" | sed 's/^=== RUN   //' || true)"
  if [ -n "$focus_raw" ]; then
    while IFS= read -r focus_line; do
      FOCUS_NAMES+=("$focus_line")
    done <<<"$focus_raw"
  fi
  if [ "${#FOCUS_NAMES[@]}" -eq 0 ]; then
    echo "focused selection matched no top-level test: UZI_STORE_IT_PKG=$FOCUS_PKG UZI_STORE_IT_RUN=${UZI_STORE_IT_RUN:-<unset>}" >&2
    exit 1
  fi
fi

# Gate on the gate. (1) Aggregate: the suite must have RUN
# something and SKIPPED nothing -- with the DSN unset or Postgres unreachable every test
# self-skips and `go test` still prints ok. (2) Per package: each listed package must
# have produced an `ok <pkg> <N>s` line with NO `[no tests to run]` suffix, so a package
# whose LiveDB tests were renamed, moved, or never existed cannot hide behind the others.
# The aggregate check (ran > 0, no skip at ANY indentation) is no longer duplicated in ci.yml.
if ! "$ROOT/scripts/livedb-skip-guard.sh" "$LOG"; then
  printf '\n\033[1;31m==> FAIL: the live-DB tests did not actually run against Postgres.\033[0m\n' >&2
  exit 1
fi
if [ -n "$FOCUS" ]; then
  say "$FOCUS_BANNER"
fi
for p in "${PKGS[@]}"; do
  root="github.com/vtmocanu/uzi/api/${p#./}"
  root="${root%/...}"
  if ! grep -qE "^ok[[:space:]]+${root}[[:space:]]+[0-9.]+s$" "$LOG"; then
    printf '\n\033[1;31m==> FAIL: %s reported no LiveDB test run (no plain "ok <pkg> <N>s" line; a "[no tests to run]" suffix means the package is listed but contributes nothing).\033[0m\n' "$root" >&2
    exit 1
  fi
done
if [ -n "$FOCUS" ]; then
  focus_bad=()
  for focus_name in "${FOCUS_NAMES[@]}"; do
    case "$focus_name" in
      *LiveDB) ;;
      *) focus_bad+=("$focus_name") ;;
    esac
  done
  if [ "${#focus_bad[@]}" -gt 0 ]; then
    echo "focused selection ran non-LiveDB top-level test(s): ${focus_bad[*]}" >&2
    exit 1
  fi
else
  rm -f "$LOG"
fi

if [ "${UZI_TASK_CHECKPOINT_RECOVERY_E2E:-}" = "1" ]; then
  mkdir -p "$ROOT/.uzi/scratch"
  TASK_CHECKPOINT_LOG="$(mktemp "$ROOT/.uzi/scratch/gate-log.XXXXXX")"
  printf 'Task checkpoint recovery proof log: %s\n' "$TASK_CHECKPOINT_LOG"
  task_checkpoint_rc=0
  UZI_TEST_DATABASE_URL="$DSN" go test -buildvcs=false -count=1 -v -race -p 1 \
    -timeout 15m -run '^TestTaskCheckpointCrossWorkerRecoveryE2E$' ./internal/workersvc/... \
    > "$TASK_CHECKPOINT_LOG" 2>&1 || task_checkpoint_rc=$?
  printf 'EXIT=%s\n' "$task_checkpoint_rc" >> "$TASK_CHECKPOINT_LOG"
  cat "$TASK_CHECKPOINT_LOG"
  if [ "$task_checkpoint_rc" -ne 0 ] ||
    grep -q -- '--- SKIP:' "$TASK_CHECKPOINT_LOG"; then
    echo "task checkpoint combined proof failed or skipped: $TASK_CHECKPOINT_LOG" >&2
    exit 1
  fi
  task_checkpoint_name=TestTaskCheckpointCrossWorkerRecoveryE2E
  task_checkpoint_cases=(
    "$task_checkpoint_name"
    "$task_checkpoint_name/creation-hooks"
    "$task_checkpoint_name/successful-write"
    "$task_checkpoint_name/successful-write/absent-exact-ref"
    "$task_checkpoint_name/successful-write/mismatched-exact-ref"
    "$task_checkpoint_name/successful-write/unrelated-workbranch"
    "$task_checkpoint_name/successful-write/runner-feed"
    "$task_checkpoint_name/first-write-refused"
    "$task_checkpoint_name/lost-ack-after-requeue"
  )
  for task_checkpoint_mode in successful-write first-write-refused lost-ack-after-requeue; do
    for task_checkpoint_old in ClaimRun ReadoptRunsFromSnapshot FrozenReadoptRunsFromSnapshot; do
      task_checkpoint_cases+=("$task_checkpoint_name/$task_checkpoint_mode/historical-$task_checkpoint_old")
    done
  done
  for task_checkpoint_case in "${task_checkpoint_cases[@]}"; do
    if ! grep -Fxq "=== RUN   $task_checkpoint_case" "$TASK_CHECKPOINT_LOG" ||
      ! grep -Eq "^[[:space:]]*--- PASS: $task_checkpoint_case \\(" "$TASK_CHECKPOINT_LOG"; then
      echo "task checkpoint combined proof missing RUN/PASS: $task_checkpoint_case ($TASK_CHECKPOINT_LOG)" >&2
      exit 1
    fi
  done
fi

# This opt-in leg shares the live throwaway DSN but is outside the LiveDB name
# filter. Existing Go-only CI lanes neither require Node nor prove this composition.
# It composes the real worker client (and, for the fresh resume proof, the real run runner)
# with the real handler and Postgres. The explicit -timeout bounds the whole leg (the fresh
# resume proof alone measured about 131s of test time (about 137s wall) under -race on one worker; every Node child is bounded
# separately by the test), where Go's default 10m would otherwise be the only fence.
if [ -n "${UZI_CODEX_REFRESH_LOSTREPLY_E2E:-}" ]; then
  E2E_LOG="$(mktemp "${TMPDIR:-/tmp}/codex-recovery-log.XXXXXX")"
  UZI_TEST_DATABASE_URL="$DSN" go test -buildvcs=false -count=1 -v -race -p 1 -timeout 30m \
    -run '^Test(Codex(RefreshLostReply|RetainedStop)|PrerequisiteClosureRelease|RecoveryRestoreWorkerClientSmall|FreshResumeSeparateWorker)E2E$' ./internal/handler/... 2>&1 | tee "$E2E_LOG"
  # A named RUN and PASS are mandatory; inspect all indentation levels for skips.
  if grep -q -- '--- SKIP:' "$E2E_LOG"; then
    echo "combined recovery proof skipped: $E2E_LOG" >&2
    exit 1
  fi
  for proof in TestCodexRefreshLostReplyE2E TestCodexRetainedStopE2E TestPrerequisiteClosureReleaseE2E TestRecoveryRestoreWorkerClientSmallE2E TestFreshResumeSeparateWorkerE2E; do
    if ! grep -Fxq "=== RUN   $proof" "$E2E_LOG" ||
      ! grep -q "^--- PASS: $proof " "$E2E_LOG"; then
      echo "combined recovery proof did not run and pass: $proof ($E2E_LOG)" >&2
      exit 1
    fi
  done
  # The fresh resume proof's subtests are each pinned by name: a renamed or dropped subtest must
  # fail here, not shrink the proof. Their PASS lines are indented (nested t.Run).
  fresh_resume_name=TestFreshResumeSeparateWorkerE2E
  fresh_resume_cases=(
    capture
    checkpoint_ref
    lost_seeded_reply_graceful_restart
    lost_seeded_reply_sigkill_restart
    changed_attempt_id
    unverifiable_bundle_abandon
    evidence_refused
    evidence_refused/expired
    evidence_refused/ambiguous
    evidence_refused/unbound
    stale_claim_refused
    w1_unchanged
    receipt_replay_current_authority
    receipt_replay_current_authority/cancel
    receipt_replay_current_authority/requeue_and_reclaim
  )
  for fresh_resume_case in "${fresh_resume_cases[@]}"; do
    if ! grep -Fxq "=== RUN   $fresh_resume_name/$fresh_resume_case" "$E2E_LOG" ||
      ! grep -Eq "^[[:space:]]*--- PASS: $fresh_resume_name/$fresh_resume_case \\(" "$E2E_LOG"; then
      echo "combined recovery proof did not run and pass: $fresh_resume_name/$fresh_resume_case ($E2E_LOG)" >&2
      exit 1
    fi
  done
  rm -f "$E2E_LOG"
fi

if [ "${UZI_HEARTBEAT_PROTOCOL_REFRESH_E2E:-}" = "1" ]; then
  mkdir -p "$ROOT/.uzi/scratch"
  E2E_LOG="$(mktemp "$ROOT/.uzi/scratch/heartbeat-protocol-refresh-log.XXXXXX")"
  UZI_TEST_DATABASE_URL="$DSN" go test -buildvcs=false -count=1 -v -race -p 1 \
    -run '^TestHeartbeatProtocolRefreshE2E$' ./internal/handler/... 2>&1 | tee "$E2E_LOG"
  if ! grep -q '^=== RUN   TestHeartbeatProtocolRefreshE2E$' "$E2E_LOG" ||
    ! grep -q '^--- PASS: TestHeartbeatProtocolRefreshE2E ' "$E2E_LOG" ||
    grep -q -- '--- SKIP:' "$E2E_LOG"; then
    echo "heartbeat protocol refresh proof did not run and pass without skips: $E2E_LOG" >&2
    exit 1
  fi
  rm -f "$E2E_LOG"
fi

# M1 composition proof: real GitHub collection, sealed storage and both worker
# reader adapters, including an actually reclaimed generation. Keep this log.
if [ "${UZI_CI_ARTIFACTS_E2E:-}" = "1" ]; then
  mkdir -p "$ROOT/.uzi/scratch"
  E2E_LOG="$(mktemp "$ROOT/.uzi/scratch/ci-artifacts-repair-log.XXXXXX")"
  printf 'CI artifact repair proof: revision=%s log=%s\n' "$(git -C "$ROOT" rev-parse HEAD)" "$E2E_LOG"
  UZI_TEST_DATABASE_URL="$DSN" go test -buildvcs=false -count=1 -v -race -p 1 \
    -run '^TestCIArtifactsRepairE2E$' ./internal/handler/... 2>&1 | tee "$E2E_LOG"
  if grep -q -- '--- SKIP:' "$E2E_LOG"; then
    echo "CI artifact repair proof skipped: $E2E_LOG" >&2
    exit 1
  fi
  for proof_case in TestCIArtifactsRepairE2E \
    TestCIArtifactsRepairE2E/claude/fresh TestCIArtifactsRepairE2E/claude/resume \
    TestCIArtifactsRepairE2E/codex/fresh TestCIArtifactsRepairE2E/codex/resume; do
    if ! grep -Fxq "=== RUN   $proof_case" "$E2E_LOG" ||
      ! grep -Eq "^[[:space:]]*--- PASS: $proof_case \\(" "$E2E_LOG"; then
      echo "CI artifact repair proof missing RUN/PASS for $proof_case: $E2E_LOG" >&2
      exit 1
    fi
  done
fi

# Explicit opt-in only: the ordinary Go-only LiveDB sweep does not prove this Node composition.
if [ "${UZI_STALE_WORKER_CANCEL_E2E:-}" = "1" ]; then
  mkdir -p "$ROOT/.uzi/scratch"
  E2E_LOG="$(mktemp "$ROOT/.uzi/scratch/gate-log.XXXXXX")"
  UZI_TEST_DATABASE_URL="$DSN" go test -buildvcs=false -count=1 -v -race -p 1 \
    -run '^TestStaleWorkerCancelE2E$' ./internal/handler/... 2>&1 | tee "$E2E_LOG"
  # Named positive controls, and zero skips at every indentation level.
  if ! grep -q '^=== RUN   TestStaleWorkerCancelE2E$' "$E2E_LOG" ||
    ! grep -q '^--- PASS: TestStaleWorkerCancelE2E ' "$E2E_LOG" ||
    grep -q -- '--- SKIP:' "$E2E_LOG"; then
    echo "stale worker cancel proof did not run and pass without skips: $E2E_LOG" >&2
    exit 1
  fi
  for fixture_case in plan-empty question-empty stale-generation ordinary-outage; do
    if ! grep -q "^=== RUN   TestStaleWorkerCancelE2E/$fixture_case$" "$E2E_LOG" ||
      ! grep -q -- "--- PASS: TestStaleWorkerCancelE2E/$fixture_case " "$E2E_LOG"; then
      echo "stale worker cancel case did not run and pass: $fixture_case ($E2E_LOG)" >&2
      exit 1
    fi
  done
  printf 'Stale worker cancel combined proof log: %s\n' "$E2E_LOG"
fi

if [ -n "$FOCUS" ]; then
  printf '\n\033[32mFocused LiveDB selection passed (package %s, -run %s); this is not the full sweep.\033[0m\n' "$FOCUS_PKG" "$RUN_RE"
  printf 'Ran: %s\n' "${FOCUS_NAMES[*]}"
  printf 'Log: %s\n' "$LOG"
  exit 0
fi
printf '\n\033[32mStore integration tests passed.\033[0m\n'
