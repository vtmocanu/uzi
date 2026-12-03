# M6 end-to-end harness

`run-e2e.sh` stands up an **isolated** uzi stack and drives the whole
agent-runtime path with **dummy credentials** and the **stub executor** — no
live Anthropic session and no real GitLab. It is the first true M1↔M5
integration (the per-milestone tests each used their own fake for the other
side; this exercises the real wire).

## Run it

```sh
./e2e/run-e2e.sh
```

Requirements: Docker + Compose v2, GNU `timeout` or `gtimeout` (coreutils), and `openssl`, `jq`, `git`, `curl` on the
host — plus **`go`** (the PRD #97 M2 CLI leg builds `api/cmd/uzi` on the host and
drives the running api with it). **Docker Engine >= 25** is recommended: the overlay's healthchecks set
`start_interval: 1s` (probe every second during `start_period`), which trims the
first-probe floor off the full-stack `--wait` boots. Older engines silently ignore
the field, so the suite still runs correctly — just a few seconds slower per boot.
First run builds the `api`/`web`/`agent` images plus the tiny `forge-fake` image
(a few minutes); later runs reuse the layer cache. On success it prints
`All E2E checks passed.` and tears everything down.

The entrypoint checks for the timeout limiter before building or starting the stack.
Without it, bounded database reads refuse to run. The hermetic helper tests supply a
fake limiter for argument and status checks; their real process-kill control runs only
when a host limiter is available (otherwise it prints an explicit SKIP).

Fresh startup first verifies the default optional policy: the seed admin is Off
(`mode=unprotected`, `unlocked=false`, `exists=false`) and its token uses
`master_aad`. Login does not enroll it. The harness then writes
`settings.vault_policy=required` through the authenticated admin API, checks that
the existing admin stays Off, and explicitly enables it with the seed password.
Enable converts its secrets to DEK sealing and unlocks it; no extra unlock is needed.
There is no policy environment or Compose override.

Focused vault acceptance (lead runs this after committing; not a hermetic check):

```sh
root="$(git rev-parse --show-toplevel)"
mkdir -p "$root/.uzi/scratch/tmp"
TMPDIR="$root/.uzi/scratch/tmp" \
UZI_E2E_COMPOSE_PROJECT="vlt3507-$(date +%s)-$$" \
E2E_RUN_DIR="$root/.uzi/scratch/vlt3507-$(date +%s)-$$" \
UZI_E2E_NO_RECLAIM=1 KEEP_RUNDIR=1 \
E2E_ONLY='steer-queue-delivery,mr-close-watcher,autopilot-lifecycle,autopilot-carry-item,vault' \
./e2e/run-e2e.sh
```

Use a fresh run directory/project per attempt and the Docker/tool prerequisites
above; this command builds images and executes the stack. Critical phases 00, 13
and 15 run automatically. Phase34 needs `JAR2` from phase30; phase30's collision
check needs phase29's retained `owner-alice` mapping; phase29 needs phase27's fast
poll/reconcile cadence. Phase27 consumes `IID RUN MR_IID` from critical phase15.
The driver does not select these noncritical prerequisites automatically.

Phase34 retains protected lock → queued → unlock → claim, protected seed boot
unlock, normal-user restart lock, and legacy master → DEK lazy rewrap. It also
disables the admin under optional policy, restores required policy, restarts with
seed env retained, and proves Off stays wrapper-free, `master_aad`-sealed and
runnable without login/unlock. The Anthropic admin meter row must report Off,
not locked. This phase has no linked Codex account, so its accountless owner is
absent from the Codex meter list. Its Off run reaches the plan gate and completes. Success restores
required policy and both users protected/unlocked; failure attempts independent
bounded restoration and cancellation without hiding failures or boundary residue.

Knobs (env vars):

- `KEEP_RUNDIR=1` — keep the per-run scratch dir (certs, env-file, the local git
  remote, container logs are reachable via compose) for post-mortem.
- `KEEP_STACK=1` — do NOT tear down on exit; leave the whole stack (containers +
  volumes + rundir) running so the auditor can inspect logs, the claim-payload
  path, and the worker's `/data` against the live run. Prints the manual teardown
  command.
- `UZI_E2E_COMPOSE_PROJECT=<name>` — override the compose project name (default
  `uzi-e2e-$$`).
- `E2E_RUN_DIR=<dir>` — override the scratch dir (default `$TMPDIR/uzi-e2e-$$`).
- `UZI_E2E_COMPLETE_TIMEOUT=<seconds>` — override how long to wait for the run to
  reach `completed` (default `90` for the stub, `1800` for the `sdk` executor).
- `UZI_E2E_EXECUTOR=sdk` — the OPTIONAL live capstone (see below).
- `E2E_FORGE_POLL_INTERVAL=<dur>` — the api's poll cadence (overlay default `24h`;
  the MR-close phase sets `2s` internally — together with `FORGE_RECONCILE_EVERY=2` —
  and recreates the api). The per-tick deadline is floored at 2x the forge HTTP
  timeout (issue #139), so it no longer collapses to the interval: a short cadence
  keeps its speed without cancelling an in-flight sync or losing an autopilot comment.
  Overlay-only; the production default is untouched.

Phase registry knobs (PRD #966 M2 — the driver reads these):

- `E2E_ONLY=<glob[,glob]>` — run only the phases whose slug matches one of these
  comma-separated globs (e.g. `E2E_ONLY='mr-*,happy-*'`). `critical: yes` phases
  (boot seed, worker-online, happy path) always run regardless, so a subset still
  boots a usable stack. Selection does not add non-critical prerequisites. Phase 52's
  recovery assertions use the CLI binary and token from `cli-smoke`, so run its focused
  acceptance with `E2E_ONLY=cli-smoke,api-outage-outbox ./e2e/run-e2e.sh`.
- `E2E_SKIP=<glob[,glob]>` — the inverse: skip the phases whose slug matches. As
  with `E2E_ONLY`, critical phases are never skipped.
- `E2E_FAULT_PHASE=<slug>` — inject a `fail` as the first statement of that phase,
  the live positive control for fail-soft: a non-critical target lets the suite
  continue (exactly one FAIL, exit 1), a critical one stops it (rest SKIP, exit 1).
- `E2E_FAULT_PREFLIGHT=1` — init the fake bares **without** `--shared=0777`, the live
  positive control for `00-preflight`: its first assertion then FAILs naming
  `core.sharedRepository` (the #372 cross-uid push-race invariant). Because
  `00-preflight` is `critical: yes`, the suite stops and every later phase is SKIP.

Results and artifacts (written under the rundir, `$RUNROOT`):

- `results.tsv` — one tab-separated row per phase: `slug`, status
  (`PASS`|`FAIL`|`SKIP`), seconds, message.
- `junit.xml` — one `testsuite`, one `testcase` per phase (a `<failure>` carries the
  `fail` message; `<skipped>` for a SKIP).
- `summary.md` — the phase table, the tightest `wait_*` margins, and the
  `## Boundary waits` table.
- `artifacts/<NN-slug>/` — captured **only** for a FAIL phase (nothing on a
  PASS/SKIP): `phase.log` (the phase's own stdout), one `<service>.log` per service
  (`api`, `agent`, `forge-fake`, `db`, via `docker compose logs --since`), `runs.txt`
  (the run enumeration) and `run-counts.txt` (runs by status × kind). Capture is fully
  guarded, so it can never change a phase's recorded status or the suite exit code.
- `artifacts/agent-logs/`: written before every agent kill/stop/restart/recreate/down (and
  teardown), on every run, not only a red one (#4060): `NNNN-<phase>-<label>.log` is the
  snapshot of the outgoing agent's `compose logs`; `.missing` means the capture failed (the
  file holds the reason, and a `MISSING-EVIDENCE` line goes to stderr: the phase log, or the
  run output for teardown); `.absent` means the agent was absent where that is expected
  (initial start, the restart after phase 15's `down`, teardown). A snapshot is
  point-in-time: logs emitted between it and the operation are not guaranteed captured, and
  this is not a continuous collector. Kept only when the rundir is kept (a red run,
  `KEEP_RUNDIR` or `KEEP_STACK`; under `KEEP_STACK` no teardown snapshot is taken).
- `artifacts/docker-wiring/startup-*/`: written when a phase's in-phase DinD sidecar start
  (`docker_wire_prepare`, phases 45 and 52) fails, before the exit trap removes the
  containers (#4165): `up.log`, `ps.txt`, `dind-init.log` / `dind.log` (`--tail 80`),
  `inspect.txt` (selected `State` fields only), `host-userns.txt` (the host's userns sysctls,
  read-only) and `diagnostics.txt`. Every Docker read is bounded by `timeout`/`gtimeout`
  (at most 62s in total) and skipped with a `MISSING-EVIDENCE` line when neither exists; the
  phase still fails with its original message.

Independent-restore fixtures use four reserved projects: phase 45 KA/KB use
`group/restore45a` and `group/restore45b`; phase 52 cases 7/8 use `group/restore52a`
and `group/restore52b`. Each has its own seeded upstream bare, worker-cache URL and
protected `main`. They start disabled and return to disabled when the owning phase
exits; `REPO_ID` stays unchanged. Ordinary cap-2 A/B and phase-52 cases 1-6 keep
their original repositories. The main-repo fixtures retain their repository-agent
roster; the KB fixture retains the original repo2/builtin posture.

A completed restore's predecessor remains attributed on the worker even after its
server custody hold is released. Reusing that bare for another restore must still
refuse `census_foreign_active`; a different branch does not isolate the fixture.
The dedicated bares avoid that cross-fixture residue without deleting sources or
weakening the census. A kept stack is not a fresh fixture allocation.

Fail-soft behavior: a red run now prints `summary.md` (every failing phase, not
just the first) to stdout **before** teardown, and the suite exits `1` iff any
phase FAILed. A phase that leaves undeclared residue behind FAILs at its own boundary
(below); there is no non-fatal leak status.

Evidence on red (PRD #966 M3): a **red** run (any FAIL) **keeps its rundir** instead of
`rm -rf`-ing it, and `cleanup` prints the retained path and the `artifacts/` path so the
per-phase evidence above survives for post-mortem (and #967's upload). A green run with
no `KEEP_RUNDIR` is removed as before.

## End-of-phase boundary

After every phase body the driver runs a boundary (#2892) that FAILs the phase when it
leaves state behind that no later phase should have to tolerate. Before the body it
records the owner (the user `ADMIN_EMAIL` names) and that owner's open custody holds
(the baseline). After the body it samples, until nothing new is left, a read fails, or
the deadline passes:

- **Non-terminal runs** not held by a `# handoff:` variable. The driver cancels each
  undeclared one once, **through the API** (`boundary_cancel`); a refused or timed-out
  cancel is a FAIL. The driver never writes a run status.
- **`worker_active_runs` rows** whose run is not declared by `# handoff:`, even for a
  run that is already terminal in the DB. These must disappear.
- **Owner open custody holds** that were not open at phase start and are not declared by
  `# handoff-holds:`. These must settle (be released).

The end-of-phase wait shares one **120 s deadline** (`E2E_BOUNDARY_TIMEOUT`, sampled every
`E2E_BOUNDARY_INTERVAL`, default 1 s); every read and cancel gets only the remaining seconds.
The phase-start snapshot adds two reads bounded to 10 s each, and a failed boundary one
5 s history read, so one boundary is bounded by about 145 s (20 + 120 + 5) plus on-red artifact capture. There is **no SQL fallback**: an unverifiable read,
a rejected cancel or an unusable phase-start snapshot is itself a FAIL, never a silent
DB write. Residue still present in the last sample, or any such error, FAILs the phase
(the body's own row when the body failed too, with `(declarations unavailable: body
failed)` noted, since a failed body's declarations are not trusted). An undeclared run the
boundary cancelled that then settled does not fail the phase; the PASS row's message
records it.

A run reported after its cancellation budget was exhausted remains attributed to its
original phase. A later boundary may send its first cancellation request; an actual
attempt is never repeated. Reads that exhaust the budget retain the last successful
rows for that relation and fail the boundary as incomplete.

Declarations are phase-header lines naming variables the body set, not values:

- `# handoff: VAR [VAR...]` — variables holding **run IDs** that intentionally outlive the
  phase (`-` for none).
- `# handoff-holds: VAR [VAR...]` — variables holding **custody hold UUIDs** that
  intentionally stay open. Unset or empty declares nothing. In both headers one variable may
  hold several whitespace-separated UUIDs; each must be a UUID. The driver round-trips the
  declared names itself; they need not appear in `provides:`. Phase 52 declares
  `OUTBOX_CASE3_HOLD_ID` (case 3's completed run keeps its hold; the other cases' holds
  must settle) and phase 72 declares `FRESH_ID` (the wedge run's fresh hold stays open
  after its cancel). A phase that declares nothing must leave nothing.

**Known residue.** Residue a failed boundary reports becomes *known*: later boundaries
still sample it and FAIL while it is present, but never wait for it (a boundary with only
known residue takes a single sample). Neither a later baseline nor a later
`handoff:` / `handoff-holds:` declaration exempts a known item that is still present. Such an
item is reported as `still present from <slug>` (the phase whose boundary first reported
it). Every later row of a phase that ran after a failed boundary is annotated
` [ran after contaminated boundary: <slug>[ <slug>...]]` (a SKIP, and a requires-miss FAIL that never
ran its body, are not), because a clean-looking result after a dirty boundary is not
trustworthy evidence.

Evidence: summary.md has a `## Boundary waits` table (phase, start_secs for the
phase-start reads, end_secs for the end-of-phase wait, total_secs) and a
`Total boundary seconds` sum. Per-boundary samples and reads are staged under
`$RUNROOT/boundary/<NN-slug>/` and copied to `artifacts/<NN-slug>/boundary/` for a phase
whose boundary FAILed. `E2E_BOUNDARY_TIMEOUT` and `E2E_BOUNDARY_INTERVAL` are knobs for the hermetic
driver test only; `run-e2e.sh` does not pass them through its `env -i` allowlist, so a normal
run uses the defaults (only invoking the internal `--e2e-sanitized` re-exec flag by hand
skips that allowlist).

## Live-DB candidate-selection test (`run-store-it.sh`)

The MR-close watcher's candidate-selection query (`ListMRWatchCandidates`) is the
one piece with no live-DB coverage from the fake-store unit tests. `run-store-it.sh`
spins up a **throwaway Postgres**, applies the real migrations, and asserts
candidate selection directly — including **rework suppression** (a non-completed
latest run yields no candidate) and the **no-superseded-MR-fallback** rule (a
latest *completed* run with a NULL `mr_iid` yields none, never falling back to an
older run's MR). It is isolated (unique container + loopback port, torn down on
exit) and self-contained:

```sh
./e2e/run-store-it.sh
```

The Go test (`api/internal/store/mr_watch_integration_test.go`) skips cleanly under
a plain `go test ./...` when `UZI_TEST_DATABASE_URL` is unset. The full PRD #24 gate
is `./e2e/run-e2e.sh` **and** `./e2e/run-store-it.sh`.

The script has since grown past that one query: it sweeps **every `*LiveDB` test in
the thirteen packages that carry one**, `store`, `handler`, `forgesvc`, `evalsvc`, `schedsvc`,
`workersvc`, `recovery`, `poller`, `hostedsvc`, `issuetrackersvc`, `runlifecycle`, `weeklywarn` and `analyticsprecompute`, serially (`-p 1`, one shared database). CI splits that one sweep across two jobs with
`UZI_STORE_IT_GROUP`: `test-livedb-workersvc` (`workersvc`, then `handler`, #4142) and
`test-codex-refresh-lostreply-e2e` (`rest`, every package outside the workersvc group, then the combined
proofs). `test-api-store-it` is a thin context that requires both to have succeeded.
Unset, the script sweeps every package; any other value, empty included, refuses. A
`*LiveDB` test in a package the script's list does not name runs nowhere and still
prints `ok`, so a new live-DB test in any other package must add that package to
`ALL_PKGS` in the script (it joins the `rest` group).

**Focused proof.** To prove one package or test without the full sweep:

```sh
root="$(git rev-parse --show-toplevel)"; mkdir -p "$root/.uzi/scratch/tmp"
TMPDIR="$root/.uzi/scratch/tmp" UZI_STORE_IT_PKG=weeklywarn \
  UZI_STORE_IT_RUN='^TestWeeklyWarnGatesLiveDB$' ./e2e/run-store-it.sh
```

`UZI_STORE_IT_PKG` is a bare package name from `ALL_PKGS` (`weeklywarn`, not a path).
`UZI_STORE_IT_RUN` is a `go test -run` regex for top-level test names only (no `/`)
and needs `PKG`; unset, it is `LiveDB$`. The script refuses with exit 2 before
starting Docker on an unknown package, an empty or `/`-containing `RUN`, `RUN`
without `PKG`, `PKG` with `UZI_STORE_IT_GROUP`, or `PKG` with any opt-in combined
proof variable. `RUN`'s regex syntax is not pre-validated: Go rejects a malformed
pattern after the database has started. Because `-run` is a regex, a loose pattern can match a non-LiveDB
test: the "every top-level test ends in `LiveDB`" check runs after the tests, so such a
match (or one matching nothing) fails the proof after running; use anchored patterns.
The focused log is kept on success and failure; its path is printed as soon as it is
created (`Focused log (retained):`) and again as `Log:` on success. A focused pass is **not** the required
sweep: CI's groups remain the gate.

`TMPDIR` moves the script's log and the test binaries' `os.TempDir` files (and
`go-link-*`). Go's `go-build` work dir follows `GOTMPDIR` when set (uzi workers inject a
run-owned one; leave it inherited) and falls back to `TMPDIR` only when it is unset;
`GOCACHE`/`GOMODCACHE` are untouched.

The script runs each package in a separate Go invocation against the same DSN,
appending to one log for the aggregate and per-package guards. Each invocation has
a 10-minute timeout except `store` (30 minutes, raised for headroom in #4502), `handler`
(20 minutes) and `workersvc` (45 minutes).
With artifact admission coverage, the worker-service suite took nearly 18 minutes
in isolation and integrated sweeps exhausted 20 minutes. The local helper's larger
bounded deadline provides headroom; it changes no test selection, race checking,
or skip guards and is not a speedup. CI retains its own configured deadlines.
A failed invocation stops the sweep immediately.

## Recovery reset marker lifecycle

`reset-recovery-tables.sh` is hygiene for owned throwaway test databases. It
accepts only `--dsn`, a positional DSN, or `UZI_TEST_DATABASE_URL`; it ignores
`DATABASE_URL`. Loopback and `sslmode=disable` are preliminary guards, not proof
that a database is disposable. The database must also have exactly one row in
`uzi_test_harness.database_marker`, with `marker = 'recovery-reset-v1'`.

`test-database-marker.sql` creates that schema and text-primary-key table during
Postgres **initialization only**. Store-it and the e2e Compose overlay mount the
same fixture read-only at
`/docker-entrypoint-initdb.d/10-uzi-test-database-marker.sql`. Compose resolves its
source from the repository root, retains the base `pgdata` mount, and publishes
no database port. Store-it uses its root-derived fixture path.

A retained initialized volume does not run initdb scripts again: adding the
mount cannot mark an old database. An unmarked retained volume must be recreated
**only through its owned throwaway harness**, after confirming the exact container
and volume belong to that harness. Never mark an existing database manually or
recreate a real stack's volumes. There is no force option, and reset never creates
or repairs the marker.

Marker validation and the four deletes share one implicit DO transaction. The
order is public chunks, captures, holds, then episode notices. Unrelated data and
the marker remain. A marked database without recovery tables is a no-op. Missing,
malformed or unreadable markers, connection errors, and deletion errors fail
without a success banner. A held publication's RESTRICT hold FK refuses the reset
and rolls back earlier deletes; reset does not broaden deletion to publications.

Focused checks (no product builds or migrations):

```sh
task test:reset-recovery-tables    # hermetic; also reached by gate:repo
task test:store-it-cleanup        # hermetic; exact initialization mount argv
task test:reset-recovery-tables:live  # standalone Docker PostgreSQL proof
RESET_CLIENT_MODE=native task test:reset-recovery-tables:live
RESET_MUTATIONS=1 task test:reset-recovery-tables:live
```

The live task requires a responding Docker daemon and may pull `postgres:18.7`
(`UZI_STORE_IT_PG_IMAGE` overrides it). Docker-client mode is deterministic and
uses a loopback DSN; native mode requires host `psql` and fails explicitly if
absent, with no fallback. It creates unique `rrt-live-*` containers and two owned
volumes outside the `uzi-` namespace, cleaning only those exact objects. Logs and
mutation source exports stay under `.uzi/scratch/`. Startup is bounded to 90
one-second readiness attempts; an infrastructure or assertion failure stops the
suite and runs cleanup. Mutation mode additionally proves named tests reject a
bypassed marker guard, wrong or extra marker rows, deletion before validation
(using a raising DELETE probe), and a split transaction that fails on final notices.
It applies mutants only to the live task's own throwaway database.

## Phase registry (what it asserts)

The suite is now a **phase registry**: each assertion group lives in its own file
`e2e/phases/NN-<slug>.sh`, sourced in `NN` order by a fail-soft driver
(`e2e/driver.sh`). The driver runs each phase in an errexit-safe subshell, records
a PASS/FAIL/SKIP verdict, and keeps going after a non-critical failure so one
red phase no longer discards every downstream verdict. Phase headers (`# phase:`,
`# requires:`, `# provides:`, `# handoff:`, `# handoff-holds:`, ...) are parsed by the
driver; see [End-of-phase boundary](#end-of-phase-boundary) for the last two.
`./e2e/run-e2e.sh --list`
prints the table below (it reads only the phase-file headers, so it needs no
docker). The table is generated — `task check:e2e-registry-doc` fails if it drifts
from the phase files, and `task e2e:registry-doc` regenerates it. Edit the phase
headers, not the rows.

<!-- registry:begin (generated by `task e2e:registry-doc`; do not edit by hand) -->

| NN | slug | lane | critical | title |
|---|---|---|---|---|
| 00 | preflight | any | yes | PRD #966 M3: preflight — harness invariants (#366 dubious-ownership / #372 cross-uid push race) |
| 02 | server-setup | gitlab | no | PRD #3760: `/server setup` reuses the seeded connection and enables the seeded repo, then a disabled columnless one |
| 05 | lane-forgejo | forgejo | no | PRD #65 M9: the Forgejo lane (UZI_E2E_FORGE=forgejo) |
| 06 | lane-github | github | no | PRD #238 M8: the GitHub lane (UZI_E2E_FORGE=github) |
| 10 | least-privilege | gitlab | no | PRD #5 privilege checks: over-privileged connect is rejected + stored nothing; compliant connection is least-privilege |
| 11 | skills-authz | gitlab | no | PRD #16 skills authz: a non-admin cannot reach admin / other-user surfaces |
| 12 | cancel-queued | gitlab | no | cancel path: a queued run is cancelled server-side (no live poller) |
| 13 | worker-join-online | gitlab | yes | issue a worker join token and bring the worker online |
| 14 | worker-resource-stats | gitlab | no | worker self-reports container CPU/memory stats (PRD #49) |
| 15 | happy-path-restart | gitlab | yes | happy path: create a PRD issue and start a run |
| 16 | usage-limit-park | gitlab | no | PRD #35: opt-in park -> sweeper promotes -> resume SKIPS the gate -> completes |
| 17 | live-ws-cookie | gitlab | no | PRD #97 M2: a live /api/ws subscription receives a run_message frame during a run (not REST replay) |
| 18 | cli-smoke | gitlab | no | PRD #97 M2: uzi CLI drives the live api (run list matches + approve advances a run) |
| 19 | live-ws-bearer | gitlab | no | PRD #112 M1: a Bearer (uzc_) /api/ws subscription receives a live run_message frame |
| 20 | git-push-basic-auth | gitlab | no | PRD #97 M1: worker pushes the agent branch over git-over-HTTPS Basic auth (default coverage) |
| 21 | protected-branch-refused | gitlab | no | PRD #97 M1: the fake remote refuses a push to main under BOTH transports (protected-branch backstop) |
| 22 | steer-queue-delivery | gitlab | no | PRD #95: steer-queue delivery — Queued -> Received on consume, no run_message, no forge/token |
| 23 | secret-hygiene | gitlab | no | secret-hygiene assertions |
| 24 | xff-trust-boundary | gitlab | no | PRD #58: XFF forgery from the agent container must NOT mint fresh rate-limit buckets |
| 25 | uid-boundary | gitlab | no | PRD #51 M6: uid-boundary regression assertions (live image, setpriv-to-uid) |
| 26 | plan-reject-verbatim | gitlab | no | PRD #33: live plan reject with a verbatim reason -> verbatim failure_reason back through the worker |
| 27 | mr-close-watcher | gitlab | no | PRD #24: MR-close watcher (Human Review <-> In Progress on MR close/reopen) |
| 28 | skills-templates-tools | gitlab | no | PRD #16: skill delivery (builtin allocated -> claim -> synthesized plugin dir) |
| 29 | autopilot-lifecycle | gitlab | no | PRD #19 autopilot: map + opt-in the repo owner |
| 30 | autopilot-carry-item | gitlab | no | carry-item: concurrent cross-key settings PUT — the FOR UPDATE serialization rejects the equal-label race |
| 31 | ci-status-fix | gitlab | no | PRD #6: CI status sync + Fix CI + the verification stamp |
| 32 | agent-mr-fix-crosskind | gitlab | no | PRD #6: agent-MR same-branch fix + cross-kind race |
| 33 | uzi-eligibility-gate | gitlab | no | PRD #764: uzi run-eligibility gate (no PRD link required + Promote) |
| 34 | vault | gitlab | no | Vault modes: protected/Off restart claims, DEK sealing and legacy rewrap |
| 35 | judge-funnel | gitlab | no | PRD #46: run judge (stub) — funnel enqueue -> claim -> review -> durable review via the judge API |
| 36 | file-forge-issue | gitlab | no | PRD #68: file a forge issue from a judge recommendation |
| 37 | printed-instructions-menu | gitlab | no | PRD #98 M8c: printed instructions EXECUTED verbatim from the emitting command's own output |
| 38 | closed-issue-poller | gitlab | no | PRD #98 M8b/B6': a closed forge issue reaches Done THROUGH THE POLLER (M6's wiring) |
| 39 | review-row-cap | gitlab | no | PRD #98 M8b/B4': the server's row cap, and the truncation remedy executed against it |
| 40 | chat-agent | gitlab | no | PRD #39: in-app chat agent (stub) — create -> read(red-team) -> propose -> confirm -> dismiss -> idle -> continue |
| 41 | interleave-stream | gitlab | no | PRD #43 M5: interleaved multi-agent stream persists + replays (gapless seq, per-agent attribution) |
| 42 | api-outage-readoption | gitlab | no | PRD #1390: api outage recovery — boot grace, heartbeat re-adoption, claim dedupe |
| 43 | plan-revision-loop | gitlab | no | PRD #41: plan-revision loop (revise_plan -> re-plan -> re-park -> approve -> MR) |
| 44 | ask-user-clarification | gitlab | no | PRD #88: ask-user clarification (park -> answer -> resume -> approve -> MR) |
| 45 | bounded-concurrency | gitlab | no | PRD #42 bounded-concurrency scenario (stub-only) |
| 46 | run-health | gitlab | no | PRD #47: run-health detection (stall / loop / in-flight suppression) |
| 47 | rate-limit-meters | gitlab | no | PRD #53/#104: per-token rate-limit meters (seeded gauge row -> /me) |
| 48 | auto-selection | gitlab | no | PRD #111 M6 / #3844: an auto worker picks an eligible pooled token (soonest weekly reset), and degrades safely |
| 49 | docker-sidecar | gitlab | no | PRD #83 M2: rootless DinD sidecar + Decision-3 efficacy |
| 50 | worker-token-binding | gitlab | no | PRD #104: a worker's Anthropic binding reaches the claim payload; a rebind lands on the next claim |
| 51 | auto-stop-poison | gitlab | no | PRD #108 M5: auto-stop kills a run whose messages can't be saved (direct-to-API poison) |
| 52 | api-outage-outbox | gitlab | no | PRD #1391 + #1742: worker outbox survives an api outage (M5 spill+drain/tombstones, M6 write-ahead terminal replay; finalize-resume across an agent SIGKILL) |
| 59 | restart-agent | gitlab | no | PRD #966: restart the agent worker before schedule phases 60-62 |
| 60 | schedules-sweep | gitlab | no | PRD #966 M4: scheduled Planned-sweep (catalog enable, run-now tallies, uzi-gate filter, open-MR skip) |
| 61 | schedules-prompt | gitlab | no | PRD #966 M4: scheduled prompt run (issue-less repo->MR run via run-now) |
| 62 | self-improve | gitlab | no | PRD #966 M4: scheduled self_improve run (tracking issue, MR opened) |
| 70 | handoff | gitlab | no | PRD #966 M5: task/handoff run kind via `uzi handoff` (+ host-gitconfig transport) |
| 71 | mr-rework | gitlab | no | PRD #966 M6: mr_rework run kind (review-landed rework on a settled MR) |
| 72 | custody-lifecycle | gitlab | no | PRD #1349 M7: recovery custody-limit wedge repro + owner-disposition unblock |
| 73 | forge-unreachable-park | gitlab | no | PRD #1392 + #1324: forge park — pre-clone (promote+complete, owner hold/Resume/rehold no judge, cancel) and publication phase (MR-create 503 park, auto recovery, owner hold/Resume, zero model turns) |
| 74 | codex-activation | gitlab | no | PRD #1429 M6: the joined Codex public activation, proved offline (stub harness-neutral seam) |
| 75 | codex-rate-limit-meters | gitlab | no | PRD #1209: per-account Codex rate-limit meters (seeded snapshot row -> /me) |
| 76 | compose-web-dns | any | no | Compose web re-resolves API DNS for REST and WebSocket |
| 77 | run-env-vars | gitlab | no | PRD #4416 M2: repo run variables reach a run on both harnesses; the secret value never leaves the vault path (stub) |
| 78 | eval-zero-forge-writes | gitlab | no | Evals core (#4809): both eval trials finish with patches and perform zero forge writes (stub) |

<!-- registry:end -->

Phase 78 (`eval-zero-forge-writes`) checks that one two-candidate stub eval (one trial per
candidate) makes no forge write that the fake forge, the fakeremote bares or the forge-fake log
can observe during a bounded window. It requires both trials to complete with a patch. The eval
then waits for grading because the stub has no grader and grade admission is disabled. The phase
cancels the eval inside the observation window and deletes it during teardown. It compares
five legs across a window bracketed by two `GET /_e2e-window-*` markers: (a) the fake forge's
recorded state plus its `receivePackPosts` counter, (b) every ref in every fakeremote bare,
(c) a ref-update journal, (d) the forge-fake log between the markers scanned with
`fake_write_lines` (`lib.sh`), and (e) the forge-fake container identity. Leg (b) compares
all refs, not just `agent/issue-N` branches, because checkpoint, held, terminal and salvage
refs are forge writes too.

The journal is a `hooks/reference-transaction` hook plus `e2e-ref-updates.log` installed on
each bare by phase 78 alone and removed by its cleanup trap (a pre-existing hook is backed up
and restored). Its guarantee is narrow: while the hook, journal and writing process are
available, every ref update through Git's ref-transaction machinery leaves a journal line
before it commits; there is no crash-recovery or durability guarantee, and a write that
bypasses Git is seen only by leg (b) if it persists. The window guarantee is equally narrow:
it covers forge writes completed inside the window, with the final reads taken after claim
release. A push refused by `pre-receive` commits no ref, so under smart-HTTP it still fails
leg (a) through the receive-pack counter, and under the local transport it leaves no trace.
The phase ends with live negative controls (transient, persistent and symbolic refs, a
journal that fails closed, a label-catalog POST and an issue close); the MR and note write
patterns are covered by the hermetic `fake_write_lines` cases in `e2e/lib.test.sh`.

## How the fakes are wired (no real GitLab, no live session)

Run `task test:forge-fake-contract` standalone without Compose or Docker. It
requires Go, Git, OpenSSL with IP SAN support, and Node with capability-probed
built-in TypeScript strip support for erasable production TypeScript. Future
unsupported syntax fails loudly. It drives production worker MR
create/read/description-update/head operations and Go forge reads, refs, ancestry,
MR summaries and paginated issue comments across GitLab, GitHub and Forgejo,
using real HTTPS and independently seeded bare Git repos. Go has no MR create or
update operation; those contracts are covered by the worker client. The worker's
fetch seam maps generated API origins to loopback; DNS/default fetch is outside
this target. `task test:forge-fake` retains the separate raw HTTPS route suite.
Both run under `gate:repo`; no additional npm packages or loader tooling are
needed. A cold Go cache may fetch the module's existing dependencies and selected
toolchain, as with the other Go test targets.

- **`forge-fake`** (`e2e/forge-fake/`) serves, over HTTPS on `forge-fake.e2e:443`,
  the GitLab v4 subset the api (verify/list/get/create issue, **single-MR GET**)
  and the worker (create/list merge request) call. It applies issue label
  add/remove **faithfully** (so a card move survives a poller reconcile), exposes
  an `/_e2e/mrs/<iid>/state` mutator to flip an MR's state (the PRD #24 reviewer
  stand-in), and records what it saw at `/state/state.json` — **persisted on a
  bind mount** so the restart-resilience `down`/`up` does not make it forget
  issues/MRs (a real forge wouldn't). HTTPS is real: the api trusts the
  self-signed cert via `SSL_CERT_FILE`, the worker's `fetch` via
  `NODE_EXTRA_CA_CERTS`, so the worker's https-only MR guard is genuinely
  exercised.
- **The git remote** is a local bare repo the harness seeds on the host; the
  worker reaches it because a `url.<local>.insteadOf` gitconfig rewrites the
  https clone/push URL the api hands out. The worker's clone → worktree → commit
  → **push** path runs for real against it; the branch-pushed assertion reads the
  bare repo directly. This local-path leg stays the fast, hermetic default for
  every phase. Both transports keep each configured project on its own upstream bare.
- **git-over-HTTPS Basic auth is exercised on EVERY default run** (PRD #97 M1). A
  local-path push ignores all `http.*` config, so it never sends the worker's
  `Authorization: Basic` header — the exact blind spot the shipped
  `PRIVATE-TOKEN`-vs-Basic auth bug slipped through. So one dedicated leg drops the
  `insteadOf` rewrite for a single `group/repo` run and lets the worker fetch+push
  against `forge-fake`'s real git-smart-HTTP endpoint, which **401s any git op
  lacking a valid `Authorization: Basic` (`uzi-bot:PAT`)**. A run that reaches
  `completed` with its branch on the bare therefore proves the worker sent Basic; a
  credential-injection regression turns the run red. (The opt-in
  `E2E_GIT_SMART_HTTP=1` variant routes the *whole* suite over smart-HTTP;
  each configured project resolves to its own seeded bare, so the variant keeps the
  same independent-bare assertions as the default run.)
- **`main` is never touched — and the fake remote enforces it** (PRD #97 M1). Each
  seeded bare carries a `pre-receive` hook that refuses `refs/heads/main`, so the
  "push to main is refused" assertion is real, not vacuous. The backstop is
  self-tested under **both** transports (the hook fires in the agent image for a
  local-path push and in `forge-fake` for smart-HTTP, since the bare is one shared
  host dir): a `main` push is refused, a non-`main` branch push is accepted.
- **The executor** is the M2 stub with `UZI_STUB_PLAN_GATE=1`, so it drives the
  full M4 plan gate (emit plan → `awaiting_approval` → await verdict → implement)
  with no SDK.

Isolation: a unique compose project (`-p`), a per-run `--env-file` and scratch
dir, a random published web port, and `down -v` on exit. The user's own `uzi`
stack and the repo `.env` are never touched.

## Optional live capstone (user-gated — NOT part of the milestone gate)

Per the testing-credentials policy, M6 is provable on dummy creds + stub; a live
run is optional and **only the user triggers it**. To flip the harness to the
real Claude Agent SDK:

1. In `e2e/docker-compose.e2e.yml`, set the api's `UZI_SEED_ANTHROPIC_TOKEN` to
   **your existing** token (do NOT run `claude setup-token` / mint one).
2. Run with the SDK executor:

   ```sh
   UZI_E2E_EXECUTOR=sdk ./e2e/run-e2e.sh
   ```

The plan-gate + restart + cancel structure is identical; only the "work" step
becomes a real agent turn. No milestone assertion depends on this path.

Because a real agent turn takes minutes (not the stub's seconds), the completion
wait defaults to `1800`s under `UZI_E2E_EXECUTOR=sdk` (vs `90`s for the stub). The
seeded template spawns a reviewer subagent, so long turns are by design: an
observed live capstone took ~13 min (780s, 34 turns). Override with
`UZI_E2E_COMPLETE_TIMEOUT=<seconds>` if your turn runs longer.

Note: the base `docker-compose.yml` now wires `UZI_SEED_ANTHROPIC_TOKEN` from
`.env` into the api service (an M6 fix — it was missing, so the token boot-seed
was inert on a fresh stack and every real SDK run failed fast with "no Anthropic
token"). A normal `docker compose up` with the var set in `.env` seeds the token;
the E2E overlay sets it directly, so the harness does not depend on `.env`.
