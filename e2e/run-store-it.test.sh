#!/usr/bin/env bash
# Behavioral regression tests for run-store-it.sh (teardown and the #2304 TCP readiness probe),
# driven by a FAKE `docker` on PATH. Proves the EXIT-trap cleanup removes the
# container's ANONYMOUS DATA VOLUME (docker rm -v), not just the container -- the
# leak that filled the worker's Docker data-root before this fix. No real docker
# daemon, no Postgres and no real `go test`: fakes exercise readiness failures
# and the ready-server package sweep, including timeout and aggregate-log guards.
# Exits non-zero on any failed assertion.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="$HERE/run-store-it.sh"

ROOT="$(cd "$HERE/.." && pwd)"
mkdir -p "$ROOT/.uzi/scratch"
TMP="$(mktemp -d "$ROOT/.uzi/scratch/store-it-test.XXXXXX")"
export TMPDIR="$TMP"
trap 'rm -rf "$TMP"' EXIT

FAKEBIN="$TMP/bin"
mkdir -p "$FAKEBIN"
LOG="$TMP/docker.log"

# Fake docker. Every invocation appends its argv to $LOG (a FILE, so it survives
# the real cleanup's `>/dev/null 2>&1` redirect), then returns per-subcommand:
#   image -> 0  (image present; the pull block is skipped)
#   run   -> 0  (container "started")
#   exec  -> 1  (pg_isready never ready -> readiness timeout -> exit 1 -> trap)
#   rm    -> 0  (record the teardown)
# UNquoted heredoc: $LOG expands now (test time); the fake's own \$* / \$1 stay
# literal for run time.
cat > "$FAKEBIN/docker" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> '$LOG'
if [ "\$1" = run ]; then printf '%s\0' "\$@" > '$TMP/run.argv'; fi
case "\$1" in
  image) exit 0 ;;
  run)   exit 0 ;;
  exec)  exit 1 ;;
  rm)    exit 0 ;;
  *)     exit 0 ;;
esac
EOF
chmod +x "$FAKEBIN/docker"

PATH="$FAKEBIN:$PATH"
export PATH
# Every scenario before the group section below runs with the group UNSET (the full
# sweep), whatever the calling environment carries.
unset UZI_STORE_IT_GROUP UZI_STORE_IT_PKG UZI_STORE_IT_RUN

fails=0

# Drive the real script: readiness times out in ~1s (PGWAIT=1), so it exits 1 down
# the infrastructure-failure path, firing the EXIT trap (cleanup). A non-zero exit
# is expected; `|| true` keeps `set -e` from aborting the test on it.
UZI_STORE_IT_PG_WAIT_SECS=1 bash "$SCRIPT" >/dev/null 2>&1 || true

# Assert exact argument boundaries; a flattened $* log cannot prove the mount.
python3 - "$TMP/run.argv" "$ROOT" <<'PYARGV'
import pathlib, sys
args = pathlib.Path(sys.argv[1]).read_bytes().split(b'\0')[:-1]
mount = ('type=bind,source=' + sys.argv[2] + '/e2e/test-database-marker.sql,'
         'target=/docker-entrypoint-initdb.d/10-uzi-test-database-marker.sql,readonly').encode()
assert args.count(b'--mount') == 1, args
assert args[args.index(b'--mount') + 1] == mount, args
print('PASS: exact read-only initialization marker mount argv')
PYARGV

rm_count="$(grep -c '^rm ' "$LOG" || true)"
rm_line="$(grep -m1 '^rm ' "$LOG" || true)"

if [ "$rm_count" = "1" ]; then
  printf 'PASS: cleanup ran exactly one `docker rm`\n'
else
  printf 'FAIL: expected exactly one `docker rm`, got %s\n' "$rm_count"
  fails=$((fails + 1))
fi

# THE REGRESSION: the teardown must remove the anonymous volume (docker rm -v),
# not just the container. RED on the pre-fix `docker rm -f "$NAME"`.
case " $rm_line " in
  *" -v "*) printf 'PASS: `docker rm` carries -v (anonymous volume removed)\n' ;;
  *)        printf 'FAIL: `docker rm` is missing -v -> anonymous volume leaks: %s\n' "$rm_line"
            fails=$((fails + 1)) ;;
esac

case "$rm_line" in
  *uzi-store-it-*) printf 'PASS: teardown targets the throwaway container by name\n' ;;
  *)               printf 'FAIL: teardown did not target uzi-store-it-<pid>: %s\n' "$rm_line"
                   fails=$((fails + 1)) ;;
esac

# Issue #2304: the readiness probe must use TCP. The fake models the postgres
# image's startup timeline on a shared tick (one per `docker exec`): tick 1 is
# initdb's temporary server (Unix socket only), ticks 2-3 its shutdown (nothing
# answers), tick 4+ the final server (socket and TCP). A socket-only probe passes on
# tick 1 and its recheck fails on tick 2: the false timeout. A TCP probe waits for
# tick 4. A fake `go` records that the script got past readiness.
LOG2="$TMP/docker2.log"
TICK="$TMP/tick"
echo 0 > "$TICK"
FAKEBIN2="$TMP/bin2"
mkdir -p "$FAKEBIN2"
cat > "$FAKEBIN2/docker" <<EOF
#!/usr/bin/env bash
printf '%s\n' "\$*" >> '$LOG2'
case "\$1" in
  exec)
    t=\$((\$(cat '$TICK') + 1)); echo "\$t" > '$TICK'
    tcp=0; case " \$* " in *" -h 127.0.0.1 "*) tcp=1 ;; esac
    if [ "\$t" -ge 4 ]; then exit 0; fi
    if [ "\$t" -eq 1 ] && [ "\$tcp" -eq 0 ]; then exit 0; fi
    exit 1 ;;
  *) exit 0 ;;
esac
EOF
cat > "$FAKEBIN2/go" <<EOF
#!/usr/bin/env bash
printf 'go %s\n' "\$*" >> '$LOG2'
EOF
chmod +x "$FAKEBIN2/docker" "$FAKEBIN2/go"

# The fake go prints no test output, so the script fails later at its skip guard;
# only whether it reached go matters here.
out="$(PATH="$FAKEBIN2:$PATH" UZI_STORE_IT_PG_WAIT_SECS=10 bash "$SCRIPT" 2>&1 || true)"
if grep -q '^go test' "$LOG2" && ! printf '%s' "$out" | grep -q 'never became ready'; then
  printf 'PASS: readiness waits for the final TCP server, not initdb'"'"'s temporary socket server\n'
else
  printf 'FAIL: readiness accepted initdb'"'"'s temporary server and timed out on its shutdown (#2304)\n'
  fails=$((fails + 1))
fi

# Issue #2378 (reshaped by #2561): CI no longer starts its own step-managed database
# for the LiveDB sweep. The single CI execution runs this script, so readiness lives
# only here and the #2304 case above is the behavioral proof for CI too. Pin both
# halves of that: the workflow carries no inline Postgres readiness probe or database
# container of its own (a second, untested probe would be a second place for the
# socket-versus-TCP bug), and this script's probes all use TCP (`-h 127.0.0.1`). Only database
# containers count: unrelated `docker run` lines elsewhere in the workflow are fine.
ci_probes="$(grep -v '^[[:space:]]*#' "$HERE/../.github/workflows/ci.yml" | grep -cE 'pg_isready|--name ci-pg|docker run[^#]*(postgres|PG_IMAGE)' || true)"
script_probes="$(grep -c 'pg_isready' "$SCRIPT" || true)"
script_tcp_probes="$(grep -c 'pg_isready -h 127.0.0.1 ' "$SCRIPT" || true)"
if [ "$ci_probes" -eq 0 ] && [ "$script_probes" -ge 1 ] && [ "$script_probes" -eq "$script_tcp_probes" ]; then
  printf 'PASS: readiness is owned by run-store-it.sh alone (no inline CI probe; every script probe is TCP)\n'
else
  printf 'FAIL: CI carries %s inline Postgres probe/container line(s) (want 0); script probes %s, TCP %s (#2561)\n' \
    "$ci_probes" "$script_probes" "$script_tcp_probes"
  fails=$((fails + 1))
fi

# Issue #2665: a ready server exposes the public Docker/Go seams without waiting
# for real LiveDB tests. Each scenario is bounded to thirteen package calls plus the
# optional handler call; a failed scenario is recorded without blocking siblings.
READYBIN="$TMP/ready-bin"
mkdir -p "$READYBIN"
cat > "$READYBIN/docker" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >> "$CASE_DIR/docker.log"
exit 0
STUB
cat > "$READYBIN/go" <<'STUB'
#!/usr/bin/env bash
printf '%s' "${UZI_TEST_DATABASE_URL:-}" >> "$CASE_DIR/go.log"
printf '\t%s' "$@" >> "$CASE_DIR/go.log"
printf '\n' >> "$CASE_DIR/go.log"
pkg="${!#}"
root="github.com/vtmocanu/uzi/api/${pkg#./}"
root="${root%/...}"
name=TestSweepLiveDB
case " $* " in
  *" ^TestTaskCheckpointCrossWorkerRecoveryE2E$ "*)
    name=TestTaskCheckpointCrossWorkerRecoveryE2E
    if [ "$SCENARIO" = checkpoint-go-fail ]; then echo "checkpoint process failed"; exit 9; fi
    cases=(
      "$name" "$name/creation-hooks"
      "$name/successful-write" "$name/successful-write/absent-exact-ref"
      "$name/successful-write/mismatched-exact-ref" "$name/successful-write/unrelated-workbranch"
      "$name/successful-write/runner-feed"
      "$name/first-write-refused" "$name/lost-ack-after-requeue"
    )
    for mode in successful-write first-write-refused lost-ack-after-requeue; do
      for old in ClaimRun ReadoptRunsFromSnapshot FrozenReadoptRunsFromSnapshot; do
        cases+=("$name/$mode/historical-$old")
      done
    done
    for proof in "${cases[@]}"; do
      if [ "$SCENARIO" != checkpoint-missing-run ] || [ "$proof" != "$MISSING_CASE" ]; then
        echo "=== RUN   $proof"
      fi
      if [ "$SCENARIO" != checkpoint-missing-pass ] || [ "$proof" != "$MISSING_CASE" ]; then
        echo "        --- PASS: $proof (0.01s)"
      fi
    done
    case "$SCENARIO" in
      checkpoint-top-skip) echo "--- SKIP: $name (0.01s)" ;;
      checkpoint-deep-skip) printf '\t            --- SKIP: %s/child (0.01s)\n' "$name" ;;
    esac
    printf 'ok\t%s\t0.01s\n' "$root"
    exit 0 ;;
  *" ^TestCIArtifactsRepairE2E$ "*)
    name=TestCIArtifactsRepairE2E
    if [ "$SCENARIO" = artifact-go-fail ]; then echo "artifact process failed"; exit 9; fi
    if [ "$SCENARIO" != artifact-top-run ]; then echo "=== RUN   $name"; fi
    for leaf in claude/fresh claude/resume codex/fresh codex/resume; do
      if [ "$SCENARIO" != artifact-leaf-run ] || [ "$leaf" != codex/resume ]; then
        echo "=== RUN   $name/$leaf"
      fi
      if [ "$SCENARIO" != artifact-leaf-pass ] || [ "$leaf" != codex/resume ]; then
        echo "        --- PASS: $name/$leaf (0.01s)"
      fi
    done
    if [ "$SCENARIO" != artifact-top-pass ]; then echo "--- PASS: $name (0.01s)"; fi
    case "$SCENARIO" in
      artifact-top-skip) echo "--- SKIP: $name (0.01s)" ;;
      artifact-sub-skip) echo "            --- SKIP: $name/codex/resume (0.01s)" ;;
    esac
    printf 'ok\t%s\t0.01s\n' "$root"
    exit 0 ;;
  *" ^Test(Codex(RefreshLostReply|RetainedStop)|PrerequisiteClosureRelease|RecoveryRestoreWorkerClientSmall|FreshResumeSeparateWorker)E2E$ "*)
    if [ "$SCENARIO" = retained-go-fail ]; then echo "retained process failed"; exit 9; fi
    for name in TestCodexRefreshLostReplyE2E TestCodexRetainedStopE2E TestPrerequisiteClosureReleaseE2E TestRecoveryRestoreWorkerClientSmallE2E TestFreshResumeSeparateWorkerE2E; do
      if { [ "$name" != TestCodexRetainedStopE2E ] || [ "$SCENARIO" != retained-missing-run ]; } &&
        { [ "$name" != TestPrerequisiteClosureReleaseE2E ] || [ "$SCENARIO" != retained-missing-closure-run ]; }; then
        echo "=== RUN   $name"
      fi
      if [ "$name" != TestCodexRetainedStopE2E ] || [ "$SCENARIO" != retained-missing-pass ]; then
        echo "--- PASS: $name (0.01s)"
      fi
    done
    # The fresh resume proof's pinned subtests; a scenario drops one subtest's RUN or PASS line.
    fresh=TestFreshResumeSeparateWorkerE2E
    for sub in capture checkpoint_ref lost_seeded_reply_graceful_restart lost_seeded_reply_sigkill_restart changed_attempt_id \
      unverifiable_bundle_abandon evidence_refused evidence_refused/expired evidence_refused/ambiguous evidence_refused/unbound \
      stale_claim_refused w1_unchanged receipt_replay_current_authority receipt_replay_current_authority/cancel \
      receipt_replay_current_authority/requeue_and_reclaim; do
      if [ "$SCENARIO" != retained-missing-fresh-subtest-run ] || [ "$sub" != changed_attempt_id ]; then
        echo "=== RUN   $fresh/$sub"
      fi
      if [ "$SCENARIO" != retained-missing-fresh-subtest-pass ] || [ "$sub" != evidence_refused/unbound ]; then
        echo "    --- PASS: $fresh/$sub (0.01s)"
      fi
    done
    case "$SCENARIO" in
      retained-top-skip) echo "--- SKIP: TestCodexRetainedStopE2E (0.01s)" ;;
      retained-sub-skip) echo "    --- SKIP: TestCodexRetainedStopE2E/child (0.01s)" ;;
    esac
    printf 'ok\t%s\t0.01s\n' "$root"
    exit 0 ;;
esac
if [ "$SCENARIO" = go-fail ] && [ "$pkg" = ./internal/forgesvc/... ]; then
  echo "simulated Go failure" >&2
  exit 7
fi
if [ "$pkg" = ./internal/store/... ]; then
  case "$SCENARIO" in
    no-tests) printf 'ok\t%s\t0.01s [no tests to run]\n' "$root"; exit 0 ;;
    missing-ok) echo "=== RUN   $name"; echo "--- PASS: $name (0.01s)"; exit 0 ;;
    top-skip) echo "--- SKIP: $name (0.01s)" ;;
    sub-skip) echo "    --- SKIP: $name/child (0.01s)" ;;
  esac
fi
case " $* " in *" ^TestFooLiveDB$ "*) name=TestFooLiveDB ;; esac
case "$SCENARIO" in
  focus-nonlivedb)
    echo "=== RUN   TestUnitThing"; echo "--- PASS: TestUnitThing (0.01s)"
    printf 'ok\t%s\t0.01s\n' "$root"; exit 0 ;;
  focus-no-tests) printf 'ok\t%s\t0.01s [no tests to run]\n' "$root"; exit 0 ;;
  focus-skip)
    echo "=== RUN   TestFooLiveDB"; echo "--- SKIP: TestFooLiveDB (0.01s)"
    printf 'ok\t%s\t0.01s\n' "$root"; exit 0 ;;
  focus-mixed)
    echo "=== RUN   $name"; echo "--- PASS: $name (0.01s)"
    echo "=== RUN   TestUnitThing"; echo "--- PASS: TestUnitThing (0.01s)"
    printf 'ok\t%s\t0.01s\n' "$root"; exit 0 ;;
esac
echo "=== RUN   $name"
if [ "$SCENARIO" = focus-subtests ]; then
  echo "=== RUN   $name/child_case"
  echo "=== PAUSE $name/child_case"
  echo "=== CONT  $name/child_case"
  echo "    --- PASS: $name/child_case (0.01s)"
fi
echo "--- PASS: $name (0.01s)"
printf 'ok\t%s\t0.01s\n' "$root"
STUB
chmod +x "$READYBIN/docker" "$READYBIN/go"

assert_case() {
  local message="$1"
  shift
  if "$@"; then
    printf 'PASS: %s (%s)\n' "$message" "$scenario"
  else
    printf 'FAIL: %s (%s)\n' "$message" "$scenario"
    fails=$((fails + 1))
  fi
}

# Explicit expected order, independent of the runner's PKGS array.
expected_pkgs=(store handler forgesvc evalsvc schedsvc workersvc recovery poller hostedsvc issuetrackersvc runlifecycle weeklywarn analyticsprecompute)
for scenario in success optional retained-missing-run retained-missing-closure-run retained-missing-pass retained-missing-fresh-subtest-run retained-missing-fresh-subtest-pass retained-top-skip retained-sub-skip retained-go-fail go-fail no-tests missing-ok top-skip sub-skip; do
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir"
  optional=""
  if [ "$scenario" != success ]; then optional=1; fi
  rc=0
  PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$scenario" TMPDIR="$case_dir" \
    UZI_STORE_IT_PG_WAIT_SECS=1 UZI_CODEX_REFRESH_LOSTREPLY_E2E="$optional" UZI_CI_ARTIFACTS_E2E="" \
    bash "$SCRIPT" > "$case_dir/output" 2>&1 || rc=$?

  dsn="$(cut -f1 "$case_dir/go.log" | head -n 1)"
  assert_case "Go receives a nonempty throwaway DSN" test -n "$dsn"
  case "$dsn" in
    postgres://uzi:*@127.0.0.1:*/uzi?sslmode=disable) ;;
    *) printf 'FAIL: unexpected DSN (%s)\n' "$scenario"; fails=$((fails + 1)) ;;
  esac
  : > "$case_dir/expected"
  for pkg in "${expected_pkgs[@]}"; do
    limit=10m
    if [ "$pkg" = store ]; then limit=45m; fi
    if [ "$pkg" = handler ]; then limit=30m; fi
    if [ "$pkg" = workersvc ]; then limit=45m; fi
    printf '%s\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-timeout\t%s\t-run\tLiveDB$\t./internal/%s/...\n' \
      "$dsn" "$limit" "$pkg" >> "$case_dir/expected"
    if [ "$scenario" = go-fail ] && [ "$pkg" = forgesvc ]; then break; fi
  done
  if [ "$scenario" = optional ] || [[ "$scenario" = retained-* ]]; then
    # The optional leg retains its own selector and an explicit 30m timeout.
    printf '%s\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-timeout\t30m\t-run\t^Test(Codex(RefreshLostReply|RetainedStop)|PrerequisiteClosureRelease|RecoveryRestoreWorkerClientSmall|FreshResumeSeparateWorker)E2E$\t./internal/handler/...\n' \
      "$dsn" >> "$case_dir/expected"
  fi
  assert_case "ordered calls, exact flags, timeout reset and shared DSN" \
    cmp -s "$case_dir/expected" "$case_dir/go.log"

  rm_count="$(grep -c '^rm ' "$case_dir/docker.log" || true)"
  assert_case "cleanup runs once" test "$rm_count" -eq 1
  assert_case "cleanup targets the started container and anonymous volume" \
    awk '/^run / { for (i=1; i<NF; i++) if ($i=="--name") name=$(i+1) }
         /^rm / { if ($0 == "rm -f -v " name && name != "") found=1 }
         END { exit !found }' "$case_dir/docker.log"

  case "$scenario" in
    success|optional)
      assert_case "successful sweep exits zero" test "$rc" -eq 0
      assert_case "aggregate log contains all thirteen passes" \
        grep -qF 'LiveDB: 13 passed, 0 skipped' "$case_dir/output"
      assert_case "success banner appears" grep -qF 'Store integration tests passed.' "$case_dir/output"
      assert_case "successful log files removed" \
        test -z "$(find "$case_dir" -name '*-log.*' -print)"
      ;;
    *)
      assert_case "failed sweep exits nonzero" test "$rc" -ne 0
      assert_case "failure suppresses success banner" \
        test "$(grep -cF 'Store integration tests passed.' "$case_dir/output" || true)" -eq 0
      # Exact go.log comparison above also proves no optional call after failure.
      case "$scenario" in
        retained-go-fail)
          assert_case "optional Go failure survives tee" test "$rc" -eq 9
          ;;
        retained-missing-run|retained-missing-closure-run|retained-missing-pass|retained-missing-fresh-subtest-run|retained-missing-fresh-subtest-pass|retained-top-skip|retained-sub-skip)
          assert_case "retained proof guard reports missing evidence or skip" \
            grep -qE 'combined recovery proof (skipped|did not run and pass)' "$case_dir/output"
          ;;
        go-fail)
          assert_case "Go's nonzero exit survives tee" test "$rc" -eq 7
          assert_case "aggregate log retains early output and failing stderr" \
            grep -qF 'simulated Go failure' "$case_dir"/uzi-store-it-log.*
          assert_case "aggregate log retains prior package output" \
            grep -qF 'github.com/vtmocanu/uzi/api/internal/store' "$case_dir"/uzi-store-it-log.*
          ;;
        no-tests|missing-ok)
          assert_case "per-package guard rejects absent plain ok despite later passes" \
            grep -qF 'internal/store reported no LiveDB test run' "$case_dir/output"
          ;;
        top-skip|sub-skip)
          assert_case "aggregate guard retains and rejects an early skip at any depth" \
            grep -qF 'LiveDB: 13 passed, 1 skipped' "$case_dir/output"
          ;;
      esac
      ;;
  esac
done

# The artifact leg must prove each named case, not merely a green test process.
for scenario in artifact-success artifact-disabled artifact-go-fail artifact-top-run artifact-top-pass artifact-leaf-run artifact-leaf-pass artifact-top-skip artifact-sub-skip; do
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir"
  enabled=1
  if [ "$scenario" = artifact-disabled ]; then enabled=2; fi
  rc=0
  PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$scenario" TMPDIR="$case_dir" \
    UZI_STORE_IT_PG_WAIT_SECS=1 UZI_CODEX_REFRESH_LOSTREPLY_E2E="" UZI_HEARTBEAT_PROTOCOL_REFRESH_E2E="" \
    UZI_CI_ARTIFACTS_E2E="$enabled" bash "$SCRIPT" > "$case_dir/output" 2>&1 || rc=$?
  dsn="$(cut -f1 "$case_dir/go.log" | head -n 1)"
  : > "$case_dir/expected"
  for pkg in "${expected_pkgs[@]}"; do
    limit=10m
    if [ "$pkg" = store ]; then limit=45m; fi
    if [ "$pkg" = handler ]; then limit=30m; fi
    if [ "$pkg" = workersvc ]; then limit=45m; fi
    printf '%s\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-timeout\t%s\t-run\tLiveDB$\t./internal/%s/...\n' \
      "$dsn" "$limit" "$pkg" >> "$case_dir/expected"
  done
  if [ "$enabled" = 1 ]; then
    printf '%s\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-run\t^TestCIArtifactsRepairE2E$\t./internal/handler/...\n' \
      "$dsn" >> "$case_dir/expected"
  fi
  assert_case "artifact opt-in exact selector, flags and shared DSN" cmp -s "$case_dir/expected" "$case_dir/go.log"
  case "$scenario" in
    artifact-success|artifact-disabled)
      assert_case "valid or disabled proof permits success" test "$rc" -eq 0 ;;
    artifact-go-fail)
      assert_case "artifact Go failure survives tee" test "$rc" -eq 9 ;;
    *) assert_case "missing proof or any skip rejects success" test "$rc" -ne 0 ;;
  esac
  if [ "$rc" -ne 0 ]; then
    assert_case "failed artifact proof suppresses success banner" \
      test "$(grep -cF 'Store integration tests passed.' "$case_dir/output" || true)" -eq 0
  fi
  proof_log="$(sed -n 's/^CI artifact repair proof:.* log=//p' "$case_dir/output")"
  if [ "$enabled" = 1 ]; then
    case "$proof_log" in
      "$ROOT"/.uzi/scratch/ci-artifacts-repair-log.*)
        assert_case "artifact transcript remains available" test -f "$proof_log"
        rm -f "$proof_log" ;; # only this fake invocation's owned transcript
      *) printf 'FAIL: artifact transcript path missing (%s)\n' "$scenario"; fails=$((fails + 1)) ;;
    esac
  else assert_case "non-1 value does not enable artifact proof" test -z "$proof_log"; fi
done

# Required-name omission controls cover every named case, independently for RUN
# and PASS, as well as process failure and skips at arbitrary indentation.
checkpoint_name=TestTaskCheckpointCrossWorkerRecoveryE2E
checkpoint_cases=(
  "$checkpoint_name" "$checkpoint_name/creation-hooks"
  "$checkpoint_name/successful-write"
  "$checkpoint_name/successful-write/absent-exact-ref"
  "$checkpoint_name/successful-write/mismatched-exact-ref"
  "$checkpoint_name/successful-write/unrelated-workbranch"
  "$checkpoint_name/successful-write/runner-feed"
  "$checkpoint_name/first-write-refused" "$checkpoint_name/lost-ack-after-requeue"
)
for checkpoint_mode in successful-write first-write-refused lost-ack-after-requeue; do
  for checkpoint_old in ClaimRun ReadoptRunsFromSnapshot FrozenReadoptRunsFromSnapshot; do
    checkpoint_cases+=("$checkpoint_name/$checkpoint_mode/historical-$checkpoint_old")
  done
done
for scenario in checkpoint-success checkpoint-disabled checkpoint-go-fail checkpoint-top-skip checkpoint-deep-skip checkpoint-missing-run checkpoint-missing-pass; do
  missing_cases=("")
  if [[ "$scenario" = checkpoint-missing-* ]]; then missing_cases=("${checkpoint_cases[@]}"); fi
  for missing in "${missing_cases[@]}"; do
    case_dir="$(mktemp -d "$TMP/checkpoint-case.XXXXXX")"
    enabled=1
    if [ "$scenario" = checkpoint-disabled ]; then enabled=2; fi
    rc=0
    PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$scenario" MISSING_CASE="$missing" \
      TMPDIR="$case_dir" UZI_STORE_IT_PG_WAIT_SECS=1 \
      UZI_CODEX_REFRESH_LOSTREPLY_E2E="" UZI_HEARTBEAT_PROTOCOL_REFRESH_E2E="" \
      UZI_CI_ARTIFACTS_E2E="" UZI_STALE_WORKER_CANCEL_E2E="" \
      UZI_TASK_CHECKPOINT_RECOVERY_E2E="$enabled" bash "$SCRIPT" > "$case_dir/output" 2>&1 || rc=$?
    if [ "$scenario" = checkpoint-success ] || [ "$scenario" = checkpoint-disabled ]; then
      assert_case "checkpoint success/disabled exits zero" test "$rc" -eq 0
    else
      assert_case "checkpoint invalid evidence fails: $missing" test "$rc" -ne 0
    fi
    calls="$(wc -l < "$case_dir/go.log")"
    if [ "$enabled" = 1 ]; then
      assert_case "normal thirteen packages plus checkpoint leg" test "$calls" -eq 14
      assert_case "checkpoint command bounded, uncached, serialized, race-enabled" \
        grep -Fq "$(printf '\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-timeout\t15m\t-run\t^TestTaskCheckpointCrossWorkerRecoveryE2E$\t./internal/workersvc/...')" "$case_dir/go.log"
      proof_log="$(awk '/^Task checkpoint recovery proof log: / {print $NF}' "$case_dir/output")"
      assert_case "checkpoint log retained" test -f "$proof_log"
      case "$proof_log" in "$ROOT/.uzi/scratch/"*) rm -f "$proof_log" ;; esac
    else
      assert_case "non-1 value leaves thirteen-package sweep unchanged" test "$calls" -eq 13
    fi
  done
done

# Issue #4232: UZI_STORE_IT_GROUP splits the sweep across CI's two LiveDB jobs.
# Unset (above, and the explicit `unset` case here) runs all thirteen packages; the two
# named groups partition them; the empty string, any other value, and an opt-in proof
# with the workersvc group refuse with exit 2 before Docker starts a database.
group_line() { # $1 dsn, $2 package, $3 timeout
  printf '%s\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-timeout\t%s\t-run\tLiveDB$\t./internal/%s/...\n' "$1" "$3" "$2"
}
for scenario in group-unset group-workersvc group-rest group-rest-proof group-empty group-invalid group-workersvc-proof group-workersvc-checkpoint; do
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir"
  group_env=(env -u UZI_STORE_IT_GROUP -u UZI_STORE_IT_PKG -u UZI_STORE_IT_RUN)
  proof="" checkpoint=""
  case "$scenario" in
    group-workersvc) group_env=(env UZI_STORE_IT_GROUP=workersvc) ;;
    group-rest) group_env=(env UZI_STORE_IT_GROUP=rest) ;;
    group-rest-proof) group_env=(env UZI_STORE_IT_GROUP=rest); proof=1 ;;
    group-empty) group_env=(env UZI_STORE_IT_GROUP=) ;;
    group-invalid) group_env=(env UZI_STORE_IT_GROUP=a) ;;
    group-workersvc-proof) group_env=(env UZI_STORE_IT_GROUP=workersvc); proof=1 ;;
    group-workersvc-checkpoint) group_env=(env UZI_STORE_IT_GROUP=workersvc); checkpoint=1 ;;
  esac
  rc=0
  "${group_env[@]}" PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$scenario" TMPDIR="$case_dir" \
    UZI_STORE_IT_PG_WAIT_SECS=1 UZI_CODEX_REFRESH_LOSTREPLY_E2E="$proof" UZI_HEARTBEAT_PROTOCOL_REFRESH_E2E="" \
    UZI_CI_ARTIFACTS_E2E="" UZI_STALE_WORKER_CANCEL_E2E="" UZI_TASK_CHECKPOINT_RECOVERY_E2E="$checkpoint" \
    bash "$SCRIPT" > "$case_dir/output" 2>&1 || rc=$?
  case "$scenario" in
    group-empty|group-invalid|group-workersvc-proof|group-workersvc-checkpoint)
      assert_case "invalid group selection exits 2" test "$rc" -eq 2
      assert_case "invalid group selection starts no database" \
        bash -c '! grep -qs "^run " "$1"' _ "$case_dir/docker.log"
      assert_case "invalid group selection runs no Go" test ! -e "$case_dir/go.log"
      continue ;;
  esac
  assert_case "valid group selection exits zero" test "$rc" -eq 0
  dsn="$(cut -f1 "$case_dir/go.log" | head -n 1)"
  : > "$case_dir/expected"
  case "$scenario" in
    group-unset) want=(store:45m handler:30m forgesvc:10m evalsvc:10m schedsvc:10m workersvc:45m recovery:10m poller:10m hostedsvc:10m issuetrackersvc:10m runlifecycle:10m weeklywarn:10m analyticsprecompute:10m) ;;
    group-workersvc) want=(workersvc:45m handler:30m) ;;
    group-rest|group-rest-proof) want=(store:45m forgesvc:10m evalsvc:10m schedsvc:10m recovery:10m poller:10m hostedsvc:10m issuetrackersvc:10m runlifecycle:10m weeklywarn:10m analyticsprecompute:10m) ;;
  esac
  for entry in "${want[@]}"; do group_line "$dsn" "${entry%%:*}" "${entry#*:}" >> "$case_dir/expected"; done
  if [ "$scenario" = group-rest-proof ]; then
    printf '%s\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-timeout\t30m\t-run\t^Test(Codex(RefreshLostReply|RetainedStop)|PrerequisiteClosureRelease|RecoveryRestoreWorkerClientSmall|FreshResumeSeparateWorker)E2E$\t./internal/handler/...\n' \
      "$dsn" >> "$case_dir/expected"
  fi
  assert_case "group runs exactly its packages in order, then any proof, on one DSN" \
    cmp -s "$case_dir/expected" "$case_dir/go.log"
  assert_case "group aggregate guard counts only the selected packages" \
    grep -qF "LiveDB: ${#want[@]} passed, 0 skipped" "$case_dir/output"
done

# The workersvc group (workersvc then handler) is derived from ALL_PKGS, not a second
# list: a copy of the script whose ALL_PKGS lost (or duplicated) a member must refuse
# BOTH groups before Docker, so the groups can never leave a gap or an overlap.
for scenario in group-workersvc-missing group-workersvc-duplicate group-handler-missing group-handler-duplicate group-rest-handler-missing; do
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir/copy/e2e"
  member="  ./internal/workersvc/..."
  case "$scenario" in group-handler-* | group-rest-handler-*) member="  ./internal/handler/..." ;; esac
  group=workersvc
  [ "$scenario" != group-rest-handler-missing ] || group=rest
  awk -v mode="$scenario" -v member="$member" '
    $0 == "ALL_PKGS=(" { in_all = 1 }
    $0 == ")" { in_all = 0 }
    in_all && $0 == member { n++; if (mode ~ /missing/) next; print; print; next }
    { print }
    END { if (n != 1) exit 1 }' "$SCRIPT" > "$case_dir/copy/e2e/run-store-it.sh"
  rc=0
  env UZI_STORE_IT_GROUP="$group" PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$scenario" \
    TMPDIR="$case_dir" UZI_STORE_IT_PG_WAIT_SECS=1 bash "$case_dir/copy/e2e/run-store-it.sh" > "$case_dir/output" 2>&1 || rc=$?
  assert_case "group member without exactly one ALL_PKGS entry exits 2" test "$rc" -eq 2
  case "$scenario" in
    *-duplicate) msg='more than once' ;;
    *) msg='ALL_PKGS entries (want exactly 1)' ;;
  esac
  assert_case "group names the ALL_PKGS mismatch" grep -qF "$msg" "$case_dir/output"
  assert_case "ALL_PKGS mismatch starts no database" \
    bash -c '! grep -qs "^run " "$1"' _ "$case_dir/docker.log"
done

# Pinned group and list shape: a duplicate ALL_PKGS entry (any group, unset included), a
# WORKERSVC_GROUP shortened or reordered, and an empty rest group all refuse with exit 2
# before any docker or go call, each with its own message.
for scenario in dup-entry-rest dup-entry-unset group-short group-reordered rest-empty; do
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir/copy/e2e"
  group=rest
  case "$scenario" in
    dup-entry-rest)
      awk '$0 == "ALL_PKGS=(" { a = 1 } $0 == ")" { a = 0 } a && $0 == "  ./internal/store/..." { print } { print }' "$SCRIPT" ;;
    dup-entry-unset)
      awk '$0 == "ALL_PKGS=(" { a = 1 } $0 == ")" { a = 0 } a && $0 == "  ./internal/store/..." { print } { print }' "$SCRIPT" ;;
    group-short)
      awk '$0 == "WORKERSVC_GROUP=(" { g = 1 } $0 == ")" { g = 0 } g && $0 == "  ./internal/handler/..." { next } { print }' "$SCRIPT" ;;
    group-reordered)
      awk '$0 == "WORKERSVC_GROUP=(" { g = 1; print; print "  ./internal/handler/..."; print "  ./internal/workersvc/..."; next } g && /^  \.\// { next } $0 == ")" { g = 0 } { print }' "$SCRIPT" ;;
    rest-empty)
      awk '$0 == "ALL_PKGS=(" { a = 1; print; print "  ./internal/workersvc/..."; print "  ./internal/handler/..."; next } a && /^  \.\// { next } $0 == ")" { a = 0 } { print }' "$SCRIPT" ;;
  esac > "$case_dir/copy/e2e/run-store-it.sh"
  msg='' ; unset_group=0
  case "$scenario" in
    dup-entry-*) msg='ALL_PKGS lists ./internal/store/... more than once' ;;
    group-*) msg='WORKERSVC_GROUP must be exactly ./internal/workersvc/... then ./internal/handler/...' ;;
    rest-empty) msg='the rest group is empty' ;;
  esac
  [ "$scenario" != dup-entry-unset ] || unset_group=1
  rc=0
  if [ "$unset_group" -eq 1 ]; then
    env -u UZI_STORE_IT_GROUP PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$scenario" \
      TMPDIR="$case_dir" UZI_STORE_IT_PG_WAIT_SECS=1 bash "$case_dir/copy/e2e/run-store-it.sh" > "$case_dir/output" 2>&1 || rc=$?
  else
    env UZI_STORE_IT_GROUP="$group" PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$scenario" \
      TMPDIR="$case_dir" UZI_STORE_IT_PG_WAIT_SECS=1 bash "$case_dir/copy/e2e/run-store-it.sh" > "$case_dir/output" 2>&1 || rc=$?
  fi
  assert_case "$scenario exits 2" test "$rc" -eq 2
  assert_case "$scenario names its validation failure" grep -qF "$msg" "$case_dir/output"
  assert_case "$scenario starts no database" bash -c '! grep -qs "^run " "$1"' _ "$case_dir/docker.log"
  assert_case "$scenario runs no Go" test ! -e "$case_dir/go.log"
done

# Focused selection: UZI_STORE_IT_PKG / UZI_STORE_IT_RUN narrow the sweep to one
# package and (optionally) a top-level regex; invalid combinations refuse with exit 2
# before any docker call, and the LiveDB-only check runs after the tests.
focus_env() { # $1 scenario, rest: extra env assignments
  local sc="$1"; shift
  # Defaults first, caller assignments after them: a later assignment wins in env.
  env -u UZI_STORE_IT_GROUP -u UZI_STORE_IT_PKG -u UZI_STORE_IT_RUN \
    UZI_TASK_CHECKPOINT_RECOVERY_E2E="" UZI_CODEX_REFRESH_LOSTREPLY_E2E="" \
    UZI_HEARTBEAT_PROTOCOL_REFRESH_E2E="" UZI_CI_ARTIFACTS_E2E="" UZI_STALE_WORKER_CANCEL_E2E="" \
    "$@" \
    PATH="$READYBIN:$PATH" CASE_DIR="$case_dir" SCENARIO="$sc" TMPDIR="$case_dir" \
    UZI_STORE_IT_PG_WAIT_SECS=1 bash "$SCRIPT"
}
for scenario in focus-store focus-store-run focus-subtests; do
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir"
  run_re='LiveDB$' name=TestSweepLiveDB
  focus_vars=(UZI_STORE_IT_PKG=store)
  if [ "$scenario" != focus-store ]; then
    run_re='^TestFooLiveDB$' name=TestFooLiveDB
    focus_vars+=("UZI_STORE_IT_RUN=$run_re")
  fi
  rc=0
  focus_env "$scenario" "${focus_vars[@]}" > "$case_dir/output" 2>&1 || rc=$?
  dsn="$(cut -f1 "$case_dir/go.log" | head -n 1)"
  printf '%s\ttest\t-buildvcs=false\t-count=1\t-v\t-race\t-p\t1\t-timeout\t45m\t-run\t%s\t./internal/store/...\n' \
    "$dsn" "$run_re" > "$case_dir/expected"
  assert_case "focused run issues exactly one go call with the selected -run" \
    cmp -s "$case_dir/expected" "$case_dir/go.log"
  assert_case "focused run exits zero" test "$rc" -eq 0
  assert_case "focused banner present" grep -qF 'NOT the full LiveDB sweep' "$case_dir/output"
  assert_case "focused run does not print the full-sweep success banner" \
    test "$(grep -cF 'Store integration tests passed.' "$case_dir/output" || true)" -eq 0
  assert_case "focused run reports the passing test" grep -qF -- "--- PASS: $name" "$case_dir/output"
  assert_case "focused run lists the top-level test it ran" grep -qxF "Ran: $name" "$case_dir/output"
  focus_log="$(awk '/^Log: / {print $2}' "$case_dir/output")"
  assert_case "focused log retained" test -n "$focus_log" -a -f "$focus_log"
  rm_count="$(grep -c '^rm ' "$case_dir/docker.log" || true)"
  assert_case "focused cleanup runs once" test "$rm_count" -eq 1
  assert_case "focused cleanup targets the started container" \
    awk '/^run / { for (i=1; i<NF; i++) if ($i=="--name") name=$(i+1) }
         /^rm / { if ($0 == "rm -f -v " name && name != "") found=1 }
         END { exit !found }' "$case_dir/docker.log"
done

for scenario in focus-nonlivedb focus-mixed focus-no-tests focus-skip; do
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir"
  focus_vars=(UZI_STORE_IT_PKG=store)
  if [ "$scenario" = focus-skip ]; then focus_vars+=('UZI_STORE_IT_RUN=^TestFooLiveDB$'); fi
  rc=0
  focus_env "$scenario" "${focus_vars[@]}" > "$case_dir/output" 2>&1 || rc=$?
  assert_case "invalid focused outcome exits nonzero" test "$rc" -ne 0
  assert_case "invalid focused outcome suppresses success banners" \
    test "$(grep -cE 'Store integration tests passed|Focused LiveDB selection passed' "$case_dir/output" || true)" -eq 0
  failed_log="$(sed -n 's/^Focused log (retained): //p' "$case_dir/output")"
  assert_case "failed focused run names its retained log" test -n "$failed_log"
  assert_case "failed focused run's named log exists" test -f "$failed_log"
  case "$scenario" in
    focus-nonlivedb|focus-mixed)
      assert_case "non-LiveDB top-level test is named" \
        grep -qF 'focused selection ran non-LiveDB top-level test(s): TestUnitThing' "$case_dir/output" ;;
    focus-no-tests)
      assert_case "zero-match selection is named" \
        grep -qF 'focused selection matched no top-level test' "$case_dir/output" ;;
    focus-skip)
      assert_case "skipped focused test fails the skip guard" \
        grep -qF 'LiveDB: 0 passed, 1 skipped' "$case_dir/output"
      assert_case "skipped focused test is not reported as zero-match" \
        test "$(grep -cF 'focused selection matched no top-level test' "$case_dir/output" || true)" -eq 0 ;;
  esac
done

focus_refusals=(
  "focus-invalid:UZI_STORE_IT_PKG=foo"
  "focus-empty:UZI_STORE_IT_PKG="
  "focus-pattern:UZI_STORE_IT_PKG=../x"
  "focus-fullpath:UZI_STORE_IT_PKG=./internal/store/..."
  "focus-with-group:UZI_STORE_IT_PKG=store UZI_STORE_IT_GROUP=rest"
  "run-without-pkg:UZI_STORE_IT_RUN=^TestFooLiveDB$"
  "run-empty:UZI_STORE_IT_PKG=store UZI_STORE_IT_RUN="
  "run-slash:UZI_STORE_IT_PKG=store UZI_STORE_IT_RUN=TestFooLiveDB/child"
  "run-leading-slash:UZI_STORE_IT_PKG=store UZI_STORE_IT_RUN=/foo"
)
for opt in UZI_TASK_CHECKPOINT_RECOVERY_E2E UZI_CODEX_REFRESH_LOSTREPLY_E2E \
  UZI_HEARTBEAT_PROTOCOL_REFRESH_E2E UZI_CI_ARTIFACTS_E2E UZI_STALE_WORKER_CANCEL_E2E; do
  focus_refusals+=("focus-with-proof-$opt:UZI_STORE_IT_PKG=store $opt=1")
done
for entry in "${focus_refusals[@]}"; do
  scenario="${entry%%:*}"
  read -r -a focus_vars <<<"${entry#*:}"
  case_dir="$TMP/$scenario"
  mkdir -p "$case_dir"
  rc=0
  focus_env "$scenario" "${focus_vars[@]}" > "$case_dir/output" 2>&1 || rc=$?
  assert_case "focused refusal exits 2" test "$rc" -eq 2
  assert_case "focused refusal makes no docker call" \
    bash -c '[ ! -s "$1" ]' _ "$case_dir/docker.log"
  assert_case "focused refusal runs no Go" test ! -e "$case_dir/go.log"
  assert_case "focused refusal is prefixed" grep -qF 'run-store-it:' "$case_dir/output"
done

if [ "$fails" -eq 0 ]; then
  printf '\nrun-store-it teardown test: all assertions passed\n'
  exit 0
fi
printf '\nrun-store-it teardown test: %s assertion(s) failed\n' "$fails" >&2
exit 1
