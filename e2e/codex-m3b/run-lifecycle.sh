#!/usr/bin/env bash
# PRD #1171 m6 (items 8-9) — host orchestrator for the PACKAGED DARK CodexExecutor lifecycle proof.
#
# It is the m3b sibling of e2e/codex-m3a/run-lifecycle.sh. It builds the REAL worker image (with
# the m5 supervisor+fileop install) and runs the lifecycle suite INSIDE that image through the REAL
# root entrypoint, now driven against a REAL codex worker-route API test server on an INTERNAL,
# no-egress docker network:
#
#   1. PACKAGING controls (controls.sh) through the real root entrypoint under the writable-root
#      posture in credential-free mode, so the on-disk supervisor+fileop ownership it proves is
#      production-true. Runs under `--network none`; live mode skips this separate container.
#   2. A throwaway migrated Postgres container + the api/cmd/codexm3btestserver container, both on a
#      `docker network create --internal` network (no external egress), so the packaged executor's
#      REAL WorkerClient can hit the Bearer codex/release + codex/refresh routes over real HTTP.
#   3. The LIFECYCLE suite (lifecycle.test.ts) under the PRD CONFINEMENT posture — read-only root,
#      tmpfs runtime mounts, cap-drop, no-new-privileges — but on the SAME internal network instead
#      of `--network none` (the loopback fake OpenAI provider lives INSIDE the worker container; the
#      internal network reaches only the api+PG containers, never the internet). CODEX_M3B_PACKAGED=1
#      turns on Block B, and the server-contract env points the real WorkerClient at the api
#      container. The whole docker run is bounded by an OUTER `timeout --kill-after` watchdog.
#
# It then parses BOTH the Block-A `CODEX_M3B_COUNTS` summary and the Block-B summaries. Offline it
# requires every real-path count > 0 (and api_key refresh == 0). Live it gates subscription advice,
# cancel/root-action settlement and no-leak evidence; token-rotating refresh probes are opt-in.
#
# ISOLATION (CLAUDE.md destructive-ops rules): every throwaway resource is named OUTSIDE the uzi-
# namespace and torn down by its EXACT name in a `trap cleanup EXIT` — never a uzi-* glob, never
# `docker compose down`, never `-p uzi`, never `-v`.
#
# CI/MAINTAINER-ONLY: in-worker image builds are storage-flaky and arm64 is blocked, so this is
# never run in-worker — the host `tsc` typecheck and the host `node --test` Block A run are.
#
#   ./run-lifecycle.sh                 build (unless skipped) + run the legs
#
# Environment:
#   UZI_M3B_IMAGE        worker image tag to build/run     (default: uzi-agent-m3b:base)
#   UZI_M3B_DOCKERFILE   worker Dockerfile to build        (default: agent/templates/base/Dockerfile)
#   UZI_M3B_SKIP_BUILD   set to 1 to reuse an existing worker image (skip docker build)
#   UZI_M3B_BUILD_NETWORK optional build-step network: default, host, or none (runtime unchanged)
#   UZI_M3B_TEST_TIMEOUT outer watchdog seconds            (default: 600 offline, 1200 live)
#   CDR_M3B_PG_IMAGE     throwaway Postgres image          (default: shared pinned PostgreSQL image)
#   CDR_M3B_API_PORT     port the api container binds/advertises (default: 8080)
#   UZI_CODEX_PROOF_STRICT  set to 1 to also fail on any skipped, todo or missing test (offline
#                        only): node --test passes a skipped test or describe with rc 0, so the
#                        scheduled proof (#3148) adds a TAP stream checked by
#                        e2e/codex-proof/check-node-tap.mjs
#   UZI_CODEX_PROOF_TAP  strict mode's TAP file            (default: lifecycle-tap.<pid>.log here)
#
# LIVE mode (PRD #1106 M3b live-acceptance), strictly opt-in via env (set by live.sh --live):
#   CODEX_M3B_LIVE       1 = run the SUBSCRIPTION lifecycle against the REAL Codex provider using a
#                        maintainer-injected login; unset = the credential-free offline run, which
#                        stays byte-identical. Real-provider runs are slower — raise UZI_M3B_TEST_TIMEOUT.
#   CODEX_M3B_LIVE_LOGIN_JSON  (live only) the real subscription login blob; the test server seeds it
#   CODEX_M3B_LIVE_BASE_URL    (live only) the real provider Responses base URL
#   UZI_M3B_LIVE_TEST_TIMEOUT_MS  (live only) per-test node cap in ms (default: 1000000)
#   CODEX_M3B_LIVE_REFRESH_PROBES 1 = opt in to sequential + check-b real refresh rotation
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
IMAGE="${UZI_M3B_IMAGE:-uzi-agent-m3b:base}"
DOCKERFILE="${UZI_M3B_DOCKERFILE:-agent/templates/base/Dockerfile}"
TIMEOUT="${UZI_M3B_TEST_TIMEOUT:-600}"
PG_IMAGE="${CDR_M3B_PG_IMAGE:-postgres:18.7@sha256:64c8b0d31e4ab6ea665e8426ea406a94bf52de3c05b3a4a8bf713704eefa9328}"
API_PORT="${CDR_M3B_API_PORT:-8080}"
BUILD_NETWORK="${UZI_M3B_BUILD_NETWORK:-}"
BUILD_NETWORK_ARGS=()

# Every throwaway resource carries the PID suffix and is OUTSIDE the uzi- namespace.
CONTROLS_NAME="codex-m3b-controls-$$"
LIFECYCLE_NAME="codex-m3b-lifecycle-$$"
NET="cdr-m3b-net-$$"
PG_NAME="cdr-m3b-pg-$$"
API_NAME="cdr-m3b-api-$$"
API_IMAGE="cdr-m3b-api-img-$$:local"
LIFECYCLE_OUT="$HERE/lifecycle-run.$$.log"
STRICT="${UZI_CODEX_PROOF_STRICT:-}"
TAP_OUT="${UZI_CODEX_PROOF_TAP:-$HERE/lifecycle-tap.$$.log}"
REPORTERS=""
if [ "$STRICT" = "1" ]; then
  # spec stays the stdout the count parser reads; TAP goes to stderr, which the host captures.
  REPORTERS="--test-reporter=spec --test-reporter-destination=stdout --test-reporter=tap --test-reporter-destination=stderr"
fi

# LIVE mode is strictly opt-in: with CODEX_M3B_LIVE unset, every array below is empty / --internal
# and this run is byte-identical to the credential-free offline proof. In live mode the network is
# egress-capable, the live env is threaded into the test-server (its Go seeds the real login) and
# the lifecycle container, and the per-test node cap is raised for real-provider latency.
LIVE="${CODEX_M3B_LIVE:-}"
NET_INTERNAL_ARGS=(--internal)
LIVE_TESTSERVER_ENV=()
LIVE_LIFECYCLE_ENV=()
TEST_TIMEOUT_MS=120000
if [ "$LIVE" = "1" ]; then
  NET_INTERNAL_ARGS=()
  LIVE_TESTSERVER_ENV=(-e CODEX_M3B_LIVE=1 -e CODEX_M3B_LIVE_LOGIN_JSON -e CODEX_M3B_LIVE_BASE_URL -e CODEX_M3B_LIVE_RELAX_TIMEOUTS)
  # The lifecycle process receives the login blob only so its in-process no-leak oracle can scan
  # the actual access + refresh tokens. The production launcher receives neither through its env.
  LIVE_LIFECYCLE_ENV=(-e CODEX_M3B_LIVE=1 -e CODEX_M3B_LIVE_LOGIN_JSON -e CODEX_M3B_LIVE_BASE_URL -e CODEX_M3B_LIVE_SKIP_EXEC -e CODEX_M3B_LIVE_RELAX_TIMEOUTS -e CODEX_M3B_LIVE_REFRESH_PROBES -e CODEX_M3B_LIVE_ADVICE_TIMEOUT_MS -e CODEX_M3B_LIVE_RUN_TIMEOUT_MS)
  TIMEOUT="${UZI_M3B_TEST_TIMEOUT:-1200}"
  TEST_TIMEOUT_MS="${UZI_M3B_LIVE_TEST_TIMEOUT_MS:-1000000}"
fi
if [ "$STRICT" = "1" ] && [ "$LIVE" = "1" ]; then
  # Live mode legitimately skips the api_key arm, so the zero-skip contract cannot hold there.
  printf 'UZI_CODEX_PROOF_STRICT=1 is offline-only; unset CODEX_M3B_LIVE\n' >&2
  exit 2
fi

log() { printf '\n### %s\n' "$*"; }

case "$BUILD_NETWORK" in
  "") ;;
  default|host|none) BUILD_NETWORK_ARGS=(--network "$BUILD_NETWORK") ;;
  *)
    log "FAILURE: UZI_M3B_BUILD_NETWORK must be default, host, or none"
    exit 1
    ;;
esac

if [ "$(uname -m)" != "x86_64" ]; then
  log "FAILURE: packaged lifecycle requires a native x86_64 host"
  exit 1
fi

require_linux_amd64_image() {
  _image="$1"
  _platform="$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$_image" 2>/dev/null || true)"
  if [ "$_platform" != "linux/amd64" ]; then
    log "FAILURE: image $_image platform is ${_platform:-unknown}, want linux/amd64"
    exit 1
  fi
  log "image $_image platform verified: $_platform"
}

# cleanup removes EXACTLY the resources this run created, by exact name only. Idempotent and safe
# on any partial start. Never a uzi-* glob, never `docker compose down`, never `-p uzi`, never -v.
cleanup() {
  docker rm -f "$LIFECYCLE_NAME" "$CONTROLS_NAME" "$API_NAME" "$PG_NAME" >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
  docker image rm -f "$API_IMAGE" >/dev/null 2>&1 || true
  rm -f "$LIFECYCLE_OUT" 2>/dev/null || true
}
trap cleanup EXIT

# 1. Build the real worker image (unless reusing one).
if [ "${UZI_M3B_SKIP_BUILD:-}" = "1" ]; then
  log "UZI_M3B_SKIP_BUILD=1 — reusing existing worker image $IMAGE"
else
  log "building worker image $IMAGE from $DOCKERFILE (several minutes on a cold cache)"
  DOCKER_BUILDKIT=1 docker build "${BUILD_NETWORK_ARGS[@]}" -f "$REPO/$DOCKERFILE" -t "$IMAGE" \
    --build-arg "UZI_SRC_SHA=$(git -C "$REPO" rev-parse HEAD 2>/dev/null || echo unknown)" "$REPO"
fi
require_linux_amd64_image "$IMAGE"

# 2. Packaging controls — writable-root posture, ROOT start via the real entrypoint. The
#    credential-free dry-run keeps this byte-for-byte invocation. Live mode skips the separate
#    controls container: its production launch/action roots are exercised and settled by the live
#    lifecycle suite itself, without starting an unrelated extra container beside real credentials.
rc_controls=0
if [ "$LIVE" = "1" ]; then
  log "packaging controls skipped in live mode (dry-run remains the packaging control)"
else
  log "running packaging controls in $IMAGE (writable-root posture, real entrypoint, --network none)"
  set +e
  timeout --kill-after=30s 180 docker run --rm --network none \
    --cap-drop ALL \
    --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add SETPCAP --cap-add SETUID --cap-add SETGID \
    --security-opt no-new-privileges \
    --entrypoint /usr/local/sbin/uzi-entrypoint \
    --mount "type=bind,src=$REPO/e2e,dst=/work/e2e,readonly" \
    --name "$CONTROLS_NAME" \
    "$IMAGE" /bin/sh /work/e2e/codex-m3b/controls.sh
  rc_controls=$?
  set -e
  docker rm -f "$CONTROLS_NAME" >/dev/null 2>&1 || true
  log "packaging controls rc=$rc_controls"
fi

# 3. The network the PG + api + worker containers share. Offline it is --internal (no external
#    egress); live it is egress-capable so the worker/test-server reach the real provider + auth hosts.
if [ "$LIVE" = "1" ]; then
  log "creating EGRESS-CAPABLE network $NET (live mode: real Codex provider reachable)"
else
  log "creating internal network $NET (no external egress)"
fi
docker network create "${NET_INTERNAL_ARGS[@]}" "$NET" >/dev/null

# 4. Throwaway Postgres on the internal network. The api server migrates it (store.Migrate) on boot.
PGPASS="$(openssl rand -hex 16)"
DSN="postgres://uzi:${PGPASS}@${PG_NAME}:5432/uzi?sslmode=disable"
if ! docker image inspect "$PG_IMAGE" >/dev/null 2>&1; then
  log "pulling $PG_IMAGE (not present locally)"
  docker pull "$PG_IMAGE"
fi
log "starting throwaway Postgres $PG_NAME on $NET"
docker run -d --name "$PG_NAME" --network "$NET" \
  -e POSTGRES_USER=uzi -e POSTGRES_DB=uzi -e POSTGRES_PASSWORD="$PGPASS" \
  "$PG_IMAGE" >/dev/null

log "waiting for Postgres to accept connections (up to 120s)"
pg_ready=0
for _ in $(seq 1 120); do
  if docker exec "$PG_NAME" pg_isready -h 127.0.0.1 -U uzi -d uzi >/dev/null 2>&1; then
    pg_ready=1
    break
  fi
  sleep 1
done
if [ "$pg_ready" -ne 1 ]; then
  log "INFRASTRUCTURE FAILURE: throwaway Postgres never became ready"
  docker logs "$PG_NAME" 2>&1 | tail -20 || true
  exit 1
fi

# 5. Build + start the test-server container on the internal network. It binds 0.0.0.0:API_PORT and
#    advertises the container-name origin OTHER containers dial, then prints ONE JSON contract line
#    on stdout (all diagnostics go to stderr), which we read back from its logs.
ADVERTISE="http://${API_NAME}:${API_PORT}"
log "building test-server image $API_IMAGE from e2e/codex-m3b/testserver.Dockerfile"
DOCKER_BUILDKIT=1 docker build "${BUILD_NETWORK_ARGS[@]}" -f "$HERE/testserver.Dockerfile" -t "$API_IMAGE" "$REPO/api"
require_linux_amd64_image "$API_IMAGE"
log "starting test server $API_NAME on $NET (bind 0.0.0.0:$API_PORT, advertise $ADVERTISE)"
# In live mode LIVE_TESTSERVER_ENV forwards CODEX_M3B_LIVE + the injected login blob + base URL so
# the Go seeds discover the real identity and wire the real refresh client (offline: the array is empty).
docker run -d --name "$API_NAME" --network "$NET" \
  -e "UZI_TEST_DATABASE_URL=$DSN" \
  -e "CODEX_M3B_LISTEN=0.0.0.0:${API_PORT}" \
  -e "CODEX_M3B_ADVERTISE_URL=$ADVERTISE" \
  "${LIVE_TESTSERVER_ENV[@]}" \
  "$API_IMAGE" >/dev/null

log "waiting for the test server to migrate+seed and print its JSON contract"
contract=""
for _ in $(seq 1 120); do
  # The server prints exactly one stdout line (the JSON contract) starting with {"base_url":...;
  # all diagnostics go to stderr. Match the fixed substring (host grep is ugrep — avoid a regex
  # anchor with a bare `{`, which its POSIX modes can mishandle).
  contract="$(docker logs "$API_NAME" 2>&1 | grep -m1 -F '"base_url"' || true)"
  if [ -n "$contract" ]; then
    break
  fi
  if [ "$(docker inspect -f '{{.State.Running}}' "$API_NAME" 2>/dev/null || echo false)" != "true" ]; then
    log "FAILURE: test server exited before printing its contract"
    docker logs "$API_NAME" 2>&1 | tail -30 || true
    exit 1
  fi
  sleep 1
done
if [ -z "$contract" ]; then
  log "FAILURE: test server did not print its contract in time"
  docker logs "$API_NAME" 2>&1 | tail -30 || true
  exit 1
fi

# Parse the contract on the host with node (the same tool the counts parser uses; no /nix jq).
read_contract() {
  printf '%s' "$contract" | node -e '
    const live = process.env.CODEX_M3B_LIVE === "1";
    let raw = ""; process.stdin.on("data", (d) => (raw += d)); process.stdin.on("end", () => {
      try {
        const c = JSON.parse(raw.trim());
        // Subscription fields are always required. The api_key arm is skipped in live mode
        // (subscription-only seeding), so its fields are only required offline.
        const required = [
          c.base_url, c.worker_token,
          c.subscription.run_id, c.subscription.capability, c.subscription.chatgpt_account_id, String(c.subscription.generation),
        ];
        if (!live) { required.push(c.api_key.run_id, c.api_key.capability); }
        if (required.some((v) => v === undefined || v === null || v === "")) { process.exit(2); }
        // The output shape stays fixed at 8 lines so the read block below is unchanged; in live
        // mode the two api_key lines are empty (the lifecycle harness tolerates them absent).
        const out = [
          c.base_url, c.worker_token,
          c.subscription.run_id, c.subscription.capability, c.subscription.chatgpt_account_id, String(c.subscription.generation),
          c.api_key.run_id ?? "", c.api_key.capability ?? "",
        ];
        process.stdout.write(out.join("\n"));
      } catch { process.exit(1); }
    });'
}
if ! CONTRACT_FIELDS="$(read_contract)"; then
  log "FAILURE: could not parse the server contract: $contract"
  exit 1
fi
{
  IFS= read -r CONTRACT_BASE_URL
  IFS= read -r WORKER_TOKEN
  IFS= read -r SUB_RUN_ID
  IFS= read -r SUB_CAP
  IFS= read -r SUB_ACCOUNT
  IFS= read -r SUB_GEN
  # In live mode the api_key fields are empty, so read_contract's trailing lines are stripped by
  # $() and these two reads hit EOF (return non-zero). Tolerate that under set -e; both default to
  # the empty string the live lifecycle harness expects.
  IFS= read -r APIKEY_RUN_ID || true
  IFS= read -r APIKEY_CAP || true
} <<EOF
$CONTRACT_FIELDS
EOF

# Use the exact address Docker assigned on this owned internal network. Nested Docker under
# Kubernetes can provide working container-to-container routing while its embedded DNS is
# unavailable; advertising the container name then makes Node's WorkerClient fail before any
# Codex request. The API container has exactly one network attachment, and the lifecycle worker
# joins that same internal no-egress network below. Never print the ephemeral address.
API_IP="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$API_NAME")"
if [ -z "$API_IP" ]; then
  log "FAILURE: test server has no address on the owned internal network"
  exit 1
fi
WORKER_BASE_URL="http://${API_IP}:${API_PORT}"
log "server up; contract origin=$CONTRACT_BASE_URL; internal worker route resolved; sub_run=$SUB_RUN_ID api_run=$APIKEY_RUN_ID"

# 6. The lifecycle suite — CONFINEMENT posture. Offline: the INTERNAL network (loopback fake provider
#    inside the container; the network reaches only api+PG). Live: the egress-capable network, no fake
#    provider — the subscription leg drives the REAL provider (CODEX_M3B_LIVE + base URL forwarded via
#    LIVE_LIFECYCLE_ENV). CODEX_M3B_SRC pins the packaged /app/src; CODEX_M3B_PACKAGED=1 turns on Block
#    B; the server-contract env points the real WorkerClient at the api container. Output is captured
#    for the per-image count assertions.
log "running the packaged lifecycle suite in $IMAGE under the confinement posture (network $NET)"
# The single-quoted command is expanded by the inner container shell, not this host shell.
# Match the worker's dedicated command-cache carveout while keeping the root filesystem
# read-only. The real entrypoint must still establish runner-cmd ownership and mode 0700.
# shellcheck disable=SC2016
run_lifecycle() {
  timeout --kill-after=60s "$TIMEOUT" docker run --rm --network "$NET" \
    --cap-drop ALL \
    --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add SETPCAP --cap-add SETUID --cap-add SETGID \
    --security-opt no-new-privileges \
    --read-only \
    --tmpfs /nix:exec --tmpfs /data --tmpfs /tmp:exec \
    --tmpfs /var/cache/uzi-codex-cmd:rw,exec,nosuid,nodev,mode=0700 \
    --tmpfs /work/repo:rw,exec,nosuid,size=64m,uid=10001,gid=10002,mode=2770 \
    --entrypoint /usr/local/sbin/uzi-entrypoint \
    -e CODEX_M3B_PACKAGED=1 -e CODEX_M3B_SRC=/app/src -e UZI_R2_COMMAND_ROOT_LINUX=1 \
    -e "CODEX_M3B_WORKER_BASE_URL=$WORKER_BASE_URL" \
    -e "CODEX_M3B_WORKER_TOKEN=$WORKER_TOKEN" \
    -e "CODEX_M3B_SUB_RUN_ID=$SUB_RUN_ID" \
    -e "CODEX_M3B_SUB_CAP=$SUB_CAP" \
    -e "CODEX_M3B_SUB_ACCOUNT=$SUB_ACCOUNT" \
    -e "CODEX_M3B_SUB_GEN=$SUB_GEN" \
    -e "CODEX_M3B_APIKEY_RUN_ID=$APIKEY_RUN_ID" \
    -e "CODEX_M3B_APIKEY_CAP=$APIKEY_CAP" \
    -e "CODEX_M3B_TEST_TIMEOUT_MS=$TEST_TIMEOUT_MS" \
    -e "UZI_TEST_REPORTERS=$REPORTERS" \
    "${LIVE_LIFECYCLE_ENV[@]}" \
    --mount "type=bind,src=$REPO/e2e,dst=/work/e2e,readonly" \
    --mount "type=bind,src=$REPO/agent/test,dst=/app/test,readonly" \
    --name "$LIFECYCLE_NAME" \
    "$IMAGE" /bin/sh -c 'cd /app && exec /usr/local/bin/node --import tsx --test --test-concurrency=1 --test-timeout="${CODEX_M3B_TEST_TIMEOUT_MS:-120000}" \
      ${UZI_TEST_REPORTERS:-} \
      /app/test/codex-command-root-linux.test.ts /work/e2e/codex-m3b/lifecycle.test.ts'
}
set +e
if [ "$STRICT" = "1" ]; then
  run_lifecycle 2>"$TAP_OUT" | tee "$LIFECYCLE_OUT"
else
  run_lifecycle 2>&1 | tee "$LIFECYCLE_OUT"
fi
rc_lifecycle=${PIPESTATUS[0]}
set -e
docker rm -f "$LIFECYCLE_NAME" >/dev/null 2>&1 || true

# 7. Per-image count assertions (belt-and-braces; the suite itself already asserts these). Parse the
#    Block-A CODEX_M3B_COUNTS AND the Block-B real-path summaries with node (never a /nix jq),
#    reading the LAST occurrence of each, and require every real-path count > 0 + api_key refresh 0.
#    In LIVE mode the fake-provider-visible counts (login/turns/callbacks/etc.) are not observable
#    and the api_key arm is skipped. The reduced parser always gates Block A plus live subscription
#    release, advice, cancel/root-action settlement, and no-leak evidence. Sequential/check-b refresh
#    fields gate only when CODEX_M3B_LIVE_REFRESH_PROBES=1; the default live pass does not require or
#    execute those token-rotating probes.
rc_counts=1
if [ "$LIVE" = "1" ]; then
  if node - "$LIFECYCLE_OUT" <<'NODE'
const fs = require("node:fs");
const text = fs.readFileSync(process.argv[2], "utf8");
const last = (marker) => {
  let found;
  for (const line of text.split("\n")) {
    const i = line.indexOf(marker + " ");
    if (i >= 0) found = line.slice(i + marker.length + 1).trim();
  }
  return found;
};
const fail = (m) => { console.error("count check FAILED: " + m); process.exit(1); };
const parse = (marker) => {
  const raw = last(marker);
  if (!raw) fail("no " + marker + " summary found");
  try { return JSON.parse(raw); } catch { fail("could not parse " + marker + ": " + raw); }
};
// Block A still runs live (injected fakes), unchanged.
const a = parse("CODEX_M3B_COUNTS");
for (const k of ["tests", "callbacks", "delegations", "roots"]) {
  if (!(Number(a[k]) > 0)) fail(`Block A ${k} not > 0 (${a[k]})`);
}
// The live subscription real-path summary (fake-visible counts are not observable live).
const s = parse("CODEX_M3B_LIVE_SUB_COUNTS");
// `ran` and advice text are reported, not gated. The deterministic default gate is release + the
// advice terminal/policy/fail-closed ceiling + post-turn-start cancel + root/action settlement +
// the in-process no-leak oracle.
if (!(Number(s.releases) >= 2)) fail(`live releases less than 2 (${s.releases})`);
if (s.adviceCompleted !== true) fail(`live advice did not complete (${s.adviceCompleted})`);
if (Number(s.adviceReleaseCount) !== 1) fail(`live advice release count not 1 (${s.adviceReleaseCount})`);
if (s.adviceReleaseFailClosed !== true) fail(`live advice release failure was not fail-closed (${s.adviceReleaseFailClosed})`);
if (Number(s.advicePolicyCalls) !== 1) fail(`live advice policy count not 1 (${s.advicePolicyCalls})`);
if (!(Number(s.adviceRoots) > 0) || s.adviceRootsSettled !== true) fail("live advice root did not settle");
if (s.adviceTransportClosed !== true) fail("live advice transport did not close");
if (Number(s.adviceActions) !== 0 || s.adviceActionsZero !== true) fail("live advice admitted an action root");
if (!(Number(s.cancelTurnStarts) > 0)) fail(`live cancel observed no turn/start (${s.cancelTurnStarts})`);
if (s.cancelWon !== true) fail(`live cancel did not win (${s.cancelWon})`);
if (s.cancelTerminalDisposed !== true) fail(`live cancel terminal dispose failed (${s.cancelTerminalDisposed})`);
if (!(Number(s.cancelProviderRoots) > 0) || s.cancelRootsSettled !== true) fail("live cancel provider roots did not settle");
if (s.cancelTransportsClosed !== true) fail("live cancel provider transports did not close");
if (!(Number(s.cancelActions) > 0) || s.cancelActionsSettled !== true) fail("live cancel action roots did not settle");
if (s.noLeak !== true) fail(`live in-process no-leak oracle did not pass (${s.noLeak})`);

const refreshEnabled = process.env.CODEX_M3B_LIVE_REFRESH_PROBES === "1";
if (s.refreshProbesEnabled !== refreshEnabled) fail("live refresh-probe mode disagrees with the harness env");
if (refreshEnabled) {
  if (s.refreshProbeAdvanced !== true) fail(`live sequential refresh did not advance (${s.refreshProbeAdvanced})`);
  if (s.refreshProbeReplayed !== true) fail(`live sequential refresh did not replay (${s.refreshProbeReplayed})`);
  if (s.checkBSingleStep !== true) fail(`live check-b did not advance by exactly one step (${s.checkBSingleStep})`);
  if (s.checkBConverged !== true) fail(`live check-b did not converge on one token/generation (${s.checkBConverged})`);
}
console.log(refreshEnabled
  ? "live per-image counts OK (Block A + subscription advice/cancel/no-leak + opt-in refresh probes)"
  : "live per-image counts OK (Block A + subscription advice/cancel/no-leak; refresh probes off)");
NODE
  then
    rc_counts=0
  else
    rc_counts=1
  fi
elif node - "$LIFECYCLE_OUT" <<'NODE'
const fs = require("node:fs");
const text = fs.readFileSync(process.argv[2], "utf8");
const last = (marker) => {
  let found;
  for (const line of text.split("\n")) {
    const i = line.indexOf(marker + " ");
    if (i >= 0) found = line.slice(i + marker.length + 1).trim();
  }
  return found;
};
const fail = (m) => { console.error("count check FAILED: " + m); process.exit(1); };
const parse = (marker) => {
  const raw = last(marker);
  if (!raw) fail("no " + marker + " summary found");
  try { return JSON.parse(raw); } catch { fail("could not parse " + marker + ": " + raw); }
};
// Block A (injected fakes).
const a = parse("CODEX_M3B_COUNTS");
for (const k of ["tests", "callbacks", "delegations", "roots"]) {
  if (!(Number(a[k]) > 0)) fail(`Block A ${k} not > 0 (${a[k]})`);
}
// Block B subscription real-path counts.
const b = parse("CODEX_M3B_PACKAGED_REAL_COUNTS");
if (b.ran !== true) fail(`Block B subscription ran !== true (${b.ran})`);
for (const k of [
  "login", "providerTurns", "callbacks", "delegation", "submitPlanSignals", "doneSignals",
  "checkpoints", "providerRootsRegistered", "providerRootsReaped", "commandRootsRegistered",
  "commandRootsReaped", "refreshAdvanced", "refreshReplayed", "finalization",
]) {
  if (!(Number(b[k]) > 0)) fail(`Block B ${k} not > 0 (${b[k]})`);
}
// Block B api_key real-path counts (ZERO refresh is the load-bearing invariant).
const ak = parse("CODEX_M3B_PACKAGED_REAL_APIKEY_COUNTS");
if (ak.ran !== true) fail(`Block B api_key ran !== true (${ak.ran})`);
if (Number(ak.refresh) !== 0) fail(`Block B api_key refresh must be 0 (${ak.refresh})`);
if (!(Number(ak.release) > 0)) fail(`Block B api_key release not > 0 (${ak.release})`);
console.log("per-image counts OK (Block A + Block B subscription + api_key)");
NODE
then
  rc_counts=0
else
  rc_counts=1
fi

rc_strict=0
if [ "$STRICT" = "1" ]; then
  log "strict mode: checking the TAP stream $TAP_OUT"
  node "$REPO/e2e/codex-proof/check-node-tap.mjs" "$TAP_OUT" || rc_strict=$?
  if [ "$rc_lifecycle" -ne 0 ] || [ "$rc_strict" -ne 0 ]; then
    log "last TAP/stderr lines"
    tail -n 40 "$TAP_OUT" || true
  fi
fi

log "RESULT: controls=$rc_controls lifecycle=$rc_lifecycle counts=$rc_counts strict=$rc_strict (0/0/0/0 = pass; 124 = watchdog)"
[ "$rc_controls" -eq 0 ] && [ "$rc_lifecycle" -eq 0 ] && [ "$rc_counts" -eq 0 ] && [ "$rc_strict" -eq 0 ]
