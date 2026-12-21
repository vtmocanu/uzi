---
title: Worker setup
order: 60
audience: user
---

# Worker setup

A **worker** is the `uzi-agent` container: it connects to your uzi server, claims your queued runs, and drives them with the Claude Agent SDK. One worker per user is normal; it runs anywhere that can reach the server outbound (laptop, VM, CI runner), since it never needs an inbound port.

On a k8s deployment where an admin has turned hosting on, you can skip this whole page: provision a worker from **Settings → Workers** instead, on the **Add a worker** tab, and the cluster runs the container for you. See [Hosted workers](./hosted-workers.md).

## Online does not mean forge-reachable

**Online** reports heartbeat contact with the uzi API. A worker can be online
while its direct Git clone/fetch path is unavailable. The owner/worker/Git-origin
cooldown blocks claims before due, then permits one reserved ordinary attempt;
a timer is not a success signal. Human/model waits retain that reservation,
while stopped flights release it without marking the origin healthy.
Legacy workers without direct success telemetry can serialize that origin
for the active flight; upgrading enables earlier verified clearing.

Distinguish this cooldown from a run's timed `recovery_wait` retry, its
NULL-retry owner hold, and source custody. Local-only or unverified work still
needs protection; moving to a sibling requires the complete guarded history
check. Owner Resume queues an attempt and can still be blocked by admission.
See [Forge unreachable at clone](./run-recovery-wait.md#forge-unreachable-at-clone)
for the cap, safe placement and mixed-version behavior.

## 1. Generate a join token

In uzi, open **Settings → Workers**, then the **Add a worker** tab, and use the **Register your own worker** card to register a worker (give it a name, e.g. `laptop`). The join token is shown **once**: copy it now, since only its hash is stored server-side (register a new worker if you lose it).

![Settings → Workers, showing a newly generated join token](img/worker-setup-join-token.png)

## 2. Anthropic credential

The worker runs agents against your own Anthropic credential, which must already be saved in uzi: see [Anthropic tokens](./anthropic-token.md). It's decrypted server-side and handed to the worker only inside a run's claim response, never stored on the worker beyond that run.

**Which credential, if you have several.** By default a worker spends your default token. To point it at a different one, use the picker on its row in **Settings → Workers**, or `uzi worker set-token <worker-id> <label>`. Because the token rides each claim rather than the worker, a rebind takes effect on that worker's **next claim** — no restart, no re-issued join token, nothing to change in your `.env`. Two caveats worth knowing before you rely on it:

- A bound worker's **chat** runs still spend your *default* token; the binding covers the run lane (issue, autopilot, and CI-fix runs).
- Deleting the token a worker is bound to does not break the worker: it silently falls back to your default from the next claim.

## 3. Run the worker

**Bundled compose profile** (the common case): set `UZI_WORKER_TOKEN=<join token>` in your `.env` (see [configuration.md](./configuration.md)), then:

```sh
docker compose --profile agent up
```

This starts the `agent` service pointed at the compose network's `api`, with its data on the named volume `agentdata`. Once it registers, **Settings → Workers** shows it as **online**.

**Standalone**, for a different host or a remote server: run these commands from the repository root (note the `-f` selecting the template Dockerfile, see [Worker templates](#worker-templates) below). First save the join token in a dedicated file outside the repository/build context, and replace `/absolute/path/worker-token` with that existing file's absolute path:

```sh
docker build -t uzi-agent -f agent/templates/base/Dockerfile .
docker run -d -e UZI_API_URL=https://uzi.example.com \
  -e UZI_WORKER_TOKEN_FILE=/run/secrets/worker_token \
  --mount type=bind,src=/absolute/path/worker-token,dst=/run/secrets/worker_token \
  -v uzi-agent-data:/data --cap-drop ALL \
  --cap-add SETUID --cap-add SETGID --cap-add SETPCAP --cap-add CHOWN --cap-add DAC_OVERRIDE \
  --security-opt no-new-privileges:true uzi-agent
```

The five capabilities support the root startup window; the entrypoint then drops to the unprivileged worker with only SETUID/SETGID, so it can launch agents under a separate runner UID. Keep the token bind mount writable: startup re-owns the mounted file to UID/GID 10001 and sets its mode to 0400. This changes the backing host file's permissions and, on Linux, its ownership; desktop container runtimes may map ownership differently. A generic read-only bind mount refuses to start because the entrypoint cannot enforce that token posture. File delivery keeps the join token out of the worker's environment.

To cap Go build and runtime parallelism, and optionally set a soft Go memory target, for the commands a worker runs, add `-e WORKER_GO_BUILD_PARALLELISM=2 -e WORKER_GO_MAXPROCS=2 -e WORKER_GO_MEMLIMIT=6GiB` to the `docker run` above, or set the same variables in the compose `.env`. All are optional and unset by default; see [Worker Go concurrency defaults](./configuration.md#worker-go-concurrency-defaults) for accepted values and limits.

Put a TLS-terminating proxy in front of a worker reached over an untrusted network: `api` itself listens plain HTTP.

## Worker templates

A worker image is built from a **template**: a curated, code-reviewed Dockerfile under `agent/templates/<name>/`. Templates exist for heavy or system-level dependencies a per-repo tool provisioner can't supply well (a JDK, system libraries); everyday CLI tools belong to the repo, not the image. Two ship today:

| Template | What it adds | Use it when |
|---|---|---|
| `base` (default) | Node 26 + git + bash + make + the `docker` CLI + go + python3 — the minimal worker | Most repos |
| `jvm` | `base` plus a JDK (`java`/`javac`) | Repos that build or test Java |

Every worker also ships the `docker` CLI and a default go/python3/pip toolchain, baked at build time onto both templates' `PATH` — no per-repo provisioning needed for either. The `docker` CLI alone can't run anything until a daemon is wired up: see [Docker inside a worker](./worker-docker.md). go/python3/pip share the nix store's first-run-only warm cache described under [Tool provisioning](#tool-provisioning) below: they refresh only when `/nix` is deleted and the worker reprovisions, not on every worker image upgrade. The baked set also covers a handful of everyday utilities (`ripgrep`, `opentofu`/`tofu`, and others) beyond go/python3/pip — the shared manifest at `agent/devbox-global/devbox.json` is the canonical list, not this page.

Pick a template at build time with the `WORKER_TEMPLATE` variable, which selects `agent/templates/<name>/Dockerfile`:

```sh
WORKER_TEMPLATE=jvm docker compose --profile agent build agent
WORKER_TEMPLATE=jvm docker compose --profile agent up
```

With `WORKER_TEMPLATE` unset, compose builds `base`. Set it to a **bare template name** only (one of the names above): it is interpolated into the Dockerfile path, so a value with `/`, `..`, or an absolute path is unsupported and would resolve outside `agent/templates/`. Standalone, point `docker build -f` at the template's Dockerfile and use the repository root as the context (e.g. `-f agent/templates/jvm/Dockerfile .`).

Each template's Dockerfile bakes its own name into the image as `UZI_WORKER_TEMPLATE` (a fixed literal, independent of the `WORKER_TEMPLATE` build variable), and the worker **reports** that at register, so **Settings → Workers** shows each worker's template. Because the reported value is the image's own baked-in identity, it flags a genuine mismatch when you build with one `WORKER_TEMPLATE` but declared another at issuance. This is observability only: the join token is still the sole trust anchor, so a worker's reported template is never used to accept or reject it.

## Docker sidecar

A worker's `docker` CLI (above) is inert without a daemon: bring up a **docker-capable worker** to actually run containers.

```sh
UZI_DIND_SOCKET=/run/dind/docker.sock docker compose --profile agent --profile agent-docker up
```

This adds a rootless Docker-in-Docker sidecar alongside the ordinary `agent` service; leave `UZI_DIND_SOCKET` unset (plain `--profile agent`) and nothing changes from today. See [Docker inside a worker](./worker-docker.md) for the trust model, the hosted (k8s) path, and sizing.

## Tool provisioning

Beyond the image's baked-in tools, a run can install **per-repo CLI tools** (kubectl, opentofu, jq, and so on) on demand with [devbox](https://www.jetify.com/devbox) (nix under the hood). Users set a repo's tool profile, opt into a repo's own `devbox.json`, and admins manage the allowlist — all covered in [Per-repo tools](./worker-tools.md). The operator points to know:

- **New outbound egress.** Installing tools reaches the **devbox resolver** (`search.devbox.sh`, hit by `devbox install` to turn `name@version` into a nix ref), the **GitHub API** (`api.github.com`, hit by `devbox install`'s generated dev-env flake to resolve the nixpkgs revision — forge-independent, nixpkgs lives on GitHub regardless of your forge), and then **nix substituters** (`https://cache.nixos.org` plus any you configure) to fetch the package — the *new* egress this feature adds. A worker also reaches the forge directly for git (clone/fetch/push), so its full outbound set is `api` + the forge + `*.anthropic.com` (the Claude API) + `api.openai.com`/`chatgpt.com`/`auth.openai.com` (the Codex API, ChatGPT-subscription backend, and OpenAI auth host — reachable regardless of which harness you actually run, since the restricted tier's allowlist is namespace-wide, not per-harness) + the container-registry pair `ghcr.io`/`pkg-containers.githubusercontent.com` + the resolver + `api.github.com` + the substituters. Allow the resolver, `api.github.com`, and the substituters through an egress firewall if you run one; on a hosted kube-native worker the resolver, `api.github.com`, and the default substituter (`cache.nixos.org`) are already on the shipped FQDN allow-list — but not any additional substituter you configure yourself, which you'll need to allow separately.
- **Provisioning is secret-scrubbed.** The install runs in a subprocess stripped of the forge token, the Anthropic token, and the join token, so a package's build hook cannot read your credentials. Only an explicit allowlist of tool environment variables (`PATH` and nix's TLS/locale vars) is passed back to the agent.
- **Provisioning failure fails the run** with a clear message rather than silently continuing without the tool.
- **The admin allowlist is gated to what the image bakes.** This is a server-side rule, not an egress one: allowlisting an unbaked package or saving it to a tool profile is rejected with a 400 naming it, and a run that reaches claim with one still fails the claim — enforced regardless of what a worker can reach. (A hosted kube-native worker can now resolve an arbitrary package name via the devbox resolver above — that egress was widened, not tightened, to unblock provisioning — so the resolver being reachable is not what enforces the baked-only rule.) So an admin can only allowlist a package the worker image already bakes into its shared devbox toolchain (`agent/devbox-global/devbox.json`). Allowlisting a new tool means baking it into that toolchain and rolling the worker image; the gate rejects the alternative with a clear message instead of letting a run hang. `kubectl` and `nodejs` are the two documented exceptions that stay allowlisted without being baked — see [Per-repo tools](./worker-tools.md#the-allowlist-admins).

The worker image installs a **pinned** devbox binary and nix at build time (no floating installer, no first-run download). Storage: the nix store is the `agentnix` volume at `/nix`; devbox/nix per-user metadata lands HOME-derived under `/data` (the `agentdata` volume).

Both persist across Compose restarts. To refresh the nix store, first run `docker compose -p <project> rm -s -f agent`, then `docker volume rm <project>_agentnix`, replacing `<project>` with your actual Compose project name. Recreate the worker using `docker compose -p <project> up` with your existing Compose profiles and configuration so it re-downloads packages. These steps keep the database (`pgdata`) and the repositories (`agentdata`).

## Resource stats and sizing

Once a worker is running, the **Workers** page, and the Overview's Capacity rail
show live CPU, memory, and disk gauges, self-reported by the worker from its
own cgroup and filesystem on every heartbeat. A worker under real load (running
the e2e suite) reported `cpu 1%` / `mem 0.1/4 GiB` / `disk 7.1/20 GiB` — a small,
honest number, since the SDK subprocess and git were mostly idle between tool
calls.

**Setting a memory limit is what makes the percentage bar appear.** With no limit,
the gauge shows absolute memory used and no bar. CPU shows a percentage whenever
the collector has a prior sample to diff against — it reads "—" on the very first
tick or right after a cgroup/process source flip.

**Compose** already sizes the `agent` service by default (`docker-compose.yml`):
`cpus: ${AGENT_CPUS:-2}` and `mem_limit: ${AGENT_MEM_LIMIT:-4g}` — 2 CPUs, 4 GiB
out of the box, so the memory bar appears without any extra configuration. Tune it
via `AGENT_CPUS`/`AGENT_MEM_LIMIT` in `.env` (see [Concurrent runs](#concurrent-runs)
for how to size these against `WORKER_MAX_CONCURRENT_RUNS`), or edit the service
directly for a one-off value.

**Kubernetes**, on the worker pod's container:

```yaml
resources:
  requests:
    memory: "1Gi"
    cpu: "500m"
  limits:
    memory: "4Gi"
    cpu: "2"
```

**A [docker sidecar](#docker-sidecar) costs more** on top of either number above: budget roughly an extra **1-2 GiB memory / 1 CPU** for the `dind` daemon itself, plus its own storage for pulled images and build cache — a compose `dinddata` volume, or its k8s equivalent. Under compose, `dinddata` only grows: once you don't need what's cached, first run `docker compose -p <project> rm -s -f agent dind`, then `docker volume rm <project>_dinddata`, replacing `<project>` with your actual Compose project name. Recreate the services using `docker compose -p <project> up` with your existing [Docker-sidecar setup](#docker-sidecar), including its Compose profiles and configuration. These steps keep the database (`pgdata`) and the repositories (`agentdata`). On a hosted k8s worker the equivalent is a persistent per-worker PVC (`dind-data`), and a `dind-meter` sidecar samples its fill level and supports automatic cache pruning and, under a stricter terminal-run maintenance gate, DinD PVC recycling under sustained pressure — see [Docker inside a worker](./worker-docker.md#dind-data-metering-and-automatic-pruning) for what that covers and what it doesn't. Expect a real workload — uzi's own e2e suite pulls `postgres:18.7` and builds `api`/`web`/`agent` through the sidecar — to land in the **5-20 GiB** range.

**On a hosted k8s worker, a per-pod Codex command cache draws on the pod's ephemeral storage, separately from the dind budget above**: it exists only under the uid split. A worker-only emptyDir (`codex-cmd-cache`) holds one directory per run with that run's Codex command build cache (`GOMODCACHE`/`GOCACHE`/npm). It is removed at the end of a run only when its command roots have all drained, its cache reservations have settled and no measurement is still running, and via `--remove-cache` after a cache-holder loss under the same conditions; otherwise it is kept on disk until the startup orphan reaper sweeps it. While a run is live, its cache is measured after commands and rotated to a fresh generation when a complete measurement reaches or exceeds the per-run budget, or when the measurement is unknown (incomplete, failed or timed out) (`UZI_CODEX_COMMAND_CACHE_RUN_BYTES`, default 4 GiB, `0` turns it off; see [Configuration](./configuration.md)). Rotation is best-effort with no hard size bound, and a command is never refused for cache size. It counts toward `workers.ephemeralRequest`/`workers.docker.ephemeralRequest`, the docker tier's 5Gi default adds provisional headroom for it (issue #1757), unmeasured; the plain tier's 512Mi does not yet, pending a hosted measurement of a Go-heavy Codex run's peak usage.

What the gauges mean:

- **CPU %** is the share of *allowed* CPUs used, not host CPUs: with the compose
  default (`AGENT_CPUS=2`) or a `2` CPU k8s limit, 100% means both are saturated.
  With no CPU limit, it's normalized by the host's core count instead.
- **Memory** matches `docker stats`, not the raw cgroup number: reclaimable page
  cache is excluded, so a git-heavy workload pinning cache near the limit doesn't
  cry wolf.
- **Freshness**: the worker samples every 15s (heartbeat) and the UI polls every
  10s, so a gauge can lag reality by up to ~25s — not a live feed.
- **Disk** shows used/total bytes per reported volume — `/nix` (the tools
  cache) and `/data`, each a separate bar when both are reported, one bar when
  only one is. A volume that fails to report (no `/nix` mount in dev/compose,
  for instance) shows no bar for that volume rather than a misleading zero. A
  docker-capable hosted worker additionally shows a **Disk dind** bar for the
  `dind-data` volume — used/total bytes, plus an inode percentage shown
  alongside only when the (rounded) inode fill exceeds the (rounded) byte
  fill. It is sampled by the `dind-meter` sidecar and reported by
  the worker on its own heartbeat. On eligible persistent hosted workers,
  fresh sustained byte or inode pressure also drives gated DinD maintenance;
  this is separate from legacy pressure recycling (Docker: nix only; plain: nix/data). **DinD state,
  including named volumes, can be lost; the shared run directory `/data/runner` is on the data PVC and is kept on pod replacement.** See
  [Docker inside a worker](./worker-docker.md#dind-data-metering-and-automatic-pruning).
- A dropped or malformed sample self-clears the gauge for that one tick (by
  design: stale-but-plausible is worse than briefly blank) rather than holding a
  stale-looking value.
- **`source: process`** (hover the gauge for the tooltip) means the reading covers
  the worker process only, blind to the SDK/git/devbox child processes it spawns.
  This happens on a cgroup v1 host, when running un-containerized in dev, or under
  `cgroupns=host` (an older/explicit runtime setting) — the common containerized
  case (private cgroup namespace, the Docker/kubelet default) reports the full
  container instead and needs no configuration.
- An **offline** worker shows its last-known stats dimmed, never live-looking.

## Worker disk safety (PRD #1809)

A run's build caches can grow far faster than the worker's data volume
shrinks on its own, so uzi bounds them on a worker instead of relying only
on the last-resort [disk self-heal recycle](hosted-workers.md#disk-self-heal).
The bounded subtrees are the Go build cache (`.cache/go-build`), the Go
module cache (`go/pkg/mod`), and the npm cache (`.npm/_cacache`); other
caches, including `node_modules` and pip's, are not individually tracked or
trimmed by the mechanisms below. These reduce pressure; periodic selection
cannot guarantee a particular failing run parks before failure. Admission
and hard thresholds use the higher valid byte or inode used fraction;
missing or invalid accounting, including missing or zero inode totals,
falls back to the valid pair. Thresholds
and switches are unchanged. Five mechanisms:

1. **Cache drop on park.** A Claude run parked with its process ended
   (`limit_wait`, `recovery_wait`, `paused`) has its rebuildable caches
   dropped immediately — everything else in its HOME (the transcript,
   session state) stays for the resume, so nothing needed to pick the run
   back up is lost. This immediate drop is Claude-run-only (a Codex run's
   caches sit on its own per-run volume); the periodic reclaim pass below
   drops the caches of any process-ended parked worker-owned HOME, no
   harness filter.
2. **In-run cache cap, two layers** (D4). A *soft* layer trims a running
   run's own caches (least-recently-used entries first) at a proven quiet
   point between turns — no live process, never judged from file mtimes —
   whenever they exceed the run's share of the volume (by default also
   capped at an absolute 15 GiB per run, `UZI_RUN_CACHE_CAP_MAX_BYTES`); a run that stays over
   the cap parks preventively (uncounted, so this cannot by itself fail a
   run). A *hard* layer watches the data volume itself on every stats tick,
   independent of turn boundaries, and — only once the volume nears the
   api's disk-pressure threshold — acts on the Claude run with the largest
   measured cache bytes among registered runs. It stops that run and parks it with a **counted**
   `data_volume_full` park only while its executor is running and the server
   has acknowledged `running` for a status report newer than its last
   non-`running` report and newer than any declined or unreadable reply
   (reports are ordered by when they were sent; a `running` report still
   awaiting its reply changes nothing). A Claude run that
   is not running (cloning, at its plan gate, in a revision turn, waiting
   on a question or follow-up, finalizing) is not stopped: its rebuildable
   caches are dropped in place instead and it keeps its gate. Because of
   that, the Go caches of a run in a revision planning turn or in finalize
   can disappear under a running tool command (the tool rebuilds them), and
   a question already posted to the feed stays visible if a pending stop
   parks the run instead of entering that wait.
   See [`UZI_RUN_CACHE_CAP_ENABLED`/`UZI_DISK_HARD_STOP_ENABLED` and the
   rest of this group](configuration.md#worker-disk-safety-prd-1809) for the
   exact thresholds and how to tune or disable either layer.
3. **Periodic reclaim and a bounded admission stop** (D7, D5). Separately
   from the in-run cap, the worker periodically sweeps for space it can
   prove safe to remove — a terminal run's leftover HOME, a parked run's
   rebuildable caches, an aged model-pass HOME — and runs the same sweep
   out of cycle whenever the volume crosses a soft threshold below the disk-
   pressure line. The worker stops claiming from the moment the volume
   crosses that soft threshold — including a resume of one of its own
   parked runs; the run-lane claim cannot be narrowed to this worker's own
   work — not only after a reclaim pass finds it still over. This admission
   stop is itself time-bounded: once a reclaim pass that started after the
   crossing has finished and the volume is still over the soft threshold
   `UZI_DISK_ADMISSION_MAX_WAIT` after the crossing, claims reopen (with a
   warning) so a worker with nothing left to reclaim does not idle forever;
   they close again only on the next fresh crossing.
4. **Strict disk-full classification and safe retry** (D6). This treatment
   covers the claim/resume preflight and worker-owned clone/fetch writes.
   A preflight below the free-space floor, or a recognised `ENOSPC`/`EDQUOT`
   signal or git diagnostic attributed to the data volume and confirmed
   against its free bytes and inodes, triggers one more reclaim pass and
   one safe retry or recheck. If still full, the worker parks the run
   as `recovery_wait`/`data_volume_full` instead of failing it outright. A
   later write is not added to this classification or retry. The separate
   executor-failure deferral below can also produce a counted park. The
   claim/resume and clone/fetch park shares the lifetime cap
   (`UZI_RUN_DISK_PARK_MAX`, shared with the hard-stop park). At the default,
   three counted parks are timed; the next counted park holds for owner
   Resume/Cancel with a NULL retry time (#3969). The hold preserves the count,
   custody, worker/session affinity and other budgets. Resume queues one ordinary
   attempt, subject to admission; another counted park reholds. `0` means
   unlimited timed counted parks; preventive parks remain uncounted and timed.
   See [Worker data volume
   full](run-recovery-wait.md#worker-data-volume-full) for exactly what an
   owner sees and how counted parks differ from preventive ones.

5. **Full-volume terminal-failure deferral** (#1829). An issue run's direct,
   otherwise-untyped executor rejection can take one counted disk park after
   its writers and reports settle and one bounded reclaim wait, without
   restarting the command, provider or executor, even if reclaim frees room.
   This requires exact-generation running ownership, a compatible API and
   fresh valid byte and inode accounting confirming fullness on the actual
   worktree and HOME's data-volume device. Setup, finalize, bookkeeping and
   settlement errors, typed recovery outcomes and owner controls keep their
   existing handling. Recognizable typed, wrapped or trusted security/guardrail
   failures remain excluded, including admission, launcher and plan-wiring
   refusals. Preserved trusted types and `cause`/`interruption` wrappers remain
   excluded. Complete legacy reasons are recognized directly and through leading
   `<context>: <reason>` envelopes with a literal colon and space. Contexts may
   contain apostrophes; double-quoted or multiline contexts, alternate separators,
   quoted reason diagnostics and producer-domain near-misses are not legacy
   refusal envelopes. Ordinary opaque failures keep their existing handling.
   The exclusion fixtures pin this boundary in
   `agent/test/runner-terminal-disk-deferral.test.ts`. Approval revisions are
   unchanged, including in-place cache relief. This is current-fullness policy, not write attribution: an
   unrelated opaque error can coincide with fullness and be deferred. For
   actual trusted refusals, only completely erased-origin opaque failures remain eligible
   under this accepted coincidence residual.
   Capture retries are bounded; a safely quiescent run can park with an
   unverified capture while retaining its original clone, HOME, session,
   journal and custody. That degraded recovery requires this worker and can
   lose newer work on another worker. The cap bounds automatic counted retries,
   not misclassification; an unlimited configured cap remains unlimited. See
   [Worker data volume full](run-recovery-wait.md#worker-data-volume-full)
   for recovery limits and [ADR-1809](../adr/1809-per-run-cache-bounds.md#full-volume-terminal-failure-deferral-1829)
   for the policy boundary.

The disk hold adds no capacity-based auto-resume, cleanup or reclaim authority.
Existing stop/quiesce and safe rebuildable-cache drops bound the park's resource
activity; the held run runs no executor capacity-polling loop. Open source
custody stays protected, including when the forge has no output; archives remain
exportable and expire independently. Worker-local unpublished work is not
guaranteed to survive worker or storage loss, and parking promises no power-loss
durability. Finish the serving-API rollout before relying on owner holds: older
APIs retain generic promotion behavior. The distinct #3865/#3882 successor-refusal
path, #3330 recovery budgets and #3329 genuine-idle reclaim/no busy-pressure policy
remain unchanged. See [Worker data volume full](run-recovery-wait.md#worker-data-volume-full).

**Go build scratch** (#3870). A Claude run's Go temporary build tree
(`$WORK`) lives in a per-run, per-claim directory under the run HOME,
`.uzi-go-work/g<N>`, set as `GOTMPDIR` for the lead CLI and the pre-plan
dependency install (Bash commands and subagents inherit it). The general
`TMPDIR` and `DOCKER_HOST` are unchanged, and the run HOME is not visible to
Docker-in-Docker, so stage anything a container needs in the worktree or the
shared `TMPDIR`. `go build -work` directories can be inspected while the run
is live, but they may disappear at a process-ended park, at a re-claim (older
generations) or at terminal cleanup. A park, the periodic reclaim or a
re-claim removes it only once no process of the run (by HOME, cwd or that
`GOTMPDIR`) is left; terminal cleanup removes it with the HOME. If the worker
cannot create it, the run launches without `GOTMPDIR`. It is not capped and
does not count toward cache bytes, only toward the run HOME's size. Old
shared `go-build*` residue in `TMPDIR` is not collected. See the
[ADR-1809 amendment](../adr/1809-per-run-cache-bounds.md#amendment-3870-park-only-go-scratch).

**Runner `TMPDIR` scratch reclaim (#4043, #4182) is requested by default in the chart.**
The [pod-epoch reclaim pass](worker-docker.md#pod-epoch-shadow-reclaim) carries a
scratch phase for orphaned top-level directories under runner `TMPDIR`
(`/data/runner/.tmp/uzi-runner` on a split-UID worker, `/data/runner/.tmp` on a
single-UID one). Chart `workers.epochReclaim.scratchDeletion: true` maps to
controller `UZI_WORKER_EPOCH_SCRATCH_DELETION="true"`, which renders worker
`UZI_EPOCH_SCRATCH_DELETION=1` for persistent Docker workers. The worker reads it
once before creating the pod epoch; this is independent of attempt deletion,
which remains selector-gated and off by default. The startup
`pod_epoch_reclaim_activation` line reports boolean `deletion_requested` and
`scratch_requested`, not proof of deletion.

The default supplies no attestation: `workers.docker.podEpochReclaim.runtime`
remains empty, and undeclared or unattested passes keep scratch. A requested
phase deletes only at a fresh `eligible` + `attested` verdict under the existing
exclusion and settlement protections and ADR-3153 residuals. The worker image
must include the #4171 fix (merged at `7cd46526`). Older controllers or deployments
outside the chart with absent env leave scratch reclaim off; older workers
ignore the new env, so a rendered `1` is not proof of activation. See
[configuration](configuration.md#controller) for exact values and
[startup disable and observation](run-recovery.md#runner-tmpdir-scratch-reclaim-startup-disable-and-observation)
for rollout evidence and limits.

The `scratch`
object then reports `state` and `reason` (fixed tokens), `layout`, the counts
`examined`, `kept` by reason, `eligible` (admitted at census time; a leaf
demoted before its delete is also counted under `kept`), `deleted`, `residue`
and `helper_failed`, and the flags `estimate_partial`, `list_overflow` and
`not_idle_after`. Per-run `run-<uuid>` leaves (#4420) add the kept reasons `run_active`,
`run_retained`, `run_unknown`, `run_unreadable`, `run_local_active` and `run_local_unknown`,
and `run_local_sources` (counts by fixed source token); see
[per-run TMPDIR leaves](run-recovery.md#per-run-tmpdir-leaves-4420). The byte figures `eligible_allocated_bytes_estimate`,
`deleted_allocated_bytes_estimate` and `shared_bytes` (hard-linked files) come
from allocated blocks, and `statfs_free_delta_unattributed` is the change in
available bytes across the delete loop from all writers, so none of them proves
that storage was freed (`reclaim_bytes_state` reads `estimated` or `unknown`).
Hosted before/after-byte acceptance and the owner keep-default decision remain pending on #4043; no hosted proof is claimed.

**The [disk self-heal recycle](hosted-workers.md#disk-self-heal) (PRD #837)
remains a last resort on plain hosted workers**, where sustained pressure can
drain and recycle nix/data, losing everything on `/data`. After the fixed #3852
controller deploys, hosted Docker workers keep their data PVC: explicit nix
pressure permits nix-only recycle; other causes defer with
`disk-recycle-skipped-docker-data`. A full Docker data volume therefore relies
on the run's park-and-trim and supported manual cleanup until #3431 M1b
deletion is activated and #3329's idle roll lands. Use the inspect/discard procedures in
[Run recovery](run-recovery.md#retained-sources-with-no-open-hold-worker-local-inspect-and-discard),
or enlarge the PVC where the StorageClass allows it; do not delete the PVC or
pod by hand to free space. These worker-local mechanisms do not recycle `/nix`.
See [configuration.md](configuration.md#worker-disk-safety-prd-1809) for
every tunable in this section and its default.

## Online, offline, busy

- **online**: a recent heartbeat arrived within the server's staleness window.
- **offline**: no heartbeat in time; the server re-queues eligible runs within their episode allowance, otherwise holds or fails them under [worker-death recovery policy](run-recovery-wait.md#worker-recovery-exhausted).
- **busy**: the worker holds one or more non-terminal runs — by default just one at a
  time; see [Concurrent runs](#concurrent-runs) to raise that.

## Quarantined worker

A worker can **quarantine** itself ([#2213](https://github.com/vtmocanu/uzi/issues/2213);
design record [ADR-2213](../adr/2213-worker-residue-quarantine.md)). It is a fail-closed
stop for one situation: a process running as the worker's own runner uid, whose
environment or working directory cannot be read (either one) and that nothing ties
to a live run, was found on the worker. On a single-uid worker such a process may read the
environment of every child the worker starts afterwards, which holds the forge
token (a git child) or a provider credential (a Claude or Codex turn), and
nothing on that worker can kill or contain it.

**What triggers it.** Only a single-uid Linux worker quarantines, and only for
that one finding (the process-quiescence verdict reason `unreadable_unattributed`).
A worker-wide, credential-free scan runs on every claim before the clone fetch
(both harnesses, and the review lane before its fetch) and inside the quiescence
proofs that scan processes. A Codex run's own-mode proof normally does not scan
processes, so it neither scans nor latches; the one exception is the owner-cancellation
cleanup, which forces a process scan and can therefore latch. Under the [uid split](proc-hardening.md) a worker never
quarantines: the existing solitary-kill path and the uid boundary already contain
the process. Every other unproven state (a kill that could not be confirmed, a
HOME reap that left a process, an unreadable status file, a helper failure) keeps
refusing the work that needed the proof, as before, without quarantining the
worker.

**What it blocks.** While quarantined the worker:

- claims nothing, on the run, cross-check and chat lanes;
- starts no git child that carries the forge token;
- starts no new Claude or Codex provider turn.

A provider turn that was already running when the worker quarantined is **not**
killed: it runs to its boundary (the end of that turn, plan step or iteration),
where the run stops. Heartbeats, terminal reports, the outbox drain and their
journal sweeps keep running, so the worker stays visible and its runs can be
reported. The live recovery re-drive and the predecessor settlement sweep are
skipped while quarantined.

**What happens to active runs.** A run that is stopped on this worker fails with
`fail_origin = worker_residue_blocked` (see [Run activity](run-activity.md)). The reason depends on
what stops the run, not on which run detected the process. A run stopped by one of
its own quiescence checks that blocks on the process (the pre-clone check, the
finalize proof, a canonical reseed, orphan reclaim or predecessor capture, or a recovery capture after its
bounded retries) fails with a plain residue-blocked reason that usually names the
process (an orphan reclaim or a terminal-disk recovery capture reports a fixed text instead),
for example "could not be proven gone by the worker-wide check before the clone
fetch (...); no clone was fetched" or "the run's clone could not be proven quiescent
(...)". A run stopped because the latch refused its next turn, credentialed git
command or claim fails with "this worker is quarantined (...)". Some checks do not
stop the run when they block (a milestone checkpoint, a pause, a limit or wall park,
a completion hold, a shutdown requeue, the terminal retire). A run that continues
fails at a later step in one of the two ways above; a park or requeue stands and the
run resumes on another worker (never a Codex run at generation 1 or later, which only
its recorded worker may resume; see [Codex runs held for their last worker](./run-recovery.md#codex-runs-held-for-their-last-worker)), or here after the restart; at the terminal retire the
run has already reported. The failed run's clone, its generation
hold, its recovery pins and its journal are kept. Nothing is uploaded and no
custody is released while the worker is quarantined, so the run's held work is
still there for the [usual recovery](run-recovery.md). Two releases are exempt,
because they involve no source and refusing them would strand custody: a
**completed** run's custody release, and the release of a hold taken before any
clone existed (a pre-clone park). The terminal clone retire also keeps the clone
while the worker is quarantined; a completed run's clone is therefore kept until
you clean it up by hand, because no sweep removes it.

**The local archive.** For a run refused by the latch (the "this worker is
quarantined" reason) with committed work already in the worker's bare repository,
the worker also writes a verified, credential-free copy
under the data directory (`/data` in the container, `UZI_DATA_DIR`):

```
<dataDir>/recovery-archive/<runId>/g<generation>.bundle
<dataDir>/recovery-archive/<runId>/g<generation>.manifest.json
```

The bundle is anchored in the bare by the ref `refs/uzi-archive/<runId>/g<generation>`.
A run that fails with the plain residue-blocked reason gets no archive. When the capture succeeds,
the run's failure reason ends with `Committed work
archived on the worker: head <H>, bundle sha256 <S>.` Without that sentence there
is no verified archive (no committed work in the bare, a failed verification, a
bundle over the recovery size cap, or the 120-second capture deadline). Only the
commits already in the bare are covered; commits and uncommitted edits newer than
the last checkpoint exist only in the kept clone. Check an archive on the worker
against the head in the failure reason. `git bundle verify` is not a completeness
check (it reports a bundle with a missing blob as okay), so prove completeness by
cloning the bundle into a throwaway directory:

```
git bundle list-heads <dataDir>/recovery-archive/<runId>/g<generation>.bundle
sha256sum <dataDir>/recovery-archive/<runId>/g<generation>.bundle
git clone --mirror <dataDir>/recovery-archive/<runId>/g<generation>.bundle "$(mktemp -d)/verify.git"
```

`list-heads` (which works anywhere) must name exactly `<H>`, the `sha256sum` must
equal `<S>`, and the `git clone --mirror` must succeed (an incomplete bundle fails with
`remote did not send all necessary objects`). Those
two values live in the api's run row, which a process on the worker cannot reach,
so a mismatch means the file was altered after it was written. Nothing is
uploaded off the worker: it is a local copy, not a recovery capture, and it is not
read by the api.

**Releasing it.** The quarantine is held in memory and has no release other than
a restart. Restart the worker's container (the pod, for a
[hosted worker](hosted-workers.md)). A restart also removes the unreadable
process. Then start the failed runs again; the existing
[recovery](run-recovery.md) of the kept clones and holds applies unchanged.
The worker image has no in-container supervisor that restarts the node process on
its own; adding one would break this release rule.

**Where it shows.**

- `uzi worker list` and `uzi admin workers` append ` (quarantined)` to the status,
  for example `online (quarantined)`.
- `uzi tui`'s worker view shows when it latched and the reported cause (plain
  text; the cause comes from the worker and is untrusted).
- `uzi admin workers --json` carries `residue_quarantined_at` and
  `residue_quarantine_cause` on each worker.
- The web Workers settings page and the admin worker lists show a `quarantined`
  badge on the worker; its tooltip carries the latch age and the reported cause
  (untrusted text).
- **Admin → Health** raises the `fleet.quarantine` warning, see
  [Admin health](admin-health.md#the-checks).

The api learns of it from the worker's heartbeat only (the api advertises the
`worker_residue_quarantine` feature and the worker sends the member only when it
did), so an api restart shows the worker as not
quarantined until its next heartbeat. Any run can cause a quarantine by leaving
such a process behind, so on a shared worker a restart is the cost of that.
Credentials a process could read before it was detected are not revoked.

## Hibernation cache prune capability

A Docker-capable worker with the pressure prune enabled also advertises
`hibernation_cache_prune_v1`, which lets the api run the
[cache prune before hibernation](hosted-workers.md#cache-cleanup-before-sleep) on it.
Without it the worker is not pruned and hibernates as before.

## Lost memory authority

A guard-enabled worker can lose memory authority mid-life: the api stops
advertising `worker_memory_pressure_v1` (an api downgrade below the version that
advertises it) or the worker's heartbeat is rejected so it drops its negotiated
features (for example the api restarted with `UZI_ACTIVE_SNAPSHOT_DISABLED`).
Registration runs once at startup, so the worker cannot regain authority on its
own. The worker sends `memory_authority` (`held` or `lost`) on each run-lane
claim (protocol feature `worker_memory_authority_claim_v1`, registered with the
guard), and the api withholds guard-bound runs from a worker that reports `lost`
or, being capable, omits the member. Withheld kinds stay `queued`; the worker
still claims judge, job, cross-check, review and isolated-fetch runs. Chat and
the cross-check lane are unaffected. Guard-disabled workers never register the
capability and are unchanged; an older worker image lacks it and is never gated
(its claims fail until restart, as before).

The worker also advertises `memory_park_settlement_v1`, only together with
`worker_memory_pressure_v1`. It carries the settlement receipt a fully settled
memory park sends and the reference its next claim presents. With an old api or
an old worker there is no receipt and no reference, and the park stays
unqualified (see [Run recovery](run-recovery.md)).

**Releasing it.** Restart the worker's container (the pod, for a
[hosted worker](hosted-workers.md)). Only a fresh registration restores
authority; a heartbeat never does, and there is no self-restart or retry.

**Known limits, until the restart.**

- Runs the worker aborted and requeued stay pinned to it while its heartbeat is
  fresh (up to `WORKER_AFFINITY_CEILING`, default 2h) and wait queued until the
  worker restarts or the ceiling lapses.
- The ephemeral provisioner and the capacity and queued-reason counts still
  count the worker as able to take guard-bound runs. This is not time-bounded:
  it persists until that worker restarts. The gate prevents failing admissions;
  it does not promise automatic rerouting.
- A busy healthy worker may defer a run to the idle lost worker for up to
  `WORKER_SPREAD_GRACE` (3x the poll interval).
- A claim already in flight when authority is lost still fails closed in
  `bindWorkerMemory`.
- During a rolling api deploy, an old replica rejects a claim body carrying the
  member (400; the worker retries on its next poll), and an old replica's
  heartbeat advert can briefly make a still-authorized worker omit the member
  and be withheld from guard-bound runs (it still claims the exempt kinds).
- An api downgraded below the version that advertises
  `worker_memory_pressure_v1` predates this gate too, so while it runs the
  worker's claims fail in `bindWorkerMemory` as before; the gate applies once
  the api is upgraded again, until the worker restarts.

**Where it shows.**

- `uzi worker list` and `uzi admin workers` append ` (memory authority lost)` to
  the status.
- `uzi admin workers --json` carries `memory_authority_lost_at` (api clock: the
  first gated claim since the worker's last registration or api start).
- `uzi tui`'s worker view shows `memory authority lost ... ago` with the note
  that guard-bound runs are withheld until the worker container restarts.
- The web Workers settings page and the admin worker lists show a
  `memory authority lost` badge.
- **Admin → Health** raises the `fleet.memory_authority` warning, see
  [Admin health](admin-health.md#the-checks).

The api keeps this record in process memory only, per api replica: with several
replicas each surface shows only the gated claims the replica serving it handled,
so it can be missing or flicker between replicas. It resets on an api restart
(the gate itself does not: it reads the claim request and persisted capabilities)
and reappears on the worker's next run-lane claim poll. An entry clears on a
`held` claim, a re-registration, a worker delete, or 24 hours without a gated
claim. See [ADR-2396](../adr/2396-worker-memory-guard.md).

## Message outbox

An api outage — of any length — no longer costs a run its message feed. The worker's message batcher keeps flushing to `api` as usual; once flushes have been failing transiently for `WORKER_TRANSIENT_TRIP_MS` (default 10m), it stops trying the network and starts spilling run messages to a durable, authenticated on-disk outbox under `<dataDir>/outbox` instead of tripping the run. A per-worker drainer replays the backlog, in order, once the api comes back — however long the outage lasted, as long as the retained data stays within the quotas below; past them, some message frames are dropped and replay as contiguous per-seq gap markers rather than the original messages. The outbox can't grow without bound: a per-run quota, a worker-total quota, an in-memory buffer cap while spilled, and a retention window on fully-drained runs (`WORKER_OUTBOX_RUN_MAX_BYTES`, `WORKER_OUTBOX_MAX_BYTES`, `WORKER_OUTBOX_SPILL_BUFFER_BYTES`, `WORKER_OUTBOX_RETENTION`) all keep how much disk it ever holds bounded — see [configuration.md](./configuration.md#worker-container-agent) for every knob and its default.

**Same-uid caveat on the hosted runtime.** A [hosted worker](./hosted-workers.md) runs the `#58` single-uid posture (see [proc-hardening.md](proc-hardening.md)): the model process shares the worker's own uid, so it can read the outbox's signing key and forge, truncate, or delete any run's outbox files. There, the outbox protects against an api outage, not against a hostile model — integrity and durability against the model itself are a documented residual, closed by a later container-split follow-up (the model running in its own container behind an IPC boundary). On a self-run worker's [uid-split](proc-hardening.md#the-mechanism-as-built-mechanism-a1) start, the outbox tree is unwritable by the `runner` uid the model runs as.

## Surviving an api restart mid-run

For Codex subscription flights that negotiated operation admission, an API
outage blocks the next supported new model dispatch, even without a known
cooldown. Already dispatched turns and preservation continue under existing
controls, budgets and deadlines; the restoration semantics below still apply.
See [operation-admission upgrades](installation.md#codex-account-admission-upgrades).

The message outbox above keeps a run's message feed intact across an api
outage; this is about the run's own status. On every heartbeat and claim, a
worker reports which run-lane attempts it's actually executing and in which
phase (running, or parked at a plan-approval or clarifying-question gate).
Once the api is back (after a short boot grace where it holds off declaring
workers stale, so a worker that only lost the api and not its own health
isn't wrongly re-queued), it uses that report to restore a run the outage
flipped to `queued` back to its exact phase within one heartbeat — no
re-queue budget spent, no new custody hold. A run that was genuinely
re-queued during the outage gets that charge refunded once it's back. See
[configuration.md](./configuration.md#server-api) for `SWEEPER_BOOT_GRACE`
and the related knobs.

The same write-ahead journal covers a run-lane attempt's terminal outcome (an issue run, a judge, or a review; chat is excluded — it never carries a claim generation to fence on). Before the worker ever sends a `completed`/`failed` report, it journals the outcome to the same durable outbox tree the message outbox above uses, keyed by the run and its claim generation. Once the api is back, replay sends the run's own messages first and the outcome only after they've caught up, so a run that finished during the outage still gets its MR and its final state exactly once — a journaled outcome is never re-attempted, and a duplicate claim on the same run is refused rather than executed. If the worker container restarts mid-outage, it resolves every pending journal from disk before its claim loops start, so the outcome lands even though the executor that produced it is gone. An outcome the api permanently refuses (most often because the run's messages can't be reconciled, or a completion permit no longer matches) is never discarded on a timer: it's surfaced on the run as a held outcome and cleared only by the owner explicitly cancelling with the discard bit set (`uzi run cancel --discard-pending-outcome`, or the same confirmation from the run page). Same-uid caveat as above: the outcome journal lives in the same worker-owned tree as the message outbox, so on the hosted single-uid runtime it protects against the outage, not against a hostile model.

A restart in the narrower window before that journal exists is also covered, once in the initial recovery episode (issue #1742). Right after the agent's final result, and before the worker starts finalizing (fetching the branch back, pushing, opening the MR), the worker writes a small authenticated finalize-pending record; it is not an outcome. If the worker container restarts while finalizing, it reports that record on register, and the api re-queues the run once even when that episode's re-queue budget is already spent, provided `RUN_MAX_REQUEUES > 0` and the lifetime finalize-resume marker is unused. Owner-started worker-death recovery episodes get no extra allowance. The run resumes through the ordinary claim path and completes only through the normal completion path at a later claim generation (the next claim, or the one after it when that claim first captures retained work and parks) (the claim-generation fences, plus the completion permit where the run is interlocked). A crash before that record is durable, or a slow restart without timely attested proof, uses ordinary disposition: requeue under the episode cap; at exhaustion, hold for the owner when recorded recovery evidence or uncertainty exists, otherwise fail `worker_lost` (not proof that no unrecorded worker work survives). The extra resume is once per run, never renewed by owner Resume, and off at `RUN_MAX_REQUEUES=0`, and `uzi run recovery` reports a source it could not archive as retained `source_only` custody rather than offering an export. See [ADR-1742](../adr/1742-finalize-resume-allowance.md).

## Run artifacts and the sandbox

The worker provisions `.uzi/scratch/` inside each runner checkout before the
agent starts. [ADR-1719](../adr/1719-run-scratch-dir.md) records the path policy.
Use it for gate logs, screenshots and plain exported review snapshots.
For a gate log, create a unique file with
`mktemp .uzi/scratch/gate-log.XXXXXX`. A snapshot exported with `git archive`
has no git metadata or installed dependencies; run git-dependent gates in the
real checkout. Scratch persists only while the identical runner clone is
retained through a park and resume. A reseed, even on the same worker, and a
cross-worker recovery create an empty scratch directory. Do not rely on it for
durable recovery.

The worker locally excludes the scratch directory from ordinary staging.
Checkpoint and final publication refuse a scratch path in any commit being
sent or an index/WIP capture. The check covers the branch's full history, so a
branch that ever committed a scratch path stays refused even after a later
commit deletes it. An ignore rule does not prevent forced staging;
publication refusal guards that case. A repository collision at `.uzi/scratch/`
fails provisioning instead of replacing repository content.

Direct file-tool paths are limited to the run worktree on Claude and Codex.
The one exception is on the Claude run lane: `Read` may open a file directly
inside that run's own SDK tool-result spill directory (the "Output too large ...
Full output saved to" file); Write, Edit, Glob, Grep and the other lanes keep the
worktree-only rule (see [ADR 2332](../adr/2332-sdk-spill-read-allowance.md)).
The read-only Claude Plan and Code cross-checker (for a Codex lead) is stricter:
`Read`, `Grep` and `Glob` only (plus the SDK's end-turn `StructuredOutput`
tool, which carries only its final verdict and touches no files), with one path guard that confines them to its
own checkout, apart from its own SDK spill files under its home. It also denies
absolute, home-relative and `..` Glob/Grep patterns as defense in depth; the
runner uid it runs as is the boundary, not that pattern check. See
[Cross-check](./cross-check.md#claude-checker-isolation).

This is a tool policy, not a promise that every shell command is filesystem
confined: Claude's Bash guardrail screens commands but does not jail paths;
Codex also screens the shell working directory, and uses Landlock only when
the operator turns its command sandbox on (`UZI_CODEX_COMMAND_SANDBOX`, off by
default). OS permissions and the worker/runner uid split still apply. The
existing credential and `.git` restrictions also apply inside scratch.

### Environment facts in the lead's prompt

Before the lead's first turn (the plan turn, or the first implement turn on a
run with no plan turn, e.g. a pre-approved resume), the worker runs a fixed
probe it owns (a constant `node -e` script, never a repo script). It measures
three facts: whether `/proc` can be enumerated (a `/proc` mounted with
`hidepid` or `subset=` lists entries but hides other processes, so it counts
as limited), whether the command's actual `$HOME` is writable, and whether its
actual `$TMPDIR` is writable. A probe
that times out or fails is reported as "not verified", never as access being
available.

The timeout and the point in the run differ by harness. On Claude, the probe
runs as the runner uid with the agent's SDK env — a copy with `NODE_OPTIONS`
and `NODE_PATH` removed, so nothing outside the fixed script can change what
it runs — with a 2-second cap, right after tool provisioning finishes and
before the JS dependency install starts. On Codex, the probe runs through the
same registered command sandbox the agent's shell commands use, right after
the first provider epoch starts and before any turn, with a 10-second cap: it
starts a sandboxed command root, not a bare process, so it needs longer. On
Codex the result is cached for the run rather than re-measured when the
provider epoch is recreated, and each Codex command gets its own private
`$HOME` and `$TMPDIR`, so "writable" there says nothing about what persists
between commands. Either way, if the worker cannot confirm the probe's own
process was cleaned up — a check that can add a short bounded wait after a
timeout — the run fails before that first turn rather than reporting a fact
it can't stand behind.

The worker also passes through, unprobed, the harness and whether Docker is
wired — worker configuration, not a measurement. It reports no egress tier:
the worker receives no egress-tier configuration to pass through.

The facts feed the prompt on a schedule that differs by harness. On Claude,
the issue plan prompt and the first implement prompt carry them; the CI-fix
and self-improvement plan prompts do not. On Codex, the plan prompt and each
regular implement prompt carry them; a completion-rework follow-up or a
clarification continuation replaces that prompt and does not, relying on the
same session having already seen the block. The block lists only the limits and "not
verified" facts it found, plus a Docker-not-wired line when Docker isn't
wired on this worker — so on a non-Docker worker it appears every run, even
with every probed fact `ok` — plus a fixed rule: when a gate is blocked by a
verified limit, the lead records it as not run or blocked, runs the checks
that remain valid, and names the CI or other test lane that must complete
validation. A plan needs an **Environment limits** section only when a
measured fact actually affects its planned validation — a missing `/proc`
alone does not prove a gate is blocked.

When the block has anything to report, the worker also posts one status
line to the run's activity summarizing the facts, e.g. `environment facts
(codex): /proc limited; $HOME ok; $TMPDIR not verified; docker not wired`.
This is what makes the [uzi-watcher](../.agents/skills/uzi-watcher/SKILL.md)
plan-trap check for a gate the environment facts affect actionable without
reading the full transcript.

## Publication refusal and branch supersession

A CI-fix or MR-rework run stops further publication when the worker proves a
stable forward advance on the remote branch that supersedes its candidate.
With the upgraded api, the run is `cancelled` with stop kind `branch_moved`,
shown as a neutral stopped outcome. The worker activity feed reports
`remote_branch_advanced` and the exact observed remote tip; the existing
`stop_reason` carries them in the owner API, board, CLI and web views.
Publication refusals on other run kinds keep a `scratch_publication_refused`
failure. A refusal involving rewritten candidate history or an unknown or
failed verification is also a failure, rather than benign supersession. Publication-refusal reasons use
allowlisted codes; untrusted remote text and command stderr are not displayed
in those reasons.

The worker captures the publication baseline once under the Git lock during
clone creation or adoption for each claim: a pinned tip, confirmed absence,
or an unverified state. Only a pinned baseline with verified ancestry supports
supersession. Reclaiming a run captures a new baseline; the original
run's baseline is not promised across worker restarts. The proof covers the
observed remote interval and does not prevent a write after the final
observation. A push may already have applied even if its response was lost
and the remote then advanced: this outcome means further publication stopped,
not that the candidate was never applied. Candidate recovery uses existing
[capture and custody](./run-recovery.md), with no new capture guarantee.
The landing interlock tracked in #2403 is outside this change.

**Rollout: upgrade the api server before upgrading workers.** The upgraded
server handles both CI-fix and MR-rework supersession and accepts the bounded
cause and tip through existing fields; no new wire fields are required.
Older servers accept those fields but retain MR-only handling and a static
cancellation reason, so CI-fix can still land as failed. An upgraded worker
paired with an older api may show an MR cancellation reason implying the
candidate was not applied; that older wording does not establish whether an
earlier push applied.

## Proactive memory guard

Operators can opt into a worker-wide memory guard with
`WORKER_MEMORY_GUARD_ENABLED`; it is **off by default** and needs six explicit
numeric settings. See [configuration](./configuration.md#worker-memory-guard)
for Compose, standalone and hosted wiring, validation and sizing inputs.
There are no calibrated production thresholds; fixture values are unmeasured
and are not production recommendations. Roll out the API advertising
`worker_memory_pressure_v1` before enabling workers. For a worker-first rollout,
keep the guard disabled until the API is ready, then enable with a fresh
registration/restart. Enabled workers refuse startup against an unsupported
API or invalid registration incarnation (`UnsupportedMemoryAPI`). Heartbeat
feature growth creates no authority; shrink revokes reservation/signal authority
while the original flight still owns settlement, feedback and source custody.

One monitor shares the worker's cgroup budget across its configured
concurrency. It can intervene in enrolled **Codex and Claude model shell commands**,
using the exact registered supervisor and process start ticks; approximate
tree RSS ranks candidates while the cgroup working set,
`max(0, memory.current - inactive_file)`, determines pressure. Internal probes,
provider/credential processes, boundary/checkpoint/capture operations and
cross-checker authority are outside the delivered adapters' scope. Enrollment
adds no process authority and changes no concurrency setting; see
[ADR-2396](../adr/2396-worker-memory-guard.md).

Cgroup memory PSI is optional. The hard path (working set at or above the
limit minus reserve) fires on PSI-capable and PSI-less hosts alike; early
intervention also needs real PSI in two consecutive samples, so a host without
`memory.pressure` (read fails with `ENOENT` or `ENOTSUP`) runs hard-only.
Other PSI read errors, or malformed PSI, make the sample unavailable and
inhibit intervention. The worker logs one warning when PSI is unavailable
("worker memory guard: cgroup memory PSI unavailable; early intervention
disabled, hard intervention continues on valid core accounting") and one info line when it is restored. The working set is an
estimate, not an OOM predictor: inactive file pages can be dirty or slow to
reclaim, so it can underestimate pressure (dirty/writeback validation is
deferred), and allocation bursts, stalled sampling, node pressure and
Docker-in-Docker memory remain outside it. See
[configuration](./configuration.md#worker-memory-guard).

A confirmed command drain, resolved outcome and fresh low-usage dwell are
required before another intervention/retry. The per-run memory-episode
allowance survives ordinary redispatch. Exhaustion, uncertain drainage or
unconfirmed outcome reporting takes the capture/owner-hold path; see
[Memory-pressure holds](./run-recovery.md#memory-pressure-holds).
Capture can fail, leaving local custody retained without a downloadable
archive or a latest-work guarantee. An unconfirmed park ACK does not release
custody. Codex command bounds stay 60 minutes, or 120 minutes with root-lead
`long_running: true`; memory feedback does not extend those deadlines or
supersede abort, output-cap or ordinary command cleanup ownership.

### Claude runs with the guard enabled

On a guard-bound Claude run (`RunRunner` runs: the issue, mr_rework, ci_fix, self_improve, prompt and task kinds, not task-review), the worker replaces
native `Bash` with its own in-process command tool, `mcp__uzi_cmd__bash`, and
disables native `Bash` and `Monitor`. What changes for those runs
([ADR-2396 D8](../adr/2396-worker-memory-guard.md#d8-claude-adapter)):

- Commands are foreground only. The deadline defaults to 2 minutes and the
  maximum is 60 minutes (`timeout` in milliseconds); at the deadline the
  command and every descendant are stopped. There is no background mode and no
  automatic extension. Every call starts at the repository root.
- At most 8 commands per run may be live; the 9th is refused with a visible
  error.
- Commands one agent issues together run one after another, not at once (the
  8-command cap counts all agents on the run), and a command placed after a
  batch of subagents waits for that batch. To keep the integration gate
  overlapping the review, the lead delegates the gate to one subagent in the
  same batch as the reviewers.
- Inline output is capped at 30000 characters (start and end preview). A
  best-effort spill file under `.uzi/scratch/uzi-cmd/` is capped at 64 MiB and
  truncated beyond that; it is bounded, not a promise of full output.
- A command that exits on its own returns a result starting with
  `Exit code: N`, the exit status of the supervised shell invocation. For a
  simple sequence that ran to completion that is normally the last command's
  status, so a trailing `grep` with no match marks the result an error even
  when earlier output shows success. A code above 128 can also mean the shell
  or its last command was stopped by a signal, which the number alone does not
  establish. Every non-zero `Exit code` result carries a note saying so.
  Timeout, cancellation and supervision-failure results have their own
  `Command ...` headlines. The call the memory guard selects receives a
  `worker_memory_pressure` JSON result instead, while a command stopped when
  no such result takes precedence can still report an ordinary `Exit code`.
- `Monitor` is unavailable, native `TaskStop` is unchanged, and a role whose
  shell grants are all scoped `Bash(...)` entries is unavailable on that run.
  Inherit-all roles are unchanged. With the guard disabled nothing changes.
- Commands run at the runner uid with the CLI environment minus provider
  credentials, the worker token, `UZI_API_URL` and the worker spawn mark. This
  matches native `Bash`; it is not isolation.
- On pressure the selected call receives a `worker_memory_pressure` tool
  error. If the worker loses memory authority mid-turn (the API stops
  advertising `worker_memory_pressure_v1`, or the worker shuts down), the turn
  is aborted and follows the existing recovery/requeue policy. Restart the
  worker to regain authority, as for Codex: registration runs once at startup,
  and until then the API withholds new guard-bound run claims from that worker.
  An already in-flight claim can still fail enrollment under the existing
  authority fences.
- Both harnesses distinguish retired authority, exhausted allowance,
  lifecycle phase holds and memory-pressure holds. A pressure-held command
  waits within its original command deadline and remaining run budget for
  at most one configured quiet dwell plus sample/response margin. It then
  rechecks the original authority and command restrictions before starting,
  or returns the current refusal reason. This wait neither releases the
  guard's latch nor promises a recovery time. Phase holds require finishing
  the pending answer, approval or follow-up step. Exhausted episodes require
  owner Resume after the memory-pressure park.
- After an intervention, the lead and subagent prompts carry advisory backoff
  guidance: stop heavy work, report the intervention to the lead, and allow at
  most one reduced, serial retry of the interrupted check, only after a
  confirmed drain. This is prompt guidance, not enforcement.

**Startup preflight.** With the guard enabled the worker launches the command
supervisor with an inert child before registering, and requires it to start,
answer one observation and drain cleanly within 15 seconds. On failure it logs
`memory guard launcher preflight FAILED — refusing to register` with a
reason (for a supervisor profile refusal, `profile:<field>`) and does not start. This applies to every
guard-enabled worker, including Codex-only workers, and single-uid workers
whose capability bounding set or NoNewPrivs fails the supervisor profile.

**Claim gate and what is not built.** A worker that loses memory authority
mid-life is gated at claim time, see
[Lost memory authority](#lost-memory-authority). The API does not otherwise
check whether a worker can run Claude guard-bound work before dispatching it:
a worker that fails the launcher preflight still refuses to start. Enable the
guard fleet-wide only after checking that workers pass the preflight, and watch
for refused startups after enabling it.

This is proactive mitigation, not OOM prevention: allocation bursts,
stalled sampling and node pressure can still kill the worker. A separate
Docker-in-Docker cgroup needs its own sizing. Keep concurrency configured
for the shared run, chat and checker workload; enabling the guard does not
force it to one. An actual worker OOM still follows the worker-death requeue
path described below.

## Plan-revision retry rollout

Upgrade the API before workers. The API advertises `plan_revision_retry_v1`;
new workers use its source-gate write fence and atomic revision receipts when
negotiated and the source evidence is available. Missing evidence or older
peers keep their existing compatibility fallback; this does not repair
mixed-version flights. No migration, command, setting or status is added.

Each accepted human revision gets at most three automatic provider-turn
re-drives in a live flight, across continuation stages, after bounded inner
retries. Backoff is 5/10/20 seconds plus 0–20% jitter, capped at 30 seconds.
On expiry, the old plan and pending feedback remain at a live, busy gate.
The poller and active snapshot stay live: a provider-spending cap does not
guarantee drain completion or unblock an image roll. Existing drain/shutdown
policy is unchanged. See [owner recovery steps](./run-recovery.md#when-plan-revision-retries-expire).

Reclaim does not restore the allowance, expired wait or predecessor chain.
Claude and Codex replay a still-pending revise against the persisted plan on a
subsequent admitted claim. Codex rebuilds the planning context without a saved
conversation; the input becomes APPLIED only after the revised plan persists,
and applied feedback is not replayed again. A new flight may get a fresh
allowance. Initial claims and existing episode, credential and transient
redispatch paths prevent an unconditional lifetime bound. Custody protections
and missing-snapshot reconciliation retain their existing boundaries.

CI critical-path impact: **UNMEASURED**. Local check duration is not a CI estimate.

## Concurrent runs

By default a worker executes one run-lane run at a time, alongside its separate
cross-check and chat lanes. Set `WORKER_MAX_CONCURRENT_RUNS`
above 1 (see [configuration.md](./configuration.md)) to let it run several runs
concurrently, each in its own slot. A slot is roughly one SDK CLI process, its git
operations, and any devbox tool provisioning it triggers — size the cap to what the
host can actually run at once; the worker still honors a value above the soft
ceiling of 8, but warns at boot that it probably shouldn't. The worker bounds
its run pool and reports the cap at registration for
**Settings → Workers**. The API also uses the advertised cap when admitting
legacy plan checkers on the run lane; dedicated checkers have their own cap.

A run parked at the plan-approval gate holds its slot for the whole wait, up to
`WORKER_PLAN_APPROVAL_TIMEOUT` (default 24h) — approve your plans, since an
unapproved one pins a slot until it times out. On timeout an unanswered
ordinary plan gate ends the run **cancelled** with reason `plan approval timed
out` (not failed); an approve or revise committed first wins, and an owner
reject or cancel already recorded keeps its own outcome. A pending verdict is
waited for (the expiry is re-sent every 2 minutes, for up to 30 minutes) and
wins if it arrives. If the expiry is refused for good, its outcome is
uncertain or that bound passes, the worker stops its flight without a terminal
report and keeps custody: a run still at the gate is re-presented by a later
claim with a fresh deadline, and a run whose expiry did commit is already
cancelled. A run still at the gate whose automatic requeue budget
(`RUN_MAX_REQUEUES`) is spent is not re-presented automatically: like any lost
execution it parks at owner-only `recovery_wait` (resume it to re-present the
gate) or, with no recorded recovery evidence or custody, fails `worker_lost`. The
retained same-gate handoff deadline is unchanged: a custody stop that keeps the
hold and work. Against an api without `plan_approval_expiry_v1`, on a claim without input
receipts, or on a witnessed (recovery) gate, the timeout still fails the run. See [Plan approval
gate](./run-activity.md#plan-approval-gate). At the default cap of 1 that's
already today's behavior. A run parked on a clarifying question holds its slot
the same way, up to `QUESTION_TIMEOUT_SECONDS` (default 24h) — see [Answering a
question](./run-activity.md#answering-a-question).

Raising the cap is an informed trade-off, not a free speedup:

- **Bash isn't jailed to its own worktree.** The guardrail denies push and
  credential-reading commands but not writes outside a run's own worktree, so a
  prompt-injected run could shell-write into a sibling's worktree or the shared
  bare-repo cache.
- **One container, one memory budget.** An actual OOM can kill the whole container,
  requeuing eligible in-flight runs together; raise the API's `RUN_MAX_REQUEUES`
  alongside `workers.maxConcurrentRuns > 1` to give affected runs more automatic
  worker-death retries per episode. Registration cannot attribute the memory consumer, so
  there is no innocent-sibling exemption. At exhaustion, recorded recovery evidence
  or uncertainty holds for owner Resume; no recorded recovery evidence or unresolved
  custody keeps `worker_lost`, without proving absence of unrecorded work.
  The API default is 3; 0 disables automatic requeues, but owner Resume still queues
  one explicit attempt. For Helm, use the existing generic `api.config` route
  (`api.config.RUN_MAX_REQUEUES`), for example:

  ```yaml
  api:
    config:
      RUN_MAX_REQUEUES: "5"
  ```
- **One Anthropic token, N runs.** Every slot on a worker shares that worker's
  credential, so a higher cap multiplies 429 pressure on it — the SDK's own
  retry/backoff is the only mitigation today. Binding two *workers* to two
  different tokens does split the pressure between them; binding cannot split
  it *within* one worker, and uzi never fails a throttled run over to another
  credential on its own.
- **Same-repo runs still serialize.** Two concurrent runs against the same repo
  queue behind each other at the git layer — correct, just not actually parallel.

These are single-container, shared-resource specifics (a shared filesystem, memory
budget, and Anthropic token); the cross-run credential read is closed by the
worker/runner uid split (PRD #51, [proc-hardening.md](proc-hardening.md)) on the
root-started compose stack (a #58 single-uid start does not split). The design behind this feature
(`adr/0042-worker-run-concurrency.md`) has the full research and the
container-per-run model that eventually closes the rest. How a queued run
picks *which* worker to land on, across a multi-worker fleet, is a separate
decision — see [ADR-216](../adr/0216-fleet-aware-claim.md) and
[Multiple workers, removing a worker](#multiple-workers-removing-a-worker)
below.

**Hosted workers don't set `WORKER_MAX_CONCURRENT_RUNS` directly.** For a
controller-managed k8s worker (see [Hosted workers](./hosted-workers.md)) the cap
comes from the chart value `workers.maxConcurrentRuns` (default 1), which the
controller renders into the pod's `WORKER_MAX_CONCURRENT_RUNS` env for you. Raising
it is an operator action: apply updated chart values with the new cap. The
controller Deployment gets the updated `UZI_WORKER_MAX_CONCURRENT_RUNS` env and
restarts; the restarted controller renders a changed worker pod-template hash.
Reconciliation then rolls each worker under the existing drain rules: busy workers
are cordoned when admitted and wait indefinitely for genuine idle, including
assigned queued, paused and waiting/gated runs. Run-bound workers remain outside
pacing but follow the same busy-drift policy. The unchanged 24h drain deadline now
bounds only independent nondrifted pressure/nix-size maintenance; shortening it
cannot force this template upgrade. Global emergency ForceRoll may interrupt runs
and lose all capacity, while custody-held data and independent DinD guards remain
authoritative (see [ADR-422](../adr/0422-decouple-worker-version.md) and
[Draining and cordoned](./hosted-workers.md#draining-and-cordoned)). No new
published controller or chart release is required. Size the preset to hold that
many concurrent runs. It's the same knob described above, and raising
it opts into the same intra-user residuals just covered. An ephemeral (run-bound)
hosted worker is recorded with a run cap of 1, whatever it advertises, since
its run lane serves its bound run (or an eligible lease follow-up). Its separate
cross-check lane can serve that run's plan checker. Its `/data` volume also has its own
operator-set size, 40Gi by default, rather than its size preset's (see
[Type and size](./hosted-workers.md#type-and-size)).

### Hosted shared-CPU measurement protocol

After release, a hosted deployment maintainer/operator with cluster access should
carry out this protocol outside the code run. The conservative startup warning
and its evidence limits are recorded in
[ADR-2240](../adr/2240-hosted-worker-default-size.md#conservative-shared-cpu-warning-2026-10-14-2240).

When `workers.maxConcurrentRuns` exceeds 1, the controller logs
`hosted-worker-shared-cpu` once per available size in sorted size order, with
`size`, `configured_run_slots`, `cpu_limit`, and `advisory`. It is silent at
1 or less and is nonblocking. These are available configurations, not actual
fleet sizes or active occupancy, and the warning sets no minimum comfortable CPU
allocation. CPU requests/limits remain `s`: 250m/1 CPU and `m`/`l`: 1/4 CPU.
The warning changes no resources, defaults, run-slot counts, or cross-check
settings. Ephemeral defaults remain `m` and the persistent form preselects `l`.
Deploying it affects controller logs without changing worker templates/resources
or forcing a worker roll. Slot configuration changes retain the hash/drain rules
above. An ephemeral worker's effective API run cap remains 1; its separate checker
lane shares the container's CPU and memory limits.

1. **Match the workload and alternate occupancy.** Use the same commit,
   Node/libuv versions, worker image, `l` preset, command, test concurrency,
   environment, and comparable node and deployment settings. Alternate at least
   three completed uncontended trials and three completed trials with both run
   slots busy. Record sibling workload and occupancy over each entire measurement
   interval, including checker activity. Avoid same-repository serialization;
   where feasible, keep the same pod and configuration while varying occupancy.
   Record any deviations rather than treating unlike trials as matched.
2. **Declare a reproducible cache policy.** Specify warm or cold preparation in
   advance and record preparation, reuse, and sibling cache effects for every
   trial. Report cold and warm results separately. Distinguish Docker image/build
   caches from the per-run Go/npm command caches described under
   [Resource stats and sizing](#resource-stats-and-sizing). Use only operator-owned disposable measurement
   caches; never clear active-run caches.
3. **Collect interval diagnostics and outcomes.** Preserve the existing gate
   header from `scripts/real-procfs-skip-check.sh`: Node/libuv versions,
   available parallelism, effective test concurrency, concurrency source, and
   `cpu.max`, plus its unit-stage duration. Capture `cpu.max` and `cpu.stat`
   before and after each unit stage and the full gate. Report deltas for
   `usage_usec`, `nr_periods`, `nr_throttled`, and `throttled_usec`, with elapsed
   time, stage and full-gate times, failures/timeouts, and stopped or incomplete
   trials. Record sibling CPU use and node contention where accessible, and
   mark unavailable data explicitly. Lifetime totals do not attribute CPU usage
   or throttling to a measurement interval; shared-container deltas still need
   sibling workload context.
4. **Keep the CPU-limit experiment separate.** If the operator can provision it,
   run the outstanding matched 2-CPU/4-CPU hosted comparison with the same
   workload, cache policy, occupancy, and other settings. Comparing `m` with
   `l` is invalid for this purpose: both have a 4-CPU limit. Keep coverage
   unchanged and assess latency and failures together. Local container A/B
   measurements and a focused batch containing only busy trials cannot replace
   the hosted comparisons.
5. **Publish the evidence before considering scaling.** Attach raw measurements,
   ranges, and medians to [#2240](https://github.com/vtmocanu/uzi/issues/2240),
   including stopped/incomplete trials. Only supportive evidence permits a new,
   approved CPU-limit-only scaling design with a bounded formula and maximum,
   admission/LimitRange compatibility, and the existing worker rollout process.
   CPU requests, memory, sidecars, and slot counts are separate decisions.
   Higher limits reserve no capacity and guarantee no CPU per slot. If the
   evidence offers no actionable benefit, the maintainer may close the issue.

As of October 13, three hosted runs were recorded: two verified with both slots
occupied on persistent `l` workers and one with unknown occupancy. Unit stages
took 2668–4533 seconds; 7 of 17 traced calls were deadline-stopped. There was no
matched uncontended baseline, sibling CPU data, or interval counter evidence,
and suite growth under [#2561](https://github.com/vtmocanu/uzi/issues/2561) competes
as an explanation. The historical October 4 comparison is not a current
controlled speedup measurement. Scaling remains unproven; #2240 stays open.

## Cross-check slots

Set `WORKER_CROSS_CHECK_SLOTS` to the number of concurrent plan checkers this
worker can hold, independently of `WORKER_MAX_CONCURRENT_RUNS` and
`WORKER_CHAT_SESSIONS`. The default is 1; accepted values are 0–16. Invalid
worker values fall back to 1. Zero disables lane advertisement and polling;
it does not turn checks into ordinary run-slot work. The worker registers
its slot count even when zero.

A lead can hold its run slot while its read-only opposite-family checker
uses a cross-check slot on the same worker: a Codex checker for a Claude lead
(the worker must support the required Codex harness/model), or a Claude
checker for a Codex lead (the worker must advertise
`cross_check_codex_lead_v1`; a Claude checker on a
[model provider](./providers.md#cross-check-on-a-claude-provider) also needs
`claude_provider_checker_v1`, which the worker advertises with a cross-check
slot). See [Cross-check](./cross-check.md#2-wait-for-the-checked-plan) for
own-worker preference, the 2-minute default fallback grace and mixed-image
rollout behavior. Cordoning permits the worker's own pinned child to finish;
quarantine and maintenance fencing still block claims. Shutdown and draining
include the cross-check pool.

[Code cross-check](./cross-check.md#code-cross-check) uses the same lane, but
its checker is pinned to the lead's own worker, with no fallback to another
worker. A worker advertises `cross_check_code_v1` only with a cross-check lane
above zero and the Codex harness; a lead on a worker without it records
"Code cross-check incomplete: worker unsupported". Deploy the api and its
migrations before such workers.

**Settings → Workers** shows separate capacity, for example `1/1 runs` and
`1/1 cross-checks`. A live checker remains visible even if re-registration
makes its advertised cap zero or unknown. Fleet run-slot totals still describe
the run lane. An ephemeral worker keeps its parent binding when checking that
parent, including through legacy run-slot fallback; an active child blocks
lease entry, teardown and reaping.

**Size the shared memory budget.** The lead and checker share the container's
memory and CPU limits; an OOM can interrupt both. The default of one checker
has unmeasured hosted memory headroom; no pod preset grows with this setting.
The checker uses read-only tools and required Landlock confinement rooted at
its checkout, with explicit private writable directories
([confinement limits](./cross-check.md#3-read-the-evidence-and-decide)).
Those controls do not prove network isolation or eliminate same-uid process
residuals. The worker/runner uid split depends on the startup profile; hosted
workers do not acquire it merely by enabling a checker lane. See
[proc-hardening](./proc-hardening.md).

For hosted workers, use chart `workers.crossCheckSlots` (default 1), relayed
through controller `UZI_WORKER_CROSS_CHECK_SLOTS` to the pod's
`WORKER_CROSS_CHECK_SLOTS`. The controller rejects invalid values outside
0–16. An explicit zero is preserved. Changing slots changes the desired pod
spec hash and triggers the existing roll process; it does not raise memory
limits. See the [operator runbook](../deploy/README.md#cross-check-capacity).

## Multiple workers, removing a worker

Register more than one worker (e.g. `laptop` and `ci-runner-1`); each claims independently from your queue. Since PRD #216 the server itself spreads queued runs across your idle workers as part of the claim: a worker already holding a run defers a fresh queued run to a less-loaded, eligible peer instead of taking a second run while that peer is idle, so two runs queued together against two idle workers land one per worker — without lowering anyone's `WORKER_MAX_CONCURRENT_RUNS`. A resumed run still returns to its prior worker first, within the affinity grace described above. **Settings → Workers → Delete** removes a registration (refused while it holds a non-terminal run); it doesn't stop the container itself.

## Seeing raw run events

The run view shows a terse, readable feed, not raw JSON. To watch the complete raw events a run emits (every tool call, tool result, and status frame), start the worker with `UZI_LOG_LEVEL=debug` and follow its logs:

```sh
UZI_LOG_LEVEL=debug docker compose --profile agent up -d
docker logs -f uzi-agent-1
```

Each run event is logged as a `run event` line with its `kind` and payload. Secrets (your worker token, forge credential, and Anthropic token) are redacted before anything is written. Leave the level at `info` for normal use, where these per-event lines are absent.

See [configuration.md](./configuration.md#worker-container-agent) for every worker environment variable, and [ARCHITECTURE.md](../ARCHITECTURE.md#run-lifecycle) for claim and requeue semantics.
