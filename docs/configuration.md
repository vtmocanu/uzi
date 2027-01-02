---
title: Configuration
order: 20
audience: operator
---

# Configuration

All **deployment** configuration is via environment variables, set in `.env` (copied from `.env.example`) and passed into the `api` container by `docker-compose.yml`. `POSTGRES_*` also configures the `db` service directly. Per-user and admin settings live in the database and are set through the UI, not through environment variables.

| Var | Default | Notes |
|---|---|---|
| `JWT_SECRET` | — (required) | HS256 signing key for session JWTs. The API refuses to start if it is missing, empty, shorter than 16 characters, or a known placeholder (`change-me`, `secret`, `password`, etc. — see `api/internal/config/config.go`). Generate with `openssl rand -hex 64`. |
| `UZI_SECRET_KEY` | — (required) | Base64-encoded 32-byte master key for AES-256-GCM. The API refuses to start if it is missing, not valid base64, not exactly 32 bytes decoded, or a low-entropy placeholder such as an all-zero key (same boot-guard stance as `JWT_SECRET`). Generate with `openssl rand -base64 32`. It is the platform's one shared encryption-at-rest key: it seals every stored secret kind (today the per-user Anthropic token and forge bot PATs; any future kind) before it reaches Postgres, so a DB dump alone never recovers a plaintext secret. Rotating this key invalidates **all** stored secrets across every kind at once, not just one feature's: every affected user has to reconnect or re-paste theirs. There is no re-encrypt path. |
| `POSTGRES_PASSWORD` | — (required) | Password for the bundled Postgres role. Generate with `openssl rand -hex 24`. Compose refuses to start without it. |
| `POSTGRES_USER` | `uzi` | Postgres role name. |
| `POSTGRES_DB` | `uzi` | Postgres database name. |
| `AUTH_TOKEN_TTL` | `168h` (7 days) | Session JWT lifetime and cookie `MaxAge`, as a Go duration. Rolling refresh (see [auth-design.md](auth-design.md)) slides this on every authenticated request past the halfway point, so active users are never logged out mid-session. |
| `FRONTEND_ORIGIN` | `http://127.0.0.1:8080` | User-facing origin. Its scheme decides the cookie `Secure` flag: `https://` makes cookies `Secure`, anything else does not. Use an `https://` origin behind TLS in production. |
| `RATE_LIMIT_MAX` | `10` | Max requests per window, per (route, client IP), for `/api/auth/register` and `/api/auth/login`; the same setting also sizes the per-user budget on credential-surface routes (for example token minting) and on `POST /api/v1/jobs`, which counts against it in addition to the `/api/v1` budget below. |
| `RATE_LIMIT_WINDOW` | `1m` | Fixed window for the rate limiter, as a Go duration. |
| `V1_RATE_LIMIT_MAX` / `V1_RATE_LIMIT_WINDOW` | `120` / `1m` | Dedicated per-user budget across the whole stable `/api/v1` (one budget per user, whichever token kind). Separate from `RATE_LIMIT_MAX`: a product polling job status would trip the 10-per-minute sign-in budget at once. Over it, a 429 with `Retry-After`. See [Jobs](./jobs.md). |
| `OAUTH_RATE_LIMIT_MAX` / `OAUTH_RATE_LIMIT_WINDOW` | `60` / `1m` | Budget of the OAuth token endpoint (`/api/oauth/token`, and `/api/oauth/revoke` when it ships). Applied per client IP on every request, so failed client authentication spends it, and again per client (the product's id) once the client has authenticated, so one product's retry storm cannot starve another's. The per-client budget is one bucket per product shared by all of that product's users, so raise it for a busy multi-user product. Over it, a 429 `temporarily_unavailable` with `Retry-After`. See [Registering an OAuth client](./oauth-clients.md). |
| `TRUSTED_PROXIES` | *(empty)* | CIDRs whose direct connections are trusted to speak for a real client via `X-Forwarded-For`. Only requests whose `RemoteAddr` falls in one of these ranges get their `X-Forwarded-For` honored; everyone else's is ignored. **Empty (the default) never trusts `X-Forwarded-For`, and that is correct for compose** — see [auth-design.md](auth-design.md). Set it **only** if you front uzi with your own reverse proxy, and set it to *that proxy's address*, narrowly: a hand-typed CIDR also covers the `agent` container, which shares the network and runs untrusted code by design. |
| `DATABASE_URL` | set by compose | pgx connection string, built from `POSTGRES_*` and the `db` service name. Not meant to be set directly when using compose. |
| `DB_MAX_CONNS` | `20` | Maximum pgx pool connections per api replica. Precedence: a valid `DB_MAX_CONNS`; else a `pool_max_conns` in `DATABASE_URL` (URL query or keyword/value form, or a pg service file it references); else `20`. Independent of CPU count: it replaces pgx's `max(4, NumCPU)` default. Budget api replicas × `DB_MAX_CONNS` against Postgres `max_connections` (100 by default, for example under the cnpg mode). See [Database connection memory and sizing](#database-connection-memory-and-sizing-issue-4591) for the per-connection memory side. A few background jobs hold a dedicated PostgreSQL session that is detached from the pool, so it is not counted against this limit; see [Sessions outside the pool](#sessions-outside-the-pool-db_max_conns) before sizing `max_connections`. Must be a positive 32-bit integer; zero, a negative number, trailing junk or overflow logs one boot warning naming the key and falls through to the `DATABASE_URL` value, then `20`. An invalid `pool_max_conns` inside `DATABASE_URL` still fails boot. The effective size and its source (`env`, `dsn` or `default`) are logged once at boot (`db pool sized`). Warm idle connections (`DB_MIN_IDLE_CONNS`, default `2`) count within this limit. |
| `DB_MIN_IDLE_CONNS` | `2` | Idle connections the api's pgx pool tries to keep warm per api replica. Precedence: a valid `DB_MIN_IDLE_CONNS`; else a `pool_min_idle_conns` in `DATABASE_URL` (URL query or keyword/value form); else `2`. `0` disables the floor, and an explicit `pool_min_idle_conns=0` in `DATABASE_URL` wins over the default. This is a warm baseline pgx replenishes, not a guaranteed minimum: the pool can briefly sit below it. Must be a non-negative 32-bit integer; an invalid value logs one boot warning naming the key and falls through to the `DATABASE_URL` value, then `2`. A malformed or negative `pool_min_idle_conns` inside `DATABASE_URL` refuses boot (before migrations run) and also fails `/server setup`. A value above the effective pool size is clamped to it with a warning. The boot line `db pool sized` reports `min_idle_conns`, `min_idle_conns_source` (`env`, `dsn` or `default`) and `min_idle_conns_clamped`. Warm idle connections count within api replicas × `DB_MAX_CONNS` toward Postgres `max_connections` and per-backend memory; see [Database connection memory and sizing](#database-connection-memory-and-sizing-issue-4591). |
| `JWT_SECRET_FILE` | — (optional) | Path to a file that holds `JWT_SECRET`, for a mounted Docker or Kubernetes secret. Set this or `JWT_SECRET`, never both: the API refuses to start when both are set. The API removes one trailing newline from the file and applies the same checks as to `JWT_SECRET`. A missing or unreadable file stops the start. |
| `UZI_SECRET_KEY_FILE` | — (optional) | Path to a file that holds `UZI_SECRET_KEY` (the base64 key). Same rules as `JWT_SECRET_FILE`: one of the two forms only, one trailing newline removed, the same boot checks as `UZI_SECRET_KEY`. |
| `DATABASE_URL_FILE` | — (optional) | Path to a file that holds the complete `DATABASE_URL` connection string, not the password alone. Same rules as `JWT_SECRET_FILE`: one of the two forms only, one trailing newline removed. |
| `API_ADDR` | `:8080` | Address the `api` binary listens on inside its container. Set by compose; no need to change it. |
| `API_TLS_CERT` | unset (no TLS listener) | Path to a PEM certificate. Set together with `API_TLS_KEY` to make the `api` serve a **second, TLS** listener alongside the plain one. Unset on compose, where nothing needs it. See [the TLS listener](#the-optional-tls-listener) below. |
| `API_TLS_KEY` | unset (no TLS listener) | Path to the matching PEM private key. Setting exactly one of the pair refuses to boot: a cert without a key cannot serve TLS, and treating that as "TLS off" would silently hand you a plaintext hop you believed was encrypted. |
| `API_TLS_ADDR` | `:8443` | Address of the TLS listener. Ignored unless the cert/key pair is set. Must differ from `API_ADDR`. |

Invalid values for `AUTH_TOKEN_TTL`, `RATE_LIMIT_MAX`, `RATE_LIMIT_WINDOW`, `V1_RATE_LIMIT_MAX`, `V1_RATE_LIMIT_WINDOW`, `OAUTH_RATE_LIMIT_MAX`, `OAUTH_RATE_LIMIT_WINDOW`, `DB_MAX_CONNS`, `DB_MIN_IDLE_CONNS` or an unparseable `TRUSTED_PROXIES` entry fall back to their defaults rather than failing boot (the last three are logged as warnings; `DB_MAX_CONNS` falls back to the `DATABASE_URL` `pool_max_conns`, then `20`; `DB_MIN_IDLE_CONNS` falls back to the `DATABASE_URL` `pool_min_idle_conns`, then `2`); only a bad `JWT_SECRET`, a bad `UZI_SECRET_KEY`, a missing `DATABASE_URL`, an invalid `pool_max_conns` inside `DATABASE_URL`, a malformed or negative `pool_min_idle_conns` inside `DATABASE_URL`, or a broken `API_TLS_CERT`/`API_TLS_KEY` pair refuses to start.

### The optional TLS listener

The `api` normally serves one plain HTTP port, reached only by the `web` reverse proxy on the same private network. That is all a compose stack needs, and leaving `API_TLS_CERT`/`API_TLS_KEY` unset keeps it exactly that.

On Kubernetes there is a second kind of client: **hosted workers and the worker controller dial the `api` directly**, with no nginx in the path. A claim response on that hop carries the run owner's *decrypted* forge PAT and Anthropic token, and on a shared cluster the pod network is not private. Setting the pair adds a TLS listener for those clients:

- It is **additive**. The plain listener stays, because that is what `web`'s nginx and the kubelet probes speak to.
- The two are **separate ports on purpose**: it is what lets a NetworkPolicy admit the worker namespace to the TLS port and to nothing else, while the plain port stays reachable only from the `web` pods.
- **The TLS port serves a smaller surface**, not the same one. Only `/api/worker/*` and `/api/controller/*` are mounted there — the exact set the agent and the controller dial. `/api/auth/*`, `/api/admin/*` and the rest are not reachable from a hosted worker at all. This is deliberate: a hosted worker runs an agent against a user's cloned repo, so it is a semi-hostile position by design, and "unreachable" is a better resting place than "reachable but defended".
- **No `X-Forwarded-For` is trusted on the TLS port, because the header is removed before routing.** This one needs care, and the enforcement is the point rather than the intent: `TRUSTED_PROXIES` is matched on the *peer IP alone* — it knows nothing about listeners or routes. On a cluster it is typically the whole pod CIDR (pod IPs are dynamic, so no narrower value is maintainable), which means **hosted worker pods fall inside it and are trusted proxies by construction**. Stripping the header at this listener is what makes "the `api` sees a worker's real peer address" true; narrowing the CIDR cannot, and a future pod-CIDR change would silently invalidate it. The listener exists for clients that dial the `api` *directly*, so they are never proxied and an `X-Forwarded-For` on this hop could only be forgery. **If you ever front this port with a real reverse proxy, that strip is the thing to revisit.**
- The values are **paths, not material**. The `api` re-reads them when they change, so a cert-manager renewal is picked up without a restart. A malformed pair fails at boot rather than at the first handshake.

Clients verify the certificate against the issuing CA (`UZI_API_CA_FILE` on the controller). There is no "skip verification" switch anywhere in this path, by design: an unverified peer is the exact attack the encryption exists to prevent, so TLS-without-verification would be worse than the plain HTTP it replaced — it would look solved.

On Kubernetes the Helm chart wires all of this from `api.tls.*` (certificate included); see [deploy/README.md](../deploy/README.md).

There is no CORS configuration to make, by design: nginx serves the SPA and proxies `/api/*` to the API on the same origin (see [ARCHITECTURE.md](../ARCHITECTURE.md)), so the browser never makes a cross-origin request.

## Hosted k8s workers (PRD #58)

k8s-only: nothing here applies to compose. Configure these variables through the Helm chart; optional variables left unset use the code defaults below. See [Hosted workers](hosted-workers.md) for the user-facing feature, [Admin settings](admin-settings.md#hosted-worker-quota) for the per-user quota, and [deploy/README.md](../deploy/README.md#hosted-workers-prd-58) for the operator rollout runbook (turning it on, rotating the controller token, and the residuals that are only proven on a real cluster).

### `api`

| Var | Default | Notes |
|---|---|---|
| `WORKER_HOSTING_ENABLED` | `false` | The feature gate. `true` requires `WORKER_HOSTING_CONTROLLER_TOKEN_SHA256` to also be set, or the api refuses to boot — enabling hosting with no way to authenticate a controller would be a silent no-op, and this is a security control rather than a tuning knob, so a malformed value also refuses to start. |
| `WORKER_HOSTING_CONTROLLER_TOKEN_SHA256` | — | The sha256 (hex) of the controller's bearer credential, generated once with `openssl rand -base64 32` and hashed. Setting this while `WORKER_HOSTING_ENABLED` is `false` also refuses to boot — a hash with nothing to gate it is a stray credential the api would silently ignore. |
| `WORKER_HOSTING_PENDING_TOKEN_TTL` | `1h` | How long a hosted worker's join token may sit sealed in Postgres, undelivered, before the expiry sweep destroys it. Read regardless of `WORKER_HOSTING_ENABLED`, so a stack that provisioned workers and then turned hosting off doesn't strand ciphertext. `0` disables the sweep — an undelivered token then stays sealed under `UZI_SECRET_KEY` indefinitely; see [vault-threat-model.md](vault-threat-model.md#hosted-worker-join-tokens-prd-58). |
| `UZI_EPHEMERAL_DEFAULT_SIZE` | unset (admin setting `ephemeral_default_size`, default `m`) | Size preset for new ephemeral hosted workers (`s`, `m`, `l`, or `l-highmem`). This is an [admin setting](admin-settings.md#ephemeral-workers) on Admin → Workers; when this variable is set to a non-blank value it wins and locks the field ("Set by environment"). Invalid values fall back to `m` with a boot warning outside the chart. To pin it from the chart, set `workers.ephemeralDefaultSize` (unset by default; invalid values fail rendering), and setting this key in `api.config` or `api.secretEnv` also fails rendering (move it to `workers.ephemeralDefaultSize`). Existing workers keep their stored size. The persistent provision form preselects the admin setting `hosted_default_size` (default `l`), while its API requires an explicit size. The admin settings may name any existing size, shipped or admin-added, but this variable (and the chart value) accepts shipped names only, as it is validated at boot before the size table exists; admins can [edit, add and remove sizes](hosted-workers.md#editing-sizes-admins). |
| `UZI_EPHEMERAL_MAX_PER_USER` | unset (admin setting `ephemeral_max_per_user`, default `2`) | Per-user cap on concurrent ephemeral workers. An admin setting on Admin → Workers; a non-blank value here wins and locks the field. Read leniently: a non-numeric value or `0` becomes `2` (a leading number is kept, so `3abc` reads as `3`), and a value above `20` is honoured. To stop ephemeral provisioning use the admin setting `0` (with this variable unset) or the ephemeral workers switch. See [Ephemeral workers](admin-settings.md#ephemeral-workers). |
| `UZI_EPHEMERAL_LEASE` | unset (admin setting `ephemeral_lease`, default `2h`) | How long an idle ephemeral worker lingers after its run completes. An admin setting on Admin → Workers; a non-blank value here wins and locks the field. A Go duration from `0` to `2h` (`0` = no lease); anything else refuses to boot the api. On the chart set `workers.ephemeralLease` (unset by default; an explicit `0` renders), and setting this key in `api.config` or `api.secretEnv` fails rendering. See [Ephemeral workers](admin-settings.md#ephemeral-workers). |
| `UZI_WORKER_SIZE_TIERS` | unset | Comma list of the enabled worker tiers (`restricted`, `docker`, `isolated`), chart-rendered. The admin worker-size editor validates against the ceilings and quota of these tiers only; an unknown tier name refuses to boot. Unset, every tier's ceilings count and the quota advisory reads "unavailable". Operators normally do not set this and the variables below by hand: the chart renders them from the same values that feed the worker namespace LimitRanges and ResourceQuotas. |
| `UZI_WORKER_SIZE_CEILING_{RESTRICTED,DOCKER,ISOLATED}_{CPU_MILLICORES,MEMORY_MIB}` | unset | Per-tier CPU (millicores) and memory (MiB) ceilings for the [size editor](hosted-workers.md#editing-sizes-admins), from the LimitRange `max` values (`workers.limitRange.max.*`, `workers.docker.limitRange.max.*`, `workers.isolatedLane.limitRange.max.*`). A size's limit above the smallest enabled-tier ceiling is refused. Strict: a set value that is not a positive base-10 integer refuses to boot. |
| `UZI_WORKER_SIZE_CEILING_{RESTRICTED,DOCKER}_PVC_GIB` | unset | Per-tier disk ceiling in GiB (`workers.limitRange.maxPVCStorage`, `workers.docker.limitRange.maxPVCStorage`); the isolated tier has none. Data disk is checked against the smaller of the two, DinD disk against the docker tier. Same strict parsing as above. |
| `UZI_WORKER_DIND_DATA_SIZE_OVERRIDDEN` | `false` | Any on-value the api accepts (`1`, `true`, ...); the chart renders `"1"`, and only when `workers.docker.enabled` and `workers.docker.dindDataSize` is set. The editor then does not check the DinD disk against the docker tier's `maxPVCStorage`. |
| `UZI_WORKER_SIZE_QUOTA_{RESTRICTED,DOCKER,ISOLATED}_{REQUESTS_CPU_MILLICORES,REQUESTS_MEMORY_MIB,DEPLOYMENTS}` | unset | Per-tier ResourceQuota values, used only for an advisory warning in the size editor; they never refuse a save. `0` is accepted and reported as "no worker can be admitted". A malformed or negative value logs a warning and the advisory reads "unavailable" for that tier (never unlimited, never fits). The docker tier compares only the worker container's requests, not its DinD sidecars', so it always also reads "unavailable" (incomplete) there. |

### `controller`

A new component, one per deployment, the only thing in uzi holding a kube-API credential:

| Var | Default | Notes |
|---|---|---|
| `UZI_API_URL` | — (required) | The api's base URL, as the controller itself dials it (the release namespace's short Service name is fine here). |
| `UZI_CONTROLLER_TOKEN_FILE` | — (required) | Path to the controller's own bearer credential, file-mounted like the worker's join token and for the same reason: an env-borne secret is readable via `/proc/<pid>/environ`. |
| `UZI_API_CA_FILE` | — (optional) | PEM bundle to verify the api's TLS certificate against, pinned exclusively (not additive to the system roots). Required in practice whenever `UZI_API_URL` is `https://`. |
| `UZI_WORKER_EXTRA_CA_FILE` | — (optional) | PEM bundle hosted workers trust on top of the api's CA, for private-CA hosts the worker and the Claude Code CLI call over HTTPS (an Anthropic-compatible LLM gateway, a self-hosted forge's API). Appended after the api CA in each worker's Secret. Requires `UZI_API_CA_FILE`; at most 512 KiB; a file holding no certificate refuses to boot. Workers verify the api with the same bundle, so it is also trusted for the worker-to-api connection, not only outbound hosts. It does not change git's or the toolchain's OpenSSL trust. Under the uid split the CLI cannot read it; without it, setting this adds `UZI_CLI_CA_FILE` to the worker pod template, which can roll workers (a roll does not rewrite an existing worker's Secret). Read at boot and written when a worker is created, so a change needs a controller restart and reaches new workers only; existing Secrets keep their original bundle until the worker is reprovisioned, and a bundle change (A to B) leaves existing workers on A. `UZI_CODEX_CA_FILE` is rendered only for a non-isolated worker whose own Secret the controller has confirmed holds the `codex-extra-ca.crt` key (recorded as a `uzi.dev/codex-extra-ca: "written"` annotation on the worker's /data PVC), so enabling this never rolls a uid-split worker whose Secret lacks the key; a Codex provider behind a private CA on such a worker fails TLS rather than crashing it. Removing it withdraws `UZI_CODEX_CA_FILE` (and, without the uid split, `UZI_CLI_CA_FILE`); existing Secrets and `NODE_EXTRA_CA_CERTS` keep the original bundle. A new worker's first Deployment is created one reconcile tick after its Secret when the Codex key is written. A worker whose /data claim already exists when its Secret is first written (for example its join token arrived late) gets a live claim stamped by a confirmed patch right after the confirmed Secret write; a claim already being deleted instead passes the evidence to its replacement, which is created stamped; an existing Deployment gains `UZI_CODEX_CA_FILE` only through the ordinary roll. A rejected stamp patch, or a controller restart between the Secret write and the stamp, leaves that worker without the Codex CA. A patch the apiserver committed but whose response was lost or malformed is picked up from the next observation, and the env then follows. Disk-pressure recycling and its cooldown consider only the worker's own-namespace /data claim. Upgrade: no worker has recorded evidence yet, so a worker whose deployed template already carries `UZI_CODEX_CA_FILE` (earlier controllers added it whenever this was set) now drifts and, once the ordinary roll admits it, rolls without it; those created with the extra CA lose the Codex CA until reprovisioned. A worker still on its pre-CA template does not drift on this account. A controller restart between a new worker's Secret create and its /data claim create also leaves it without the Codex CA. A controller restart during a /data recycle that keeps the Deployment at zero replicas does not lose it: the controller records the evidence on the Deployment (`uzi.dev/codex-extra-ca: written`) before deleting the /data claim (and clears it if the claim being deleted is unstamped), and the stamped replacement claim lets the worker resume. A recycle that deletes the Deployment keeps only in-process evidence: a restart mid-recycle recreates the worker (when its recreation is admitted) without `UZI_CODEX_CA_FILE`, so a private-CA Codex provider fails TLS rather than crashing it. A Secret recreated by hand is not tracked. Chart: `workers.extraCA`. |
| `UZI_WORKER_NAMESPACE` | — (required) | The dedicated namespace hosted workers render into — empty of everything else by design (see [ARCHITECTURE.md](../ARCHITECTURE.md#worker-controller-k8s-only)). |
| `UZI_WORKER_DEPLOYMENT_LABELS` / `UZI_WORKER_DEPLOYMENT_ANNOTATIONS` | — (optional) | JSON objects of extra labels / annotations on every worker Deployment's own metadata (not the pod template, so no roll). For admission policies that key on workload metadata. A label the controller stamps (`app.kubernetes.io/name`, `component`, `managed-by`) and any `uzi.dev/` key are refused at boot. Every update the controller sends to a worker Deployment carries them, so an existing worker picks them up at its next update. Chart: `workloadLabels` / `workloadAnnotations`. |
| `UZI_WORKER_SERVICE_ACCOUNT` | — (required) | The workers' own zero-permission ServiceAccount (no token automount). |
| `UZI_WORKER_IMAGE_REPO` | — (required) | Registry prefix the per-template agent images live under; the controller appends `/agent-<template>:<tag>`. |
| `UZI_WORKER_IMAGE_TAG` | — (required) | The release tag to run. The chart renders the same `workers.image.tag` value into the api as `HOSTED_WORKER_VERSION` (when `workers.enabled`), which the upgrade badge compares hosted workers' reported version against; the tag is pinned independently of `appVersion` (see [ADR-422](../adr/0422-decouple-worker-version.md)). Changing it rolls every hosted worker onto the new release once each holds no non-terminal run. |
| `UZI_WORKER_API_URL` | — (required) | The FQDN a **worker** dials — necessarily the full cluster-DNS name, since a short Service name doesn't resolve cross-namespace. Deliberately separate from `UZI_API_URL` above. |
| `UZI_WORKER_STORAGE_CLASS` | *(cluster default)* | StorageClass for a hosted worker's PVCs. |
| `UZI_WORKER_MAX_CPU` / `UZI_WORKER_MAX_MEMORY` | chart: LimitRange `max` (default `4` / `32Gi`) | The controller's own copy of the restricted tier's ceilings. It refuses to render a worker whose size exceeds them (the worker shows provisioning or upgrade failed and [Admin health](admin-health.md) reports it) instead of letting admission reject it. `UZI_WORKER_DOCKER_MAX_CPU` / `_MEMORY` and `UZI_WORKER_ISOLATED_MAX_CPU` / `_MEMORY` do the same for the Docker and isolated tiers; the chart omits a tier's pair when that tier's LimitRange is off. Values are Kubernetes quantities. See [Editing sizes](hosted-workers.md#editing-sizes-admins). |
| `UZI_WORKER_CROSS_CHECK_SLOTS` | `1` | Hosted cross-check capacity, relayed through `RenderConfig` as pod `WORKER_CROSS_CHECK_SLOTS`. Chart: `workers.crossCheckSlots` (default 1). Strict integer range 0–16; invalid values refuse controller startup. Zero disables the lane and is preserved as a quoted env value. Changes roll workers through the spec hash without increasing preset memory. See [worker setup](./worker-setup.md#cross-check-slots). |
| `UZI_WORKER_RUN_CACHE_CAP_MAX_BYTES` | unset | Per-deployment value of the worker's absolute per-run cache ceiling. Relayed verbatim (no trim, parse or boot error) as pod `UZI_RUN_CACHE_CAP_MAX_BYTES`, and only when nonempty. Chart: `workers.runCacheCapMaxBytes` (a string; empty by default). The worker's lenient parser handles the value (`off` disables the ceiling; an invalid value gives its 15 GiB default). See [Worker disk safety](#worker-disk-safety-prd-1809) and [Per-run cache cap](../deploy/README.md#per-run-cache-cap). |
| `UZI_WORKER_RUN_CACHE_CAP_FRACTION` | unset | Per-deployment value of the worker's per-run cache cap fraction. Relayed verbatim (no parse) as pod `UZI_RUN_CACHE_CAP_FRACTION`, and only when nonempty. Chart: `workers.runCacheCapFraction` (a string; empty by default). An invalid value reaches the worker, which falls back to its default (0.5). Setting or changing either key rolls the hosted fleet once through the spec hash; empty values leave the pod spec unchanged. |
| `UZI_WORKER_UID_SPLIT` | `false` | Opt in to the worker/runner/runner-cmd uid-split profile Codex needs ([PRD #1493](../prds/done/1493-codex-k8s-uid-split-profile.md)). On, the `worker` and `seed-nix` containers start as root with a fixed capability set so the image's existing entrypoint establishes the three-identity split and then drops to `worker`; off, the pod renders byte-identical to today's single-uid start. Trades a bounded root startup window (the same posture compose has shipped since PRD #51) for OS-level containment of the Codex credential, the forge PAT and the join token from model-authorized commands — and it moves the kube-native worker namespace's PodSecurity `enforce` tier from `restricted` to `baseline` while it is on (`audit`/`warn` stay `restricted`). See [ARCHITECTURE.md](../ARCHITECTURE.md#worker-controller-k8s-only). |
| `UZI_CODEX_COMMAND_SANDBOX` | `off` | Whether a Codex command runs under Landlock filesystem confinement. `off` (the default) never applies Landlock: commands run unconfined, relying on the uid split alone for containment. `required` makes Landlock mandatory and fails a Codex command closed on a kernel without it; `best-effort` applies Landlock wherever the kernel has it and runs the command unconfined on a kernel without it. No mode relaxes the uid split. Has no effect unless `UZI_WORKER_UID_SPLIT` is also on. Chart value: `workers.codex.commandSandbox` (quote `"off"`: a bare `off` is YAML `false` and the chart rejects it). A worker image older than the `off` mode keeps its own `required` default until the fleet rolls onto a newer image. |
| `UZI_CODEX_COMMAND_CACHE_RUN_BYTES` | `4294967296` (4 GiB) | Per-run byte budget for a running Codex run's command cache (issue #3675). After a cached command finishes, the worker measures the run's current cache generation in the background (at most one measurement per generation every 30 s, one helper at a time worker-wide); a measurement at or above this budget, or one that cannot complete, rotates the run to a fresh cache generation, and the old one is removed once it is proven drained. A command is never refused for cache size. Plain decimal bytes; unset or empty uses the default, `0` disables live measurement and rotation, and anything else (a sign, a unit suffix, hex, a leading zero, or a value above 9007199254740991) refuses worker start and is a controller boot error. Best-effort with no hard size bound: measurement lags several admissions, overlapping commands keep writing the old generation until they finish, and a measurement can undercount because entries that vanish mid-walk are skipped. The default is a candidate, not a validated fleet default. Chart value: `workers.codex.commandCacheRunBytes` (default empty, forwarded only when non-empty; an unquoted integer including `0` works, a bool, negative or fractional value fails the render). Setting or changing it changes the worker pod spec and rolls the hosted fleet once; a default install's pod is unchanged. On compose, the agent service has no `env_file` and does not pass this variable through: add it to the agent service's `environment` with a compose override. A worker image older than this change ignores it. The per-run cache, and so rotation, exists only on uid-split workers (on k8s `UZI_WORKER_UID_SPLIT` on; compose workers are uid-split by default); an invalid value still refuses worker start regardless. |
| `UZI_WORKER_EPOCH_SCRATCH_DELETION` | unset (off); chart `"true"` | Controller startup knob: unset, empty or exact `false` is off; only exact `true` is on; other values refuse boot. Chart `workers.epochReclaim.scratchDeletion` defaults to boolean `true`, rejects non-booleans and quotes the controller env as `"true"` or `"false"`, preserving explicit false. Enabled renders worker literal `UZI_EPOCH_SCRATCH_DELETION=1` only when `withDinD(w)` and not ephemeral; otherwise the env is omitted. This supplies no attestation: `workers.docker.podEpochReclaim.runtime` stays empty by default and undeclared/unattested passes keep scratch. Attempt deletion remains independently selector-gated, default off. |
| `UZI_WORKER_RETIRE_SCRATCH_OUTCOMES` | unset (on); chart `true` | Controller knob for the `.retire-*` retirement scratch outcome records (issue #4143): empty or exact `true` is on; exact `false` is off; other values are a boot error. Chart `workers.epochReclaim.retireScratchOutcomes` is a strict boolean (default `true`); `false` makes the controller render worker `UZI_RETIRE_SCRATCH_OUTCOMES=0` on every worker (Docker or not). Default renders are unchanged, so upgrading does not roll workers; disabling rolls the worker template and takes effect at the next worker startup. The records report what the reclaim switch below did and kept; they delete nothing themselves. See [Disk-full residual](./worker-docker.md#disk-full-residual-on-the-data-volume). |
| `UZI_WORKER_RETIRE_SCRATCH_RECLAIM` | unset (on); chart `true` | Controller knob for the verified-epoch retire-scratch phase for bound `.retire-*` parents (issue #4263; it deletes no bound parent on a uid-split pod, because a split retire never writes `settled`): empty or exact `true` is on; exact `false` is off; other values are a boot error. Chart `workers.epochReclaim.retireScratchReclaim` is a strict boolean (default `true`); `false` makes the controller render worker `UZI_RETIRE_SCRATCH_RECLAIM=0` on every worker (Docker or not). Default renders are unchanged, so upgrading does not roll workers; disabling rolls the worker template and takes effect at the next worker startup. A rendered `0` is a no-op on worker images that predate the feature. Off stops the pass from reading or unsetting bindings; binding writes continue. See [Disk-full residual](./worker-docker.md#disk-full-residual-on-the-data-volume). |
| `UZI_EPOCH_SCRATCH_DELETION` | unset (off) | Worker startup knob, read once before `createPodEpoch`: unset, empty or `0` is off; only `1` is on, requiring `UZI_EPOCH_LOCK=1` and `dockerSidecarExpected` (`DOCKER_HOST` or `UZI_DIND_SOCKET`). Invalid values or missing prerequisites refuse boot. Epoch startup logs boolean `scratch_requested` alongside `deletion_requested` in `pod_epoch_reclaim_activation`; requested is not deleted. Older workers ignore this env. Disabling needs safe replacement and readback, not just a values render; see [startup disable and observation](./run-recovery.md#runner-tmpdir-scratch-reclaim-startup-disable-and-observation). |
| `UZI_RETIRE_SCRATCH_OUTCOMES` | unset (on) | Worker startup knob for the `.retire-*` retirement scratch outcome records (issue #4143): unset, empty or `1` is on; `0` is off and restores the count-only inspector exactly; any other value refuses startup. Normally set by the controller from `UZI_WORKER_RETIRE_SCRATCH_OUTCOMES`. |
| `UZI_RETIRE_SCRATCH_RECLAIM` | unset (on) | Worker startup knob for the verified-epoch retire-scratch phase for bound `.retire-*` parents (issue #4263; it deletes no bound parent on a uid-split pod): unset, empty or `1` is on; `0` is off; any other value refuses startup. It permits the pass's retire-scratch phase and proves nothing; every per-parent check still applies. Normally set by the controller from `UZI_WORKER_RETIRE_SCRATCH_RECLAIM`. |
| `UZI_WORKER_DIND_BUILDER_PRUNE_ENABLED` | unset (on); chart `true` | Controller knob for the pressure-only builder-cache prune leg (issue #4291): unset or blank is on; the value is trimmed and parsed as a Go boolean (`true`/`false`, `1`/`0`, `t`/`f`, `TRUE`/`FALSE` and the like), and anything else is a boot error. Chart `workers.dindBuilderPruneEnabled` is a strict boolean (default `true`; a non-boolean fails the render). The controller renders worker `UZI_DIND_BUILDER_PRUNE_ENABLED` on Docker workers only, always explicit, as `"true"` iff enabled and the worker is not ephemeral. The leg also needs the master `UZI_DIND_PRUNE_ENABLED` (rendered from `workers.diskRecycleEnabled`); `diskRecycleEnabled: false` disables it too. Adding the env changes every Docker worker's pod spec, so a controller upgrade rolls Docker workers once through the normal drift roll, which waits for idle unless the global `workers.forceRoll` is set. See [Pressure-only builder-cache prune](./worker-docker.md#pressure-only-builder-cache-prune). |
| `UZI_DIND_BUILDER_PRUNE_ENABLED` | unset (on) | Worker switch for the builder-cache prune leg (issue #4291): unset is on, exact `true` is on, and any other value is off. It is ANDed with `UZI_DIND_PRUNE_ENABLED` and the Docker wiring. Normally set by the controller from `UZI_WORKER_DIND_BUILDER_PRUNE_ENABLED`. Under two consecutive fresh samples at or above 85% of bytes or inodes it runs `docker builder prune -f --filter type=regular --filter until=24h --max-used-space 4GiB` on busy or custody-held workers without touching the claim gate; below 4 GiB of total cache it frees nothing. |
| `UZI_WORKER_EPOCH_RECLAIM_DELETION_CANARY_ID` | `""` (off) | The one-worker pod-epoch deletion canary ([PRD #3431](../prds/3431-pod-epoch-reclaim.md)). Chart: `workers.epochReclaim.deletionCanaryWorkerId` (default `""`, off everywhere). Empty or exactly one canonical lowercase UUID; a list, wildcard, uppercase or padded value refuses controller startup and chart rendering; a non-string value is refused only by chart rendering, since the controller always reads a string. The controller renders `UZI_EPOCH_RECLAIM_DELETION=1` into the pod template only when the ID equals the worker's ID and that worker is a Docker, non-isolated, non-ephemeral worker; every other template and spec hash is unchanged, so only the selected worker rolls. The selector itself forces no roll and tears down no PVC: normally the roll goes through the existing pacing, idle and custody guards, and a busy worker can defer it indefinitely. The global `workers.forceRoll` override bypasses pacing and busy deferral and can interrupt a run; the layout-migration custody guard still applies. An ID absent from the fleet logs `epoch-reclaim-deletion-canary-absent worker=<id>`, an ineligible one `epoch-reclaim-deletion-canary-ineligible worker=<id>`; no substitute is picked. Clearing it takes effect only at that worker's next replacement/startup: it does not stop a pass already running and cannot restore deleted bytes. Never move it to another UUID until the prior enabled incarnation is proven gone or off. The worker image pin is independent and unchanged by this value. See the [one-worker deletion canary checklist](./run-recovery.md#one-worker-deletion-canary-checklist). |
| `CONTROLLER_POLL_INTERVAL` | `10s` | How often the controller fetches desired state and reconciles the fleet. The controller is stateless, so a restart loses nothing between polls. |
| `CONTROLLER_HTTP_TIMEOUT` | `15s` | Per-call timeout on every request to the api. |

**Checking for Landlock before setting `UZI_CODEX_COMMAND_SANDBOX` to `required` or `best-effort`.** From a node the workers actually schedule to, check whether the node kernel provides Landlock: `grep -q '^CONFIG_SECURITY_LANDLOCK=y' /boot/config-$(uname -r)` (exit `0` means it is built in — anchor the match, or the disabled line `# CONFIG_SECURITY_LANDLOCK is not set` matches too and reports a false positive), or, more authoritatively, read the running kernel's active LSM list (`cat /sys/kernel/security/lsm`) and confirm `landlock` is present (a built-in Landlock must also be in the active LSM list to work). Many enterprise and vendor kernels omit it.

**Flipping either knob rolls the whole worker fleet** — both change the rendered pod spec (its hash moves), the same as any other pod-template change, so plan the flip for a quiet window: capacity drops to zero for the workers being replaced.

**How `no Codex-capable worker is online` reads once one of these is off (or fails).** A worker advertises the `codex_harness_v1` capability — the one that lets it claim *any* Codex-indicating run — only when its installer receipt is intact, the uid split is active, and the sandbox mode is `off`, Landlock is available, or the mode is `best-effort` on a kernel that reports Landlock unavailable. A worker missing any of those never advertises it, so a Codex run simply stays queued with the api's existing reason, `no Codex-capable worker is online`, instead of being claimed and then failing at launch. Because `codex_harness_v1` gates every Codex-indicating run, this includes tool-less **Codex advice** (the judge and review-advice lane), not just a full implementing run: on a fleet with the uid split off, or on with Landlock unavailable under `required`, Codex advice queues right alongside ordinary Codex runs.

**A second, narrower queued reason: `no worker supporting custom Codex models is online`.** This one is independent of the knobs above and fires only when a run's effective Codex model is a custom worker-root ID rather than a curated one ([PRD #1551](../prds/done/1551-per-harness-worker-model-defaults.md)). It needs a worker advertising the additional `codex_custom_model_v1` capability, which only ships with a newer worker image; an old `codex_harness_v1`-only worker cannot claim the run and never silently substitutes `gpt-6-astra`. See [Hosted workers](hosted-workers.md#my-codex-run-says-no-worker-supporting-custom-codex-models-is-online).

### Docker-tier network MTU (rootful Kubernetes workers)

For Kubernetes Docker-tier workers with `workers.docker.rootless: false`, successful DinD startup discovery validates the MTUs of all visible non-loopback interfaces under `/sys/class/net` as canonical decimal integers from 1 through 65535, then selects `min(1500, discovered minimum)`. This avoids assuming an interface named `eth0` and can only lower Docker's default of 1500: discovered minima of 9000, 1500 and 1400 yield 1500, 1500 and 1400 respectively. The same capped value sets `--mtu` for Docker's default bridge and the default MTU for newly created user-defined bridge networks, addressing MTU-mismatch HTTPS and build stalls when discovery succeeds. There is no MTU override in the chart, controller configuration or API.

Discovery skips regular sysfs control files such as `bonding_masters` and checks interface directories and symlinks, including dot-prefixed names, except `lo`. Any discovery failure prints `dind MTU warning: <reason>; starting dockerd with unchanged MTU defaults` to stderr in the `dind` sidecar logs, then starts `dockerd` with the existing listener arguments plus `--dns-search=. --dns-opt=ndots:0`, but no MTU or configuration-file flags. This includes an absent or unreadable interface directory, missing or unreadable interface MTUs, no visible non-loopback interface, and empty, multiline, malformed, noncanonical, zero or oversized values. A valid reading alongside an invalid one also takes this fallback; no partial or invented MTU is applied. The fallback preserves daemon availability, but the original MTU-mismatch hang can still occur on that pod.

Only successful discovery generates the private daemon JSON for new bridge-network defaults, because Docker 29 does not support `--default-network-opts` as a CLI flag. Configuration creation or write failures also fail closed: they prevent daemon startup with a `dind MTU:` diagnostic and exit status 1. The daemon still binds to loopback with `--host=tcp://127.0.0.1:2375 --tls=false`.

Deploy the updated controller renderer and recreate worker pods to acquire the new startup command. MTU selection runs at sidecar startup, with no live adjustment afterward. Existing user-defined networks are not rewritten: recreate networks you own to acquire the new defaults. Explicit per-network Docker MTU options override the default; operators must keep those values at or below the pod MTU. This does not repair arbitrary Docker networks.

**Rootless remains the default and is outside the MTU fix only; the DNS defaults below cover it.** Its inherited image entrypoint is preserved and uses an independent RootlessKit networking path (the pinned image defaults to slirp4netns with MTU 1500). This change adds no supported rootless MTU setting. A manual check ([#3047](https://github.com/vtmocanu/uzi/issues/3047)) did not reproduce the stall in the rootless posture: with pod MTU 1400 on a Kubernetes overlay network, the pinned rootless image (slirp4netns, MTU 1500) completed HTTPS downloads on the default and a user-defined bridge, plus a BuildKit `apk add`, while a rootful control on the same node stalled. The result is consistent with slirp4netns terminating container TCP in user space; the packet-level explanation was not verified. That result covers only that image, driver, pod MTU and overlay; another RootlessKit network driver or image default is unverified.

**Live validation after rollout.** Run the following from the `worker` container of a recreated rootful Docker-tier pod with MTU below 1500, using its configured Docker daemon. Inspect the pod interface MTUs and Docker bridge options, then run the acceptance download. Each Docker CLI call has a short outer timeout; the download also bounds network waits with `wget -T 20`.

```sh
ip link show
timeout -k 5 15 docker network inspect bridge --format '{{json .Options}}'
check="mtu-check-$(cat /proc/sys/kernel/random/uuid)"
if ! timeout -k 5 60 docker run --rm --name "$check" alpine:3 wget -T 20 -O /dev/null https://dl-cdn.alpinelinux.org/alpine/latest-stable/main/x86_64/APKINDEX.tar.gz; then
    timeout -k 5 15 docker rm -f "$check"
    exit 1
fi
```

An outer timeout stops the Docker client, not necessarily its container; the failure path removes the exact container named for this check. If cleanup fails, resolve that owned container before continuing. Do not retry a stalled pull or build. Validation on an actual deployed worker remains pending release and worker rollout; the recipe above is not evidence that it has passed.

### Docker-tier DNS defaults (rootful and rootless Kubernetes workers)

Hosted DinD starts with `--dns-search=. --dns-opt=ndots:0` in both postures. Rootful startup passes these flags on successful MTU discovery and on MTU fallback; rootless passes them through container `Args` with a nil `Command`, preserving the image entrypoint. These are daemon defaults for newly created containers under hosted DinD only. No chart, controller or API setting is added, and worker/pod DNS policy and resolver configuration are unchanged.

Docker's embedded resolver for service names, container names and network aliases is retained, as is upstream DNS selection. The defaults remove inherited search-suffix expansion, avoiding an outside search-domain collision taking precedence over a Docker network name. Nested containers that need cluster services must use full cluster DNS names, preferably with a trailing dot: for the synthetic service label `api`, replace the placeholders in `api.<namespace>.svc.<cluster-domain>.`. A service label alone or qualified by its namespace no longer gains inherited cluster suffixes. This is a compatibility change for workloads that relied on that expansion.

Explicit container or Compose DNS settings override daemon defaults: Docker CLI `--dns`, `--dns-search` and `--dns-opt`; Compose service keys `dns`, `dns_search` and `dns_opt` (including `ndots`). Configure these per workload when needed. RootlessKit has a separate upstream networking path; the observations below cover the tested image and driver, not every RootlessKit configuration.

Deploy the updated controller through the ordinary rollout and let it recreate idle worker pods; do not bypass active-run protection with `ForceRoll`. Recreate owned containers and networks as appropriate to acquire the defaults. Separately managed buildx builders are not assumed to inherit these daemon defaults; check their own DNS configuration.

**Sanitized live observations: 2026-10-28, M1 `3c43a551`.** Lead-owned independent nested-daemon probes used pinned Docker 29.8.0 rootful and rootless images. These observations are separate from operator rollout acceptance; full hosted production rollout remains M3 pending.

| Check | Observation / boundary |
|---|---|
| Startup prerequisites | Rootful preflight used the actual rendered daemon start and ran a child successfully; rootless user-namespace capability passed. Actual baseline and candidate nested daemons started and ran children in both postures. |
| Current hosted daemon | A disposable Compose container's effective resolver retained inherited search domains and `ndots:5`. Its short service name resolved outside its network and HTTP failed; the absolute name and direct service address returned the service marker. No live domains, names or addresses are reproduced here. |
| Controlled collision | An independent controlled DNS responder answered the synthetic collision label `api`. Rootful baseline short-name HTTP reached the outside collision responder. Rootless baseline did not reproduce the inherited collision. |
| Docker network resolution | Rootful normal and MTU-fallback candidates, and the rootless candidate, resolved service, alias and container names to their actual addresses and returned the correct unique HTTP markers. Missing aliases did not gain search suffixes on candidates. |
| Upstream and worker DNS | Candidate external DNS and cluster FQDN lookups passed in both postures. Worker short cluster lookup and resolver bytes were unchanged before/after. |
| Explicit Compose overrides | Explicit search/`ndots` settings restored the controlled collision on rootful; explicit DNS server, search and `ndots` settings did so on rootless. Effective resolver settings were checked in both cases. |
| BuildKit | Actual external DNS lookup and HTTPS download passed on baseline and candidate daemons in both postures, including rootful MTU fallback. An initial synthetic-upstream test failed; the baseline/candidate external test replaced that unsuitable probe. This does not validate separately managed builders. |
| Automated coverage | M1 regression tests failed on the old launcher and passed on the candidate; the controller gate passed. Full E2E was not run. |

An initial responder-readiness failure was corrected before the controlled proof passed. The first rootless override fixture overlapped a nested network; a separate fixture subnet made the controlled override test pass. These were probe corrections. The bounded probes preserved rendered listeners and entrypoints, reached nested daemons through `docker exec`, and left the worker client and node sysctls unchanged. Ownership-checked cleanup completed. Raw evidence remains private, uncommitted scratch; this note records sanitized outcomes only. Verification on recreated production worker pods remains pending operator rollout acceptance (M3).

## Forge integration

See [gitlab-bot-setup.md](gitlab-bot-setup.md) for the bot-account procedure these variables support.

These extend the core table above; `UZI_SECRET_KEY` (which also encrypts forge bot PATs) is documented there.

| Var | Default | Notes |
|---|---|---|
| `FORGE_ALLOWED_BASE_URLS` | `https://github.com` | Comma-separated SSRF allowlist: the only forge base URLs a connection may target. Every entry must be a bare `https://host[:port]` (an optional trailing `/` is fine); boot fails if the list is empty or any entry is malformed, non-`https`, or carries userinfo, a path, a query or a fragment (these were previously reduced silently to the host). `ISSUE_TRACKER_ALLOWED_BASE_URLS` (Helm `issueTracker.allowedBaseURLs`) applies the same entry rule, but an empty list is allowed, and is the default: no issue tracker connection can be created. It is https host only, so a YouTrack under a context path is not supported, and it is not fed to the worker egress list because the worker never calls an issue tracker. See [Issue trackers](./issue-trackers.md). The Helm values `forge.allowedBaseURLs` and `issueTracker.allowedBaseURLs` fail the render for entries with userinfo, a path, a query or a fragment, and for other shapes the chart does not accept (the chart is stricter: ASCII host only, IDNs in `xn--` form; forge entries used with FQDN worker egress must be DNS hostnames, not IP literals). A bracketed IPv6 literal such as `https://[2001:db8::1]` is only shape-checked by the chart, so an invalid one (for example `https://[:::]`) renders and is refused by the api at boot instead; values set via `api.config.*` also fail at api boot. The Forge tab (under Settings) offers exactly this set in its base-URL dropdown. |
| `FORGE_POLL_INTERVAL` | `60s` (`1m`) | Per-enabled-repo incremental sync cadence (Go duration). An invalid or non-positive value falls back to the default. See "Freshness contract" below. |
| `FORGE_RECONCILE_EVERY` | `10` | Every Nth incremental poll is a full reconcile instead (fetches the complete `uzi`-labeled issue set with no `updated_after` bound, diffs, and evicts cache rows the forge no longer returns). A non-positive or unparseable value falls back to the default, same as the other numeric/duration vars here (the poller itself additionally clamps any value `< 1` to `1` — every poll becomes a full reconcile — as defense in depth, but that path isn't reachable through this env var). The very first poll after a repo is enabled is always a full reconcile regardless of this setting, since it has to seed the cache. |
| `FORGE_HTTP_TIMEOUT` | `15s` | Hard per-call timeout on every outbound HTTP request to the forge (connect, projects, labels, issues, label updates). Closes the untimeouted-`http.DefaultClient` wart entirely. |
| `FORGE_RATE_LIMIT_MAX` / `FORGE_RATE_LIMIT_WINDOW` | `30` / `1m` | Per-user request budget (not per-IP) on the forge-*proxying* endpoints only — connection verify, project listing, issue move, manual sync — so one user's connection can't hammer the upstream forge. Separate limiter and separate budget from `RATE_LIMIT_MAX`/`RATE_LIMIT_WINDOW` (sign-in, credential-surface routes and job creation). |
| `FORGE_INTERACTIVE_RATE_MAX` | `120` | Per-**connection** outbound spend budget for interactive forge reads (the PR and CI views): a token bucket refilling at this many forge calls per minute, with a burst of the same size and a fixed one-minute window. Unlike `FORGE_RATE_LIMIT_MAX`, which caps inbound HTTP requests per user, this caps the forge calls those views actually make — and it is charged at the forge-call site, so a single list request that fans out into per-PR enrichment calls is charged for every one of them. This keeps a person clicking through PRs from starving your background board sync, which shares the same connection token. When a connection is over budget the server sheds the interactive read with an HTTP 429 and a `Retry-After` **before** making the forge call, so the shared PAT's rate budget is protected from a list→fan-out amplification. Clients honor the `Retry-After`: `uzi pr checks --watch` backs off for that interval and keeps watching. A non-positive or unparseable value falls back to the default, same as the other numeric knobs here — the budget can be raised or lowered, but this knob cannot turn it off. |
| `UZI_SEED_EMAIL` | — (optional) | Setting this provisions an admin user automatically at startup, after migrations, if no user with that email already exists yet (an existing user's password is never touched — the seed is idempotent and safe to leave set across restarts). Must be a syntactically valid address or boot fails. Leave unset to disable seeding entirely (the normal first-registration-becomes-admin flow still applies). |
| `UZI_SEED_PASSWORD` | — (required if `UZI_SEED_EMAIL` is set) | Password for the seeded admin, hashed with the same argon2id parameters as normal registration. Must satisfy the same length policy as registration (12–1024 characters) or boot refuses to start — a set-but-invalid seed is a loud misconfiguration, not a silent skip. |
| `UZI_SEED_NAME` | — (optional) | Display name for the seeded admin. |
| `UZI_SEED_FORGE_PAT` | — (optional) | Setting this seeds a forge connection (owned by the seed admin) at startup. Requires `UZI_SEED_EMAIL` to be set, or boot fails. At boot, if the seed admin has no connection of the `UZI_SEED_FORGE_TYPE` forge for the target base URL yet, the API verifies this bot PAT against the forge, stores it encrypted (same path as the Forge tab's connect flow), lists the bot's projects, and enables the repos named in `UZI_SEED_FORGE_REPOS`. An **already-present** connection is left entirely untouched (never re-verified, never overwritten) — safe to leave set across restarts. A **forge outage** at seed time (network error, 401) is non-fatal: it is logged and skipped, and seeding retries on the next boot; only a bad *static* config (PAT without email, non-allowlisted base URL, unknown forge type) refuses to start. Each repo gets its [board columns](#default-column-labels-are-created-on-the-forge) before it is enabled; if the forge refuses the column labels, the seed logs it and leaves that repo disabled. The next boot does not retry it, because the connection now exists: fix the bot's access, then run [`/server setup`](installation.md#first-setup-from-a-script) to enable the repo. The PAT is never logged. |
| `UZI_SEED_FORGE_TYPE` | `gitlab` | Forge driver for the seeded connection: `gitlab`, `forgejo` or `github`. Set it to match the PAT; uzi never detects the forge from the URL or the token, because it picks the driver before it verifies the token. An unknown value refuses to start. |
| `UZI_SEED_FORGE_BASE_URL` | first entry of `FORGE_ALLOWED_BASE_URLS` | Forge base URL the seeded connection targets. Must be one of `FORGE_ALLOWED_BASE_URLS` or boot fails (same SSRF allowlist as user-created connections). |
| `UZI_SEED_FORGE_REPOS` | — (optional) | Comma-separated `path_with_namespace` list (e.g. `myorg/uzi,myorg/foo`) to enable on the seeded connection. Entries the bot cannot see are logged as a warning and skipped, not fatal. Empty means the connection is created but no repo is enabled. |
| `UZI_SEED_ANTHROPIC_TOKEN` | — (optional, dev convenience) | Setting this seeds the seed admin's [Anthropic token](anthropic-token.md) at startup, create-only: the seed runs only when that user holds **no** Anthropic token, so an existing one (UI-pasted, or already seeded) is left untouched and a user with several named tokens is never touched either. It lands labelled `default` and flagged as the account default — the same shape migration `00077` backfills onto a pre-existing row, so a seeded stack and an upgraded one are indistinguishable afterwards; there is no way to seed a second, named token. Requires `UZI_SEED_EMAIL` to be set (the token belongs to that user) or boot fails. Only format-checked at seed time, never verified against Anthropic and never logged. Exists so a local `docker compose down -v` doesn't force re-pasting your own token; leave unset in any shared deployment. |
| `UZI_SEED_SLACK_BOT_TOKEN` / `UZI_SEED_SLACK_APP_TOKEN` | — (optional, must be set together) | Seeds the [Slack](slack.md) tokens into instance settings at startup, create-only per key: sealed at rest with `UZI_SECRET_KEY`, and `slack_enabled` is flipped to `true` in the same pass. Rows that already exist (UI-set, or previously seeded — including an admin's later "off" flip of the enable toggle) are left untouched, so the admin **Settings → Slack** page stays the editable source of truth and only a fresh `docker compose down -v` re-seeds. Unlike the `SLACK_BOT_TOKEN`/`SLACK_APP_TOKEN` overlay (which wins over the DB on every read and greys the UI fields), and mutually exclusive with it — setting a seed var and its overlay counterpart refuses to boot. Prefix-checked (`xoxb-`/`xapp-`) at boot, never validated against Slack at seed time (a bad token shows as a failed connect on the status chip) and never logged. |
| `UZI_SEED_PUBLIC_BASE_URL` | — (optional) | Seeds the `public_base_url` setting (the deep-link base for Slack messages) the same create-only way. Must be `http(s)` or boot fails. Mutually exclusive with the `UZI_PUBLIC_BASE_URL` overlay. |
| `SLACK_SOCKET_DEBUG` | — (diagnostic only) | `1` turns on slack-go's raw Socket Mode wire logging (every WebSocket frame). The connect line includes the wss `?ticket=` credential, so use it only while diagnosing a socket problem on a private box and turn it off after. Normal inbound visibility (receipt logs with envelope/action types, never payloads) is always on and does not need this. |
| `BOARD_ORDER_RATE_LIMIT_MAX` / `BOARD_ORDER_RATE_LIMIT_WINDOW` | `120` / `1m` | Per-user budget for saving a board's card order (`PUT /api/repos/{id}/board/order`, the drag-to-reorder and keyboard-reorder endpoint). Deliberately **not** part of `FORGE_RATE_LIMIT_MAX`: reordering writes nothing to the forge, so charging it to the forge budget would let a burst of dragging starve your real forge operations (moving a card, syncing, creating an issue). It gets a budget of its own because each request renumbers a whole board and rebuilds it. The default is generous against human dragging (roughly one drop per second at most, and the board itself refreshes only every 10 seconds), so a person reordering their own backlog will not meet it. |

### Default column labels are created on the forge

When a repo is turned on (for a repo turned on before this behaviour, the first time its board is opened), uzi ensures four labels exist on that GitLab project: `Planned`, `In Progress`, `Human Review`, `Later` (`forgesvc.DefaultColumns`), creating any that are missing via the forge's label-create API. They are seeded in that order, which is the order the board renders them in, after the implicit `Backlog` lane. This is a deliberate, visible side effect: those labels then show up in GitLab's own label list and board for that project, not just inside uzi. Board columns are reconfigurable afterward to any of the project's labels; the default set is only what's created when the repo is turned on. A repo that already has columns is left as it is.

### Renaming a board column on an existing board

Boards seeded before `Planned` existed keep their `Upcoming` column, in its old position. uzi does not migrate them: renaming a column means rewriting a real GitLab label that saved filters, other boards and other tooling may depend on, and there is no undo for it from inside uzi. To adopt the new name by hand, do it **in this order**:

1. **Rename the label in GitLab first.** Project → Manage → Labels, edit `Upcoming`, set its title to `Planned`, save. GitLab carries every issue over with the label, so no issue loses its labelling.
2. **Then repoint the uzi column.** On the board, open **Columns**, remove `Upcoming`, add `Planned`, drag it to the top by its grip handle, and save.

The order matters. Between the two steps the affected cards sit in `Backlog`: they now carry `Planned`, which is not yet a configured column. (They move there once uzi next polls GitLab and notices the renamed label, within one `FORGE_POLL_INTERVAL`, so you may see them stay put for a minute first.) Step 2 settles them into `Planned` **as soon as you save** the column change, with no further wait: saving columns rebuilds and returns the board in the same request.

Doing it the other way round is what you want to avoid, and it costs more than a delay. Repointing the uzi column first leaves the `Upcoming` label on GitLab with nothing in uzi referring to it, while every issue still wearing that label carries no configured column label and drops into `Backlog` with no column on the board pointing at where it went. Adding `Planned` as a column also **creates a brand-new, empty `Planned` label** on the project, because uzi ensures every configured column exists as a real label. So the wrong order leaves you with two labels to clean up, not one: `Upcoming` still holding every issue, and an empty `Planned` holding none.

Nothing about this is required. A board that keeps `Upcoming` keeps working exactly as it does today.

### Freshness contract

- Content edits and label adds/removes made at normal human cadence (spaced further apart than GitLab's `updated_at` bump throttle — see below) are picked up within one `FORGE_POLL_INTERVAL`.
- GitLab throttles how often it bumps an issue's `updated_at` to roughly once per ~60-second window, regardless of whether the triggering change is a label add or a label remove (verified against gitlab.example.com — see the PRD's Sync engine section for the full finding). Multiple edits landing inside the same throttle window collapse to a single bump, so only the latest of them is guaranteed to be caught incrementally; earlier ones in that window are caught by the next reconcile pass instead. `FORGE_POLL_INTERVAL`'s default (`60s`) is the same order of magnitude as the throttle window, so normal editing cadence is still caught incrementally almost all the time.
- De-labeling, issue deletion, and any edit whose `updated_at` bump the incremental filter missed are only guaranteed to be visible within one `FORGE_RECONCILE_EVERY`-th poll (the full reconcile), because eviction — noticing a previously-cached issue is now absent from the forge's current set — is structurally impossible for an `updated_after`-filtered incremental query to do.

### Forge read tools (PRD #158)

See [Forge read tools](forge-read-tools.md) for the user-facing feature: a
run's `fact-checker` subagent reading its own project's forge (issues,
merge requests, pipelines, label history) live, instead of trusting the
repo's own restatement. There is no env var for it — the response caps
(50 list rows, 32 KiB per issue description) are fixed constants in the API
handler and the per-session call budget (40 calls) is a fixed constant in
the agent's forge tool server, neither configurable.

## Agent-source repo sync (PRD #602)

See [Agent source](agent-source.md) for the admin-facing setup (URL, ref,
interval, credential — all in **Admin → Instance**, not env vars)
and [ADR-0602](../adr/0602-agent-source-repo-sync.md) for the design. The
one operator-only piece is the SSRF allowlist for the clone target, a
**separate** list from `FORGE_ALLOWED_BASE_URLS` above:

| Var | Default | Notes |
|---|---|---|
| `AGENT_SOURCE_ALLOWED_BASE_URLS` | *(empty)* | Comma-separated SSRF allowlist for the agent-source clone URL; every entry must be a bare `https://host[:port]` (optional trailing `/`); an entry with userinfo, a path, a query or a fragment fails boot (previously reduced silently to the host). Unlike `FORGE_ALLOWED_BASE_URLS`, an **empty** list is not a boot error — the feature is off by default, so an unconfigured instance still boots — but it does mean nothing is allowed until you set at least one entry here, no matter what an admin saves in the URL field. |

## Custom model providers (PRD #4320)

A user can define their own Anthropic-compatible endpoint (a gateway, proxy or cloud-hosted
Messages API) as a **provider** under their account. The operator decides which destinations are
possible with an allowlist that is **separate** from every other allowlist on this page:

| Var | Default | Notes |
|---|---|---|
| `UZI_PROVIDER_ALLOWED_BASE_URLS` | *(empty)* | Comma-separated list of exact provider base URLs, **path included** (for example `https://gw.example.com/anthropic`). A provider's base URL must equal one entry after normalization; there is no host, prefix or path-segment matching, so one tenant's path on a shared gateway cannot be repointed to another's. Entries are normalized (lowercase scheme and host, default port elided, one trailing `/` removed). An entry with a query, fragment, userinfo, a `.` or `..` path segment, any `%` encoding (`%2e`, `%2f`, ...), `;`, `\`, non-ASCII characters, more than 2048 bytes, a host with a trailing dot (`gw.example.com.`), a numeric-shorthand IPv4 host (`127.1`, `2130706433`, `0x7f.1`) or an unspecified or link-local IP literal (`0.0.0.0`, `::`, `169.254.169.254`, `fe80::1`) fails boot, naming the variable and the entry's position. **Empty or unset turns the feature off:** no provider can be created and the API reports `enabled: false`. |
| `UZI_PROVIDER_ALLOW_LOOPBACK` | `false` | Dev flag. Only when `true` may the list hold a loopback host (`localhost`, any `*.localhost` name, `127.0.0.0/8`, `::1`) and plain `http` for it, and only then may the Test probe connect to a loopback address, so a local fake gateway works under compose. Never set it in production: the probe would be able to reach the api's own local ports. |
| `UZI_PROVIDER_EXTRA_CA_FILE` | *(empty)* | Path to a PEM bundle the provider **Test** probe trusts **in addition to** the system roots, for a gateway behind a private CA. Unset means system roots only. The file is read once at boot; an unreadable file, or one with no certificate, refuses boot (the message names the variable, never the content). Only the probe's HTTP client uses it: the api's other outbound calls (forge, Anthropic, OIDC, ...) keep the system roots. Compose has no equivalent mount, so there set the variable to a file you bind-mount into the api container. Helm sets it for you, see below. |
| `UZI_ISOLATED_PROVIDER_HOSTS` | *(empty)* | Comma-separated exact host names of the provider gateways a site-list job may use on the [isolated research lane](./isolated-research-lane.md#provider-gateways-on-the-lane) (PRD #4322 M3). Each entry is an exact lowercase host name: at least two labels, a last label that starts with a letter, no wildcard, scheme, port, path, IP literal or trailing dot, and not ending in `.localhost`, `.local`, `.internal`, `.arpa`, `.svc` or `.cluster.local`. A bad entry fails boot, naming `UZI_ISOLATED_PROVIDER_HOSTS entry <n>` (its 1-based position, never its text); the list is parsed whether or not the lane is on. **Empty or unset admits no gateway:** a job that names a site list under a provider source is refused (409 `provider_host_not_admitted_isolated`) and one already queued fails at its next claim. The list only names hosts: a provider's base URL must still equal an entry of `UZI_PROVIDER_ALLOWED_BASE_URLS`, its effective port must be 443, and `api.anthropic.com` is admitted only if listed here. **Chart-rendered:** set `workers.isolatedLane.providerHosts` (it also renders the lane's network policies, so the api and the network admit the same hosts); the chart refuses this variable in `api.config` and `api.secretEnv`, and renders it only when the lane is on and the list is non-empty. |

The api is the destination authority: it checks the list when a provider is saved or its endpoint
edited, and a saved URL is stored as the matching list entry. Removing an entry stops later saves and
tests of providers that used it (every save re-checks the URL it carries, a key save included, and
so does every Test, right before it connects) and the claims of runs already bound to them: such a
run is paused as `provider_destination_not_allowed` and never starts on an Anthropic token. A
run's frozen URL is not re-read from the list while its claim is held; cancel is the immediate stop.

That pause applies to bound runs only. A provider-bound **job** or **judge** never pauses: if the key,
its revision or the allowlist entry is gone when it is claimed, it fails terminally with
`fail_origin` `credential_unavailable` and a fixed reason, and never falls back to a vendor credential.

**Rolling out provider jobs.** A provider-bound job is claimed only by a non-Docker worker advertising
both `claude_provider_job_v1` and `claude_provider_v1`, which means a worker image from a release that
includes provider jobs. Upgrade worker images before owners rely on provider jobs. Until a capable
worker is online a provider job without a site list stays `queued` and its health reads "no worker that supports provider jobs
(claude_provider_job_v1) is online"; this covers a fleet of only older workers and a fleet of only
isolated (Docker) ephemeral workers. A job already bound to an ephemeral worker that registered
without the capabilities is failed by the sweeper as `no_job_capable_worker` with the reason "the
worker provisioned for this job lacks the job_runner_v1 capability (or, for a job created with files
support, job_files_v1, for a site-list job, isolated_job_v1, for a provider job, claude_provider_v1
and claude_provider_job_v1, or for a provider site-list job, claude_provider_isolated_v1); update the
worker image". Persistent older workers never claim a provider job and are not swept, so update them
yourself.

**Provider site-list jobs (PRD #4322 M3).** A job that names a site list for an owner whose Claude source
is a provider runs on the isolated research lane and is admitted only through a gateway host you list in
`workers.isolatedLane.providerHosts` (`UZI_ISOLATED_PROVIDER_HOSTS` above). It needs a lane worker that
also advertises `claude_provider_isolated_v1`, which a lane worker advertises with `isolated_fetch_v1`
and `isolated_job_v1` (and never under the uid split). Upgrade the lane's worker image before or with the
api: a lane worker without it never claims such a job, and once bound to one the sweeper fails it with
the reason above. There is no migration and no new health text: while it waits, a provider site-list job's
health reads an isolated-lane wait reason, like any site-list job. The api is a single replica with
`strategy: Recreate`, so changing `providerHosts` restarts it, and claims after the restart use the new
list; the lane's network policy converges on its own schedule (see [Rolling out and removing a
host](./isolated-research-lane.md#rolling-out-and-removing-a-host)). An image-only rollback of the api to
a release from before M3 fails closed: a queued provider site-list job fails terminally at its next claim
(`credential unavailable: provider_lane_unsupported`), and a create gets 409 `provider_lane_unsupported`.

**Activated, with an accepted redirect risk.** Workers advertise the capability `claude_provider_v1`
by default (no switch), so a run bound to a provider starts on a current worker. The pinned Claude
CLI follows gateway redirects, so the allowlist is the only control on where provider traffic
starts: allowlist only gateways you trust not to redirect (see
[ADR-4320](../adr/4320-custom-model-providers.md#known-accepted-limit-the-cli-follows-redirects-activated-without-the-relay) and
[Model providers](./providers.md)). Workers on an image that predates the capability never claim a
provider run, which queues ("no worker that supports model providers is online"); update operator
image overrides and Compose or separately run workers yourself, since only the chart's worker image
pin is bumped by the release helper.

**Provider judges (PRD #4322 M1a).** A Claude judge for an owner whose Claude source is a provider
runs on that provider and needs a second worker capability, `claude_provider_judge_v1`, on top of
`claude_provider_v1`. Roll the api first: until a worker advertising both is online, a provider
judge stays queued and its health reads "no worker that supports provider judges
(claude_provider_judge_v1) is online". The capability gates the judge's claim, placement, hibernation
wake and the old-image reap of an ephemeral worker. Consequences to plan for:

- **Bounded reprovision churn.** An ephemeral worker without the capability can be reaped and
  replaced while its bound provider judge is queued, which repeats until the worker image pin
  advertises it. Busy workers are never force-rolled.
- **Queued without expiry.** Old persistent workers (and Compose or separately managed workers on an
  old image) never claim a provider judge. It can wait indefinitely, still counting against the owner's
  judge cooldown and daily budget. Update those workers yourself.
- **Held locks after a lost connection.** The judge is created in a database transaction that holds the
  owner's secret-mutation lock. If the api loses its connection mid-create, PostgreSQL keeps that
  transaction's locks until it notices the dead client; no server-side `idle_in_transaction_session_timeout` or
  PostgreSQL keepalive is configured for this transaction, so the owner's credential writes (token, provider and key changes) can stall in
  the meantime. Codex pool credential creates already have the same exposure.
- **Codex provider judges (#4574).** A Codex judge for an owner whose Codex source is a provider needs the
  worker capability `codex_provider_judge_v1` on top of the Codex provider capabilities, advertised by
  workers that run the Codex harness. Without one the judge stays queued and health reads "no worker that
  supports Codex provider judges (codex_provider_judge_v1) is online"; the same gates (claim, placement, wake, reap) and rollout notes apply, and
  [A Codex judge on a model provider](./judge.md#a-codex-judge-on-a-model-provider) covers the rolling-deploy caveat.
- **Organization-funded Codex providers (#5028 M2).** A Codex issue run, successor, judge or
  checker bound to an organization key requires `codex_provider_operator_v1` in addition to its
  other provider and lane capabilities. When otherwise eligible workers lack it, queued health
  reads “no worker that supports organization-funded Codex providers (codex_provider_operator_v1)
  is online”. Roll the API and worker images together. An upgraded worker can refresh its
  capabilities on heartbeat after the API upgrade. Old ephemeral worker images can be
  provisioned and reaped repeatedly until the image is upgraded.
- **Codex provider cross-check checkers (#4574).** A plan or code cross-check whose Codex checker runs on the
  owner's Codex source needs the worker capability `codex_provider_checker_v1` on top of the Codex provider
  capabilities, advertised by workers that run the Codex harness with cross-check slots. It gates claim and
  placement (migration 00554 replaces `fn_placement_admitting_workers`).
  Roll the api first: an older worker lacks the capability, so at the code stage (where the checker runs on
  the lead's worker) the check fails fast as `checker_unavailable`, and at the plan stage the checker waits up
  to its deadline for a capable worker, then times out (`timed_out`) and the plan takes the human gate. Workers rolled first leave the
  capability unused. See [Cross-check on a Codex provider](./providers.md#cross-check-on-a-codex-provider).
  A worker released before #4322 M2 still advertises it and still runs a Codex provider check, and
  already masks the exact key forms in the verdict, run messages and log lines, but it lacks that milestone's fail-closed
  screening (duplicate and bound checks, residual or reconstructed keys, the message, checkpoint
  and log sinks) and key-shape rule until it is upgraded.
- **Claude provider cross-check checkers (#4322 M2).** A plan or code cross-check whose Claude checker
  runs on the owner's Claude source needs the worker capability `claude_provider_checker_v1` on top of
  `claude_provider_v1`. A worker advertises it with its cross-check slots (`WORKER_CROSS_CHECK_SLOTS`
  above zero), whatever its default harness. It gates claim, placement, hibernation wake, the
  ephemeral reap predicates and the code stage's child creation (migration
  `placement_claude_provider_checker_capability` replaces `fn_placement_admitting_workers`); eval
  grading stays on `claude_provider_judge_v1`. Roll the api first: until an upgraded worker is online,
  a plan-stage provider-bound Claude checker waits until its deadline, then times out (`timed_out`)
  and the plan takes the human gate; a code-stage one is unavailable at once, because it runs on the
  lead's worker. While the plan-stage checker waits, the lead run's health reads "no eligible
  cross-check worker"; only the checker's own run, once it has aged, reads "no worker that supports
  model providers is online". There is no new health string.
  See [Cross-check on a Claude provider](./providers.md#cross-check-on-a-claude-provider).
- **Weekly reserve exempt.** Provider-bound runs, provider judges included, are exempt from the vendor
  [weekly usage reserve](./rate-limits.md#weekly-usage-reserve): it protects vendor allowances only, and
  these runs spend their own gateway key. A run explicitly bound to a vendor credential stays subject to it.
  The provider gateway's own limits, budgets and capability checks are unchanged.

A provider judge sends the judged trace to the gateway, including the trace of a vendor-run; see
[A judge on a model provider](./judge.md#a-judge-on-a-model-provider).

**Codex providers (PRD #4323).** The same allowlist also admits Responses-compatible gateways for
the Codex engine (engine `codex`, Bearer auth only); put the exact base URL in the list like any
other. Workers advertise `codex_provider_v1` together with the Codex harness capabilities, and the
api admits a Codex provider claim only to a worker advertising `codex_provider_v1`,
`codex_harness_v1`, `codex_runtime_v2`, `codex_runtime_v3` and `codex_runtime_v4` on the same worker, so
**deploy the api before the workers**; until a
capable worker is online such a run queues with the same "no worker that supports model providers
is online" reason. Update worker image overrides and separately managed workers too. A registered
ephemeral worker missing the current runtime capability may be reaped and replaced only while its bound Codex provider run is
queued and never claimed; missing the current runtime capability alone does not authorize reaping a previously claimed run's
worker, and busy/custody guards remain in force. Replacement cycles can continue until the image
is updated (see [Operator rollout and keys](./providers.md#operators-rollout-and-keys)).
The pinned Codex runtime follows redirects and can forward request bodies and the
Bearer header beyond the approved URL, and it does not limit model-response size, so the allowlist
is admission control, not confinement (see [Model providers](./providers.md) and
[ADR-4320](../adr/4320-custom-model-providers.md#codex-engine-prd-4323-2026-11-23)). The worker's
`workers.extraCA` bundle is also delivered to the Codex runtime with TLS verification on, but only to workers the controller recorded as created with it (see `UZI_WORKER_EXTRA_CA_FILE`).

**Helm.** Set the allowlist with the first-class value `providers.allowedBaseURLs` (a list of exact
URLs, rendered into `UZI_PROVIDER_ALLOWED_BASE_URLS`; setting the variable in `api.config` as well
fails the render). The chart checks every entry's shape (https only; no userinfo, query, fragment,
`%`, `;`, `\`, dot or empty path segments, comma or whitespace) and the api re-validates at boot.
`UZI_PROVIDER_ALLOW_LOOPBACK` is a compose development flag and has no chart value; setting it in
`api.config` fails the render. For a gateway
behind a private CA, set `workers.extraCA` (it needs `api.tls.enabled`): the chart mounts the same
bundle read-only into the api pod, sets `UZI_PROVIDER_EXTRA_CA_FILE` to it and rolls the pod when the
inline `pem` changes (an in-place edit of an existing ConfigMap needs an api restart). Without it, a
private-CA gateway always tests as inconclusive while runs may still reach it. The same bundle also
reaches an isolated-lane worker's Claude CLI, which never runs uid-split (see [Isolated research
lane](./isolated-research-lane.md#listing-gateway-hosts)).

### The Test probe

**Test** on a provider sends up to three small requests from the **api** to `<base_url>/v1/messages` (a Codex
provider: `<base_url>/responses`) with the provider's key: a one-token request (does the key authenticate and the endpoint speak the Messages
protocol) and, only if that succeeds, a forced single-tool request (does the gateway return a
`tool_use` block). After that same successful auth step, whatever the tool result, a third request
carries the effort setting a real run sends (see [Test](./providers.md#test)). No result certifies full compatibility. The api must therefore be able to reach the
gateway on the network, which is separate from any worker egress rule.

- **Direct connections.** The probe ignores `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY`: it resolves the
  host itself, checks every answer, and connects only to the checked addresses.
- **Addresses.** Private gateway addresses are admitted: RFC 1918 (`10/8`, `172.16/12`, `192.168/16`),
  IPv6 unique-local (`fc00::/7`) and carrier-grade NAT (`100.64/10`). Always refused: unspecified
  (`0.0.0.0/8`, `::`), link-local (`169.254/16`, `fe80::/10`, which includes cloud metadata
  `169.254.169.254`), `fd00:ec2::254`, multicast and broadcast. Loopback is refused unless
  `UZI_PROVIDER_ALLOW_LOOPBACK=true`. If any answer for a host is refused, the whole host is refused.
- **Bounds.** No redirects are followed (a redirect is "inconclusive"); 20 s per request, so a Test
  can take about 60 s and the api's response deadline is 70 s; request body at
  most 4 KiB; at most 64 KiB of the response is read; nothing from a response body is logged or
  returned. Per user: one probe in flight and 30 per hour (create and retire do not reset it); four in
  flight instance-wide. A slot is held for at most about 60 s of probing, plus the result write. The bundled web proxy (Compose and the chart)
  gives the two Test routes a 90 s read timeout; an external proxy shorter than about 75 s can still
  cut a slow Test. With `web.httpRoute.enabled` and `web.httpRoute.rootTimeouts` left at its default
  `{}`, the chart sets no route timeout and the gateway's own default applies (commonly 15 s for
  Envoy-based gateways): set `web.httpRoute.rootTimeouts` (`request` and `backendRequest`) above
  about 75 s, or accept cut Tests. With `web.httpRoute.timeouts` unset, `rootTimeouts` also bounds
  input-file uploads (`/api/v1/files`), which need their own larger budget: see the
  `web.httpRoute.timeouts` example in [OpenShift](openshift.md) (300 s). The chart's default Ingress annotations set 3600 s. Over a limit the route answers 429 `provider_probe_rate_limited` with
  `Retry-After`. The counters are in memory per api process.

Network reach is a separate control. `workers.fqdnEgress.allowFQDNs` is **namespace-wide** (see
ADR-0285): once an operator admits a gateway host there, every restricted-tier run in the worker
namespace can reach it. It is network reach, not per-run authorization; the allowlist above is
what decides which gateway a user's provider may name.

## CI status integration (PRD #6)

uzi caches the latest pipeline per **watched ref** (a repo's default branch, plus the branches of that repo's recent agent runs) on the same poll tick as the issue sync — no second loop or interval — and renders it as a status badge on the repos list, the board header, and each card. A failed pipeline offers a **Fix CI** button that queues a plan-gated `ci_fix` agent run; when that run's fix branch pipeline concludes, the sync stamps the run `verified` or `fix_failed` ("uzi verifies its work"). See [ARCHITECTURE.md](../ARCHITECTURE.md) for the full pipeline-sync + verification design.

On top of the manual button, a per-user setting queues that same `ci_fix`
run **automatically** when one of a user's own agent MR branches goes red —
see [Automatic CI fixes](./ci-autofix.md) for the feature and its loop
guard. It ships **on for every user** by default (a tri-state opt-out: unset
inherits the instance default, which is on); an admin can force it on or
off for an individual user from Admin → Users, or flip a separate
instance-wide kill-switch (`ci_autofix_enabled`, default on) that overrides
everyone's own setting at once. The two `CI_AUTOFIX_*` vars below apply
whenever the feature is enabled for a given user.

| Var | Default | Notes |
|---|---|---|
| `CI_WATCH_MAX_REFS` | `20` | Max agent run branches watched per repo per tick (newest first). **Set to `0` to disable the pipeline sync entirely** — no CI badges, no Fix CI — reproducing pre-PRD-6 behaviour bit-for-bit for operators who want CI awareness off. Hitting the cap is logged, never silent. |
| `CI_WATCH_RUN_WINDOW` | `336h` (14 days) | How long a **finished** run's branch keeps being watched for CI after it completes (a non-terminal run is watched regardless). Go duration syntax only (`h`/`m`/`s`, no `d`), so 14 days is written `336h`; a literal `14d` is unparseable and silently falls back to the default. Long enough to cover review cycles, bounded so dead branches age out of the cache. |
| `CI_FIX_MAX_JOBS` | `10` | Max failed jobs a Fix CI snapshot captures from the failed pipeline. Bounds the snapshot (jobs × tail) frozen onto the `ci_fix` run at queue time. |
| `CI_FIX_LOG_TAIL_BYTES` | `32768` (32 KiB) | Bytes captured from the **end** of each failed job's trace (a failure concludes its log). Tails are treated as untrusted evidence and pass a PAT + known-token redaction pass before they are stored. |
| `CI_AUTOFIX_MAX_ATTEMPTS` | `2` | Max automatic CI-fix attempts per agent MR branch before uzi halts and stops retrying automatically (the manual Fix CI button still works). A no-progress halt (unchanged failure signature) can stop it earlier. See [Automatic CI fixes](./ci-autofix.md). |
| `CI_AUTOFIX_CONFIG_PATHS` | (none) | Comma-separated protected CI-config path globs, added to the always-protected set `.gitlab-ci.yml`, `.gitlab/**`, `**/*.gitlab-ci.yml`, `.github/workflows/**`, `.forgejo/workflows/**`, `.gitea/workflows/**` (it cannot remove any of them). An auto-approved CI-fix whose diff touches one of these (or the project's own configured `ci_config_path`, fetched server-side) is refused at push time and must be human-approved instead. |

**Verification caveat**: `verified` means "the fix MR's latest pipeline passed". A merge-result failure that only surfaces on `main` (a semantic conflict) is caught only if the project runs [merged-results pipelines](https://docs.gitlab.com/ci/pipelines/merged_results_pipelines/) — a GitLab-config concern, not a uzi setting.

**Secrets-in-logs residual risk**: the snapshot scrubber strips uzi's bot PAT by value (the forge driver's connection-PAT redactor) plus known token *shapes* (GitLab `glpat-`/`gloas-`/`glrt-`/`glcbt-`/`glptt-`/`glsoat-`/`glimt-`/`glagent-`/`gldt-`, Anthropic `sk-ant-`) and any `Authorization`/`PRIVATE-TOKEN`/`Bearer` header line. It does NOT scrub the worker join token or a per-user Anthropic token by value — those are caught only if a pipeline echoes them inside one of those header lines — and it cannot know every third-party secret shape a teammate's pipeline might print. A snapshot is stored server-side like any run message, visible only to the run's owner and admins.

## Access control (PRD #5)

Registration controls and PAT least-privilege verification. See [auth-design.md](auth-design.md#registration-controls) for the registration policy and [gitlab-bot-setup.md](gitlab-bot-setup.md#least-privilege-what-uzi-verifies) for what the privilege checker enforces.

| Var | Default | Notes |
|---|---|---|
| `UZI_REGISTRATION_ENABLED` | `true` | Registration kill-switch. When `false`, `POST /api/auth/register` returns `403` and the SPA replaces the register form with a "registration is disabled" notice; login is unaffected. Unlike the tuning knobs above, a **malformed** value (not a boolean) **refuses to start** — this is a security control, so a typo fails loud rather than silently defaulting to open. The seed admin (`UZI_SEED_EMAIL`) is created out-of-band and is never gated by this. |
| `UZI_ALLOWED_EMAIL_DOMAINS` | — (empty = all) | Comma-separated registration email-domain allowlist, matched case-insensitively, **exact match only** (no subdomain wildcards: `a.example.com` does not match `example.com`). Empty/unset allows every domain (today's open behavior; the compose demo stays zero-config). A rejected domain returns `403` with the allowed list named. The domain is taken from the parsed address, so display-name forms (`Alice <alice@example.com>`) are handled correctly. The seed admin is **exempt** — an allowlist that excludes your own seed email never causes a bootstrap lockout. |
| `UZI_PRIVILEGE_CHECK_INTERVAL` | `24h` | Cadence of the background PAT least-privilege re-check sweep (Go duration). When enabled (`> 0`), the sweep runs a boot pass shortly after start — back-filling never-checked (grandfathered) connections so an over-privileged token surfaces without waiting a full interval — then re-checks on the interval. `0` **disables the sweep entirely, including that boot pass**: it is the one duration knob where `0` is honored, not treated as "unset". With `0`, a never-checked connection therefore stays `unchecked` until its owner runs the on-demand "Check privileges" button — only the save-time check (which blocks an over-privileged token at connect) still runs regardless. A negative or otherwise malformed value falls back to the default. |

### Admin run debug (issue #4198)

The steer queue is otherwise owner-only ([PRD #95](../prds/done/95-activity-pane-v2.md) Decision 8). This is the deployment's opt-in exception for debugging other users' runs from the CLI. It is read-only.

| Var | Default | Notes |
|---|---|---|
| `UZI_ADMIN_RUN_DEBUG` | `false` | Chart: `api.adminRunDebug.enabled`. **Off by default.** When on, a request authenticated by a Bearer CLI token whose stored scope is `admin_ro` (a `uza_` token) and that belongs to a live admin may read another user's run **inputs** (steer queue; a foreign chat run still 404s), **archive metadata**, **fetches**, **held publications** (`GET /api/runs/{id}/held-publications`), **recovery holds** (`GET /api/recovery/holds?user=<uuid>` or `?run=<run-id>`, exactly one) and an all-states run listing (`GET /api/admin/runs?state=all`, optionally `user`, `since` and `status=a,b`; every status, or only the listed run statuses, newest first, at most 500 rows with a `truncated` flag, chat, judge and cross-check runs excluded; an unknown status is a `400 invalid status`, the filter is applied before the cap and echoed as `status_filter`). The active ci_fix/mr_rework writer lookup (`GET /api/admin/run-writers?repo=<uuid>&branch=<ref>[&mr_iid=<n>]`) reads across owners with a `complete` flag. A request carrying `state`, `user`, `since` or `status` from a cookie-session admin, or from a `uza_` admin while the flag is off, gets `403` naming the prerequisites; a `uzc_` token or a non-admin gets `403 admin access required`. Cookies and `uzc_` tokens never qualify, and admin-ness is read live, so demotion applies on the next request. On the chart, set it only through `api.adminRunDebug.enabled` (a real boolean); setting `UZI_ADMIN_RUN_DEBUG` in `api.config` or `api.secretEnv` fails the render. |

What stays denied on a foreign run, flag or not: every write, archive download, `uzi run export` and held-publication expiry (`uzi run held expire`). Inputs, archive-metadata and held-publications responses served this way carry `admin_debug_read: true`; fetches responses carry no marker. See [cli.md](./cli.md#admin-run-debug-reading-other-users-runs) for the commands.

Each newly authorized cross-user read writes one Info log line, `admin run debug read`, before the response is sent. Owner reads log nothing new. Fields:

- every line: `actor_user_id`, `token_id`, `route`;
- per-run reads (`route` is `runs.inputs`, `runs.archives`, `runs.fetches` or `runs.held_publications`): `run_id`, `owner_id`;
- holds by user (`route` `recovery.holds`): `target_owner_id`; holds by run: `target_owner_id` and `run_id`;
- the listing (`route` `admin.runs`): `owner_filter` (a user UUID or `all`), `since` and `status_filter` (comma-joined, each only when given), `returned`.

The line never carries credentials, input bodies, fetch URLs or archive bytes.

## OIDC single sign-on (PRD #45)

See [oidc.md](oidc.md) for the operator setup guide (Keycloak and Pocket ID walkthroughs, break-glass, troubleshooting) and [auth-design.md](auth-design.md#oidc-single-sign-on) for the design.

| Var | Default | Notes |
|---|---|---|
| `UZI_OIDC_ISSUER_URL` | — (unset = OIDC off) | The IdP's issuer URL; `/.well-known/openid-configuration` is fetched relative to it. Must be `https://` — plain `http://` is accepted only for a loopback host (`localhost`, `127.0.0.0/8`, `::1`), for local IdP development. Setting this enables the "Sign in with SSO" button; it stays visible even if discovery fails at boot (see below), since a login attempt retries discovery on its own. |
| `UZI_OIDC_CLIENT_ID` | — | The confidential client's ID at the IdP. |
| `UZI_OIDC_CLIENT_SECRET` | — | The confidential client's secret. Env-only: never stored in the DB, same trust level as `JWT_SECRET`. `UZI_OIDC_ISSUER_URL`, `UZI_OIDC_CLIENT_ID`, and `UZI_OIDC_CLIENT_SECRET` are all-or-nothing — setting some but not all of them refuses to start. |
| `UZI_OIDC_SCOPES` | `openid profile email` | Space-separated requested scopes. `openid` is always force-included even if omitted (an ID token can't be issued without it); duplicates are dropped. |
| `UZI_OIDC_PROVIDER_NAME` | `SSO` | Label shown on the login button ("Sign in with {name}"). |
| `UZI_OIDC_HTTP_TIMEOUT` | `15s` | Hard timeout on every outbound call to the IdP (discovery, JWKS, token exchange), mirroring `FORGE_HTTP_TIMEOUT`'s posture. |
| `UZI_PASSWORD_LOGIN_ENABLED` | `true` | Kill-switch for email+password: `false` hides the password form in the SPA and makes `POST /api/auth/register` return `403` (no point minting a password account that can never log in). Setting this `false` while OIDC is unconfigured **refuses to start** (a total lockout — nobody could ever authenticate); the break-glass is flipping it back to `true` and restarting, since the seed admin (`UZI_SEED_EMAIL`) always keeps a `password_hash`. A malformed (non-boolean) value also refuses to start. |

The redirect URI is not itself a setting: it's derived as `FRONTEND_ORIGIN + /api/auth/oidc/callback`, and must match exactly what's registered at the IdP.

### Group-based roles and access (PRD #55)

See [oidc.md](oidc.md#group-based-roles-and-access-prd-55) for the full semantics (authoritative sync, fail-safe on an absent claim, seed-admin exemption, staleness windows) and the Keycloak/Pocket ID walkthroughs. Setting `UZI_OIDC_ADMIN_GROUPS` or `UZI_OIDC_ALLOWED_GROUPS` while OIDC (above) is unconfigured refuses to start, same posture as the core OIDC triple. `UZI_OIDC_GROUPS_CLAIM` is a format knob, not a gate: it's inert on its own (ships as a compose/`.env.example` default of `groups`) and never blocks boot by itself.

| Var | Default | Notes |
|---|---|---|
| `UZI_OIDC_GROUPS_CLAIM` | `groups` | The ID-token claim name carrying the user's group membership. Override only if your IdP names it differently; Keycloak and Pocket ID can both be configured to emit `groups`. Dormant on its own — has no effect unless `UZI_OIDC_ADMIN_GROUPS` or `UZI_OIDC_ALLOWED_GROUPS` is also set, and setting it alone never trips the refuse-to-start guard above. |
| `UZI_OIDC_ADMIN_GROUPS` | — (empty = off) | Comma-separated group names; membership in any one grants `is_admin` on SSO login. Setting this disables the first-OIDC-user-becomes-admin rule outright — the group decides, not order of arrival. Authoritative on every login: leaving the group demotes on the next SSO login. The seed admin (`UZI_SEED_EMAIL`) is exempt from demotion only (break-glass), never from the allowlist gate below. |
| `UZI_OIDC_ALLOWED_GROUPS` | — (empty = no gate) | Comma-separated group names; membership in any one is required to SSO-login or JIT-provision at all. Checked before any DB read or write, so a rejected login never links or creates a row. A claim that's present but shows no match rejects both existing and brand-new users; a claim that's entirely absent or unparseable (IdP misconfig, not removal) still lets an *existing* user through, but a brand-new JIT user is refused (no established role to fail safe into). |

Matching is exact and case-sensitive after trimming whitespace from the config value — no glob/regex/path normalization. There is no `UZI_OIDC_*` variable for multiple providers or SAML — out of scope for this iteration (see the PRD).

## Cross-check settings

**Plan cross-check** is a per-user opt-in under **Settings → Run defaults → Cross-check**, not a deployment environment variable. Enabling it requires a usable credential for each of Claude and Codex, which is necessary but not sufficient for every lead: a selected, usable [model provider](./providers.md#cross-check-on-a-codex-provider) source counts for its engine, and a selected but unusable one refuses the toggle with 409 even with that engine's vendor credential. A usable selected Claude provider, a usable vendor Codex credential and no Codex provider selected is accepted (since #4762; it was refused before): Claude-lead checks get a vendor Codex checker, so the lead's plan and diff go to vendor OpenAI even though a Claude provider is selected, while Codex-lead checks run on a Claude checker on that same provider (since #4322 M2), so the lead's plan and diff go to your Claude gateway. Enabling the toggle is separate from running a check for a given lead, which can still end `checker_unavailable` or park for a human on worker capability or the same-model guard (below); see [Enable Plan cross-check](./cross-check.md#1-enable-plan-cross-check). The requirement is copied onto each new eligible auto-approved run (a run that is not auto-approved snapshots the check-before-review mode instead, below), so toggling the setting does not change a run already created. A Claude lead's plan is checked on Codex and a Codex lead's on Claude, never the same family; round-capable workers automatically revise eligible REVISE outcomes within the server-counted budget. Except for [eligible issues-mode runs](./cross-check.md#issues-mode-proposals-after-exhausted-revise), exhaustion, BLOCK, timeout and other check failures retain the human fallback, with terminal exceptions for irrecoverable delivery losses. A Codex lead needs a worker advertising `cross_check_codex_lead_v1`, and a Claude checker child requires it too; without it the lead parks for a human. A Claude checker whose credential is unavailable or disabled, or whose automatic pool is empty, at claim time fails `checker_unavailable` and the lead parks for a human. A Codex checker on a Codex model provider requires a worker advertising `codex_provider_checker_v1` (with the Codex provider capabilities), and a Claude checker on a Claude model provider one advertising `claude_provider_checker_v1` (with `claude_provider_v1`). A check where either side is provider-bound also goes through the same-model guard, which can end it `checker_unavailable`; see [Cross-check on a Codex model provider](./cross-check.md#checks-on-a-codex-model-provider) and [on a Claude model provider](./cross-check.md#checks-on-a-claude-model-provider). See [Cross-check](./cross-check.md) for coverage and evidence display.

| Var | Default | Notes |
|---|---|---|
| `PLAN_CROSS_CHECK_TIMEOUT` | `30m`, or half of `RUN_TIMEOUT` when `RUN_TIMEOUT` is 30 minutes or less | Server verdict deadline, including checker queue time. An explicit value must be a positive duration, at most `2h` and strictly below `RUN_TIMEOUT`; invalid values fail boot. Pending check time is excluded from the lead's wall budget. |
| `PLAN_CROSS_CHECK_MAX_REVISIONS` | `4` | Automatic revision allowance, integer `0`–`4`; invalid values fail boot. The server checks at most limit + 1 candidates across generations, counting superseded attempts. The first candidate snapshots the enabled flag and limit; later rounds copy them, so configuration changes affect new checks only. A round-capable worker with `0` exhausts on the first REVISE and normally parks. Eligible [issues-mode runs](./cross-check.md#issues-mode-proposals-after-exhausted-revise) can proceed without approval; an older worker snapshots disabled/0 and keeps the changes-requested human gate. Separate from human `PLAN_MAX_REVISIONS` and `runs.revise_count`. |
| `CROSS_CHECK_MODEL_TIMEOUT` | `15m` | Worker checker-turn cap; positive and at most `2h`. The turn is also bounded by the remaining server verdict deadline. |
| `CODE_CROSS_CHECK_TIMEOUT` | `30m` | Wall-clock budget of the [Code cross-check](./cross-check.md#code-cross-check) checker. An explicit value must be a positive duration, at most `2h`; invalid values fail boot. The wait is excluded from the lead's wall budget. |

The default permits at most five checked candidates. Explicit choices remain authoritative: an older `.env` copied from the example with `PLAN_CROSS_CHECK_MAX_REVISIONS=2` keeps **2 after upgrading** until the operator removes that line or sets it to `4`. Only installations without the line take the new default of 4. Existing sequences keep their immutable first-candidate enabled/limit snapshots.

Compared with the old default of 2, the worst case adds two checker waits, each up to `PLAN_CROSS_CHECK_TIMEOUT` (normally `30m`), holding the lead slot but excluded from its wall budget, plus two lead revision turns charged to that budget. This is a bounded allowance, not a convergence guarantee; see [Cross-check](./cross-check.md#automatic-plan-revision-contract).

The same three settings bound a run that is [checked before your review](./cross-check.md#checked-before-your-review) (a non-auto-approved run whose owner enabled Plan cross-check); there is no separate toggle or budget. The first human gate waits for the loop: with defaults at most five checks x `30m` (2 h 30 min) of checker waiting, and at the `2h` maximum timeout at most 10 hours (shorter when `RUN_TIMEOUT` is short), plus the lead's own revision turns, which are charged to the run. This is an upper bound, not a promised gate time.

Checker model and effort follow the child's resolved claim and are recorded as delivered. Dedicated checker slots are configured separately in [worker setup](./worker-setup.md#cross-check-slots). Automatic rounds require `cross_check_rounds_v1` on the lead worker and on later-round checker workers. Later-round claimability and provisioning require that durable protocol capability independently of the runtime kill switch. Each candidate has a fresh verdict deadline.

### Plan cross-check model and effort pins

The Plan cross-check rows in **Settings → Models → Cross-check** store independent model and effort pins for each family. The model's **Default · value (worker default)** follows that family's worker model; the effort's **Default · high (cross-check default)** is `high` for every checker, whatever your worker effort is. Choosing a model leaves effort independent, and choosing effort leaves model independent. Reset either field to Default to remove its pin. Curated and custom model IDs are accepted after local syntax/family validation. Both cells are active: the Claude cell configures the Claude checker that checks a Codex lead, and at Default it follows the user's Claude worker default.

`GET /api/me/settings` (also readable with a CLI token) returns `cross_check_pins`, keyed by `stage: "plan" | "code"` and `harness: "claude" | "codex"`. Each cell separates nullable stored `model` and `effort` from `resolved_model`, `resolved_effort`, independent `model_source` (`pin` or `worker default`) and `effort_source` (`pin` or `cross-check default`; records made before this default show `worker default`), and `active`. Read-only nullable `worker_default_model` describes what Default would resolve to even while a model is pinned. When the Claude worker model is unset, it uses the existing allocated lead/orchestrator selection in native SQL name order, including a null model on the first delivered template. A null Claude result means SDK/account default; Codex without a saved worker model resolves to the product fallback `gpt-6.2-sol`. Effort Default is `high` for both families and both stages; it does not follow the worker effort, which still defaults to `medium` for ordinary runs. Pin a lower effort per cell to trade review depth for latency and cost.

The cookie-only `PUT /api/me/settings` accepts at most four keyed cells. Omitted cells or fields remain unchanged; explicit `null` resets a field to Default. Duplicate cells, unknown stages/families or fields, malformed model IDs, family mismatch and invalid effort are rejected. Submitted pin cells are validated before their transaction, so a bad cell writes no pin cells. GET metadata fields are not writable. `uzi settings set|reset cross-check` writes the same cells through `PUT /api/me/model-settings` ([CLI](./cli.md#changing-model-and-effort-settings)). Admin defaults and per-run overrides remain outside this release.

A Claude checker (the Claude cell) always requires `cross_check_codex_lead_v1` on its worker, pinned or not. A pinned Claude model that the account cannot use (SDK `model_not_found`) fails the child as `checker_unavailable`. For a checker of either family with either pin non-null, placement requires `cross_check_pins_v1`. A custom resolved Codex model independently requires `codex_custom_model_v1`; a curated pin does not require that custom capability even when the worker default is custom. Default resolving to a non-curated Codex worker model or lead-template pin also requires it. Routing, health and hosted placement apply the same precedence: checker model pin, worker default, then the first delivered lead/orchestrator template's valid Codex pin. Unpinned round-1 checks can still use older `cross_check_v1` workers when the resolved model does not require the custom capability; later rounds additionally require `cross_check_rounds_v1` on the same worker. Claim preflight repeats both capability checks before credentials; a post-placement mismatch requeues, with the verdict deadline still including queue time.

A claim-time snapshot freezes delivered values and independent provenance for the checker record. Hard pins do not substitute, clamp or retry on defaults. Local model syntax/family and effort checks happen before delivery; an intrinsically invalid stored pin fails visibly. There is no account-aware model-availability check in the API. Only recognized authenticated pinned-model rejection at checker startup maps to `checker_unavailable`, fails the child with `plan cross-check: checker unavailable` and forces a human gate. Other startup failures, including worker-default or effort-only model errors, retain the existing cross-check failure handling.

Recorded sources are nullable for legacy checks and remain unknown when absent; later settings edits do not rewrite history. Each new round resolves pins at its own claim time. See [CLI settings](./cli.md#plan-cross-check-settings) and [the completed pin design](../prds/done/2151-cross-check-model-pins.md). The **Code** row of the same grid (`stage: "code"`) holds the pins for [Code cross-check](./cross-check.md#code-cross-check) (#2170), the opt-in advisory stage set with the cookie-only `PUT /api/me/cross-check` (`{"code": bool}`). A pinned checker of either family is placed only on a worker advertising `cross_check_pins_v1`, as for the Plan row; a claim on a worker without it is requeued rather than run unpinned.

## Effective settings

The effective-settings view answers "what would a run of mine use right now?" for the harness, the models and the reasoning efforts, instead of leaving you to combine the stored choices, the instance defaults and the built-ins by hand. It is **read-only**: it reads the same rules a run creation and a worker claim apply, writes nothing, takes no lock, reads no limit evidence and calls no model provider. Design: [PRD #3254](../prds/3254-effective-settings-resolver.md). This page covers the account view and the manual-start preview below; the schedule preview (`POST /api/me/effective-settings/schedule-preview`, `uzi settings get --schedule`) is described in [Scheduling](./scheduling.md#settings-preview).

Both routes are owner-scoped and accept a browser session or a CLI token. They carry wire `version: 1`, tokens only (display labels live in `fixtures/model-settings/contract.json`), and never a credential id, label or value.

### `GET /api/me/effective-settings`

The body holds, for a manual start of an issue run with no model and no Anthropic token override:

| Key | Content |
|---|---|
| `harnesses` | Claude then Codex, each taken as an explicit choice: `usable`, a `refusal` (and optional `refusal_detail`) when not, and the `credential` it would use. |
| `start` | The three start choices (`default`, `claude`, `codex`): the predicted `harness` (`value`, `source`, `fixed_at`, `notes`) or a refusal, plus `anthropic_override_allowed`. |
| `models` | Up to nine cells: the two worker model cells (Claude then Codex), then the Claude-only `planning_model`, then the judge, run-summary and task-review cells (each Claude then Codex). The judge and summary cells are present only when instance settings are wired, hence "up to". |
| `efforts` | Five cells: worker effort and task-review effort, each for Claude then Codex, then the Claude-only `planning_effort` appended last. |
| `cross_check` | Eight cells: plan then code, Claude then Codex, as `models` and `efforts`. |
| `judge_harness` | One cell, always present: the harness a [judge](./judge.md#judge-runs-on) run would use (`value`, `source`, `fixed_at`, `notes`). An explicit **Judge runs on** choice is `value` `claude` or `codex` with `source` `user_default`; unset is `value` null with `source` `same_as_run`, because the judge follows the harness of the run it reviews, known only once that run exists. `fixed_at` is `create` in both cases. |

Each model and effort cell carries the stored choice, what **Default** would mean, the resolved value, its `source`, `fixed_at` and `notes`. An empty `resolved_model` means the runtime decides (note `sdk_default`); a null `resolved_effort` means nothing is sent. A Codex effort cell also carries the [catalog default](./worker-effort.md#what-the-codex-catalog-default-means).

### Where each value comes from

| Value | Resolution (first match wins) | `source` tokens |
|---|---|---|
| Harness | The harness you pick for this start; else your default harness (skipped, with note `user_default_harness_unusable`, when it has no usable credential); else automatic. | `run_override`, `user_default`, `automatic`, `chosen_at_create` |
| Worker model | Your model lane for the harness; else the `lead` template's pin; else the built-in (Codex `gpt-6.2-sol`; Claude has none, so the SDK or account decides). | `user_default`, `template`, `builtin` |
| Judge and run-summary model | Your lane; else the instance default; else the built-in. If the instance settings cannot be read, the built-in applies and the cell carries note `instance_settings_unavailable`. The `judge_model` cell of the lane the judge will not run on (your explicit **Judge runs on** choice names the other harness) also carries note `not_used`. | `user_default`, `instance_default`, `builtin` |
| Judge harness | Your **Judge runs on** choice (`claude` or `codex`); else the harness of the run being reviewed. | `user_default`, `same_as_run` |
| Task-review model | Your lane for the harness (a stored value that is no longer valid is ignored); else the built-in (Codex `gpt-6-sol`; the Claude review sends no model, so the SDK decides). See [Task review model](./worker-model.md#task-review-model). | `user_default`, `builtin` |
| Worker effort | Your effort preference for the harness, then the product default. | see [Reasoning effort](./worker-effort.md) |
| Task-review effort | Your task-review effort for the harness (`runtime` sends no level, note `not_sent`); else your worker effort for that harness; else the built-in `medium`. A corrupt stored value gives the built-in `medium`. See [Task review effort](./worker-model.md#task-review-effort). | see [Reasoning effort](./worker-effort.md), `builtin` |
| Cross-check model and effort | Your pin, else the worker default (model) or the cross-check default (effort). | `cross_check_pin`, `cross_check_worker_default`, `cross_check_default` |

For a Claude lead-lane run, a preview may show the planning-phase and implementation-phase model and effort as a pair, because the lead plans on your [planning settings](./worker-model.md#planning-model-and-effort) and implements on its own. A model or effort chosen for the run or pinned by a schedule applies to both.

On the start preview and the schedule preview (and on each of their `alternatives`), that pair is the optional `plan_phase` key: `model`, `effort`, `model_source` and `effort_source`, each omitted when absent. A `model` or `effort` is omitted when the plan phase ships none on that side, which then follows the implement side (the preview's own `worker_model` and `worker_effort`). A source is `user_planning_default` for a planning value, else the implement value's source. The whole key is omitted unless the harness is Claude and your planning model or effort applies, so every other preview body is unchanged. A start-time model or effort in the request, or a schedule's model pin, is frozen into both phases and stays out of the planning lane.

Subagent pins and repository-defined agents are not part of the account view or the start-preview; the [schedule preview](./scheduling.md#settings-preview) predicts your own subagents' pins, and not repository-defined agents.

### When a value is fixed

`fixed_at` says when the answer stops changing:

- `create`: frozen when the run is created. The harness and initial Codex credential are selected here; the credential can later change through an explicit [live owner switch](codex-credentials.md#switching-a-live-run).
- `claim`: read again each time a worker claims the run, including a queued, scheduled or resumed run. Models, efforts and an Anthropic token (`claim_selection`) are fixed here, so a settings change made before the claim still applies.
- An honoured schedule model pin is also fixed at `create`: the schedule freezes it into the run when it fires, so the schedule-preview `worker_model` cell for that pin reads `fixed_at: create`.

Two creation-time policies can choose the harness only when the run is created, from live usage that this read-only view does not consult: the **automatic** default harness (the soonest weekly reset) and the optional [overflow](./worker-model.md#overflow-to-the-other-harness). When one applies, the harness `value` is null, its `source` is `chosen_at_create`, and the cell carries the policy as note `automatic_weekly_reset` or `overflow`. The view then promises no harness and no harness-specific credential.

### What can change before the claim

The view is a prediction made now. Between the read and the claim, these can still move:

- **Settings, credentials and templates, until the claim.** Anything fixed at `claim` (models, efforts, the Anthropic token) reads your stored choices, the credentials and the `lead` template again when a worker claims the run, so an edit made after the read applies. The harness and initial Codex credential are frozen at creation; settings edits do not change them. An explicit [live owner switch](codex-credentials.md#switching-a-live-run) is the narrow exception for the Codex credential.
- **The Anthropic token.** A Claude run's token is `claim_selection`: it is selected when a worker claims the run, so the view names no token, only that the claim chooses it.
- **The worker image during a roll.** The view is computed by the API; the claim is served by whichever worker takes the run. While a new worker image rolls out the fleet can mix versions, so a claim can be handled by a worker that behaves differently from what the API predicted.
- **The SDK default.** A cell noted `sdk_default` sends no model, so the Claude SDK or your account decides at run time; the view cannot name that model.

### Cache semantics

The judge and run-summary instance defaults come from the per-process instance settings cache (`SETTINGS_CACHE_TTL`, default `5s`, see [Admin settings](./admin-settings.md)). A replica that serves an admin write drops its cache, so its next read sees the change; other replicas see it at their first successful refresh after one TTL. If a refresh fails:

- A **warm** cache (a snapshot still held from an earlier successful read) keeps serving that last map until a refresh succeeds, so during a database outage the view can be older than one TTL.
- A **cold** cache (nothing read yet, for example right after a restart), or a read **right after an admin write** (the write dropped the snapshot), has nothing to fall back on and fails. The view then does not fail: the built-in applies to the instance tier and the affected judge and summary cells carry note `instance_settings_unavailable`.

A store error while reading the Codex [catalog default](./worker-effort.md#what-the-codex-catalog-default-means) for an effort cell also does not fail the view: that cell's `catalog_default` degrades to unknown. Any other store error fails the whole request with a 500 rather than returning a partial body.

### `POST /api/me/effective-settings/start-preview`

Predicts a manual issue start with a given harness and token choice, validated by the same code creation runs, without creating a run. Request body (strict, at most 1 KiB; unknown fields are rejected):

```json
{"harness": "codex", "credential_override": {"mode": "pinned", "secret_id": "<uuid>"}}
```

`harness` is `claude` or `codex`; omit it (or send null) for the default. `credential_override.mode` is `inherit`, `auto`, `default` or `pinned`; `secret_id` names the pinned token. A bad enum or uuid is a 400. Any override other than `inherit` makes the creation-time policies ineligible, as at creation.

The response has `harness`, `credential`, `refusal` and `refusal_detail`. A refusal is a closed token: `no_credential_for_harness` (detail `credential_disabled` or `codex_pool_unavailable`), `no_usable_credential`, `credential_disabled`, `credential_not_found`, `credential_override_harness_unsupported`, `credential_override_invalid`, `credential_override_provider_source` (a credential override while your Claude source is a model provider), or `provider_source_unusable` (your Claude or Codex source is a model provider that is retired, off the operator allowlist, or has no enabled key; detail `not_granted` when it is an organization-funded provider you are no longer granted). The schedule preview additionally reports `provider_lane_unsupported`, `provider_model_unmapped`, `provider_binding_stale`, `provider_destination_not_allowed` and `provider_not_granted`, the schedule skip reasons of the same names.

When the harness is chosen at creation, `harness.value` and `credential` are null and `alternatives` lists Claude then Codex, neither marked as the likely choice. Each alternative is computed as if that harness were chosen and carries its own `credential`, or its own `refusal` and `refusal_detail`. The top-level `refusal` is set only when the request fails before a harness is decided, or when **every** alternative is refused for the **same** reason. When the reasons differ, the top-level `refusal` and `refusal_detail` stay null and each alternative keeps its own reason; one branch's reason is never promoted to stand for both. If one alternative is valid, nothing is promoted either.

An `inherit` override is dropped on the Codex alternative where creation drops it: under the automatic policy, and under overflow when Claude is preferred. When Codex is preferred, overflow moves to Claude, so the Codex alternative is the stay-on-Codex outcome, which creation refuses.

The CLI does not call the start-preview. [`uzi settings get`](./cli.md#effective-settings) reads the `GET`, and with `--schedule` the [schedule preview](./scheduling.md#settings-preview).

## Agent runtime (PRD #4)

See [ARCHITECTURE.md](../ARCHITECTURE.md#agent-runtime-workers-runs-live-view) for how these are used (run lifecycle, sweeper, claim affinity) and [worker-setup.md](worker-setup.md) for the operator procedure. `UZI_SEED_ANTHROPIC_TOKEN` (dev convenience: boot-seeds an existing Anthropic token for the seed admin) is documented above, in the Forge integration seed table, alongside the other startup seeds.

The run view in the web UI shows a terse, one-line-per-event feed (tool calls with argument summaries, results folded under their call, durations, an in-flight spinner), never raw JSON. When you need the complete raw frames for debugging, set `UZI_LOG_LEVEL=debug` and read them from the worker's `docker logs` (see the `UZI_LOG_LEVEL` row below).

### Codex idle-stall deployment and schema rollback

Deploy the new API to **all replicas before upgrading workers**. Mixed old/new API
replicas and application rollback while idle holds exist are unsupported: an old
token-driven promoter can bypass the NULL-retry hold. Held runs block worker image
rollout under the existing upgrade-blocker policy (#3103); resolve them with owner
Resume or Cancel before rolling that worker. This is rollout guidance, not evidence
of a live deployment.

[00370_codex_idle_stall.sql](../api/internal/store/migrations/00370_codex_idle_stall.sql)
adds the constant-default counter and `NOT VALID` checks in a short schema
transaction.
[00371_validate_codex_idle_stall.sql](../api/internal/store/migrations/00371_validate_codex_idle_stall.sql)
validates them in a separately committed migration, avoiding retention of the
DDL's ACCESS EXCLUSIVE lock through the validation scan. The brief DDL lock can
still wait behind other transactions. Production table size, lock duration,
row-update/WAL volume and replica costs have not been measured.

**Schema Down is destructive recovery, not supported application rollback.**
It changes active `codex_idle_stall` parks (timed or held) to `failed` /
`worker_lost`, records the 00370 schema-rollback reason and finish/status/update
timestamps, and clears cause/retry. Historical idle cause/retry fields are cleared
before restoring the old cause check and dropping the counter. It does not mutate
custody. This loses counter history and idle-cause evidence; assess backups/PITR
before proceeding. The failure is a downgrade consequence, not normal cap policy.
See the [#3509 decision](../adr/1197-transient-recovery-park.md#amendment-2026-10-27-3509-bounded-codex-idle-stall-parks).

### Server (`api`)

| Var | Default | Notes |
|---|---|---|
| `RUN_TIMEOUT` | `6h` | Base wall-clock budget on a `running` run; the sweeper parks it as `paused` / `budget_exhausted` when exhausted, awaiting an owner decision. Also sent to the worker in the claim payload (`RunTimeoutSeconds`) for its own reference; the server's own sweeper is the actual enforcement. The admin-tunable [Run health](admin-settings.md#run-health) "near timeout" flag fires once a run's active running time (gate waits excluded) reaches a configurable share (default 85%) of this value — or of the run's persisted `budget_wall_seconds` instead, when one is set (a milestone-scaled run's frozen budget, or a non-interactive `uzi handoff` run's `HANDOFF_RUN_TIMEOUT`) — so it always warns proportionally before this parks the run, whatever you set it to. On an `issue` run with an approved (frozen) milestone list, this value is the base the effective wall clock scales from — see [Milestone-scaled budgets](#milestone-scaled-budgets-prd-122-m2) below. A run's owner can also grant that one run more time from the web, the CLI ([`uzi run extend`](cli.md#commands)) or the [Slack run card](slack.md#using-it), up to an admin-set maximum per extension (repeatable, within a technical total limit), without changing `RUN_TIMEOUT` itself — see [Giving a run more time](run-health.md#giving-a-run-more-time). It also caps an eval's explicit trial time limit; below 30 minutes, explicit eval trial time limits are refused — see [Trial time limit](evals.md#trial-time-limit). |
| `RUN_WALL_CEILING` | `min(max(24h, RUN_TIMEOUT), 72h)` | Server-enforced ceiling on milestone-scaled, non-interactive handoff, and caller-requested job wall budgets. Unset, empty, or whitespace derives this default; an existing base timeout above 72h still boots, while newly capped timers stay at most 72h. An explicit non-empty value must be at least `1s`, at least `RUN_TIMEOUT`, and at most `72h`; malformed or out-of-range explicit values refuse boot. Applied when the budget freezes; existing frozen budgets and a run's owner extensions stay unchanged. It also bounds the trial time limit of an eval after its owner's [extensions](evals.md#extending-the-time-limit): an extension that would take the limit over it is refused, read when the extension is requested. |
| `UZI_ANALYTICS_SNAPSHOT_INTERVAL` | `4h` | How often the API rebuilds the stored all-time view for the admin all-users scope (`window=all`, UTC, no filter) of Spend (25 `split` x `breakdown` variants), Reliability (5), Capacity, Quality and Flow (one each), which is too slow to compute inside the 8 second request budget. A Go duration of at least `1h`; `0` turns the feature off (Options stops listing `all` and all five sections answer 400 `window all not available for all users`). A set-but-empty, whitespace-only, malformed or negative value, or a nonzero value below `1h`, refuses boot with `UZI_ANALYTICS_SNAPSHOT_INTERVAL must be 0 (off) or a Go duration of at least 1h`. No upper bound; `24h` builds about once a day (not anchored to a time of day). A section builds only when a variant is missing or its oldest stored variant is at least one interval old; failure backoff is per section. Each response carries `snapshot.stale`, true when the snapshot's age is more than twice the interval. Bundled Compose forwards it with unset-only expansion: unset gives `4h`, set-but-empty reaches the API and fails boot. See [All-time view for all users](usage-analytics.md#all-time-view-for-all-users-snapshot). |
| `HANDOFF_RUN_TIMEOUT` | `4h` | Wall-clock cap for a **non-interactive** `uzi handoff` task run, decoupled from `RUN_TIMEOUT`. Persisted onto the run at create and enforced by the sweeper exactly as `RUN_TIMEOUT` is; clamped to `RUN_WALL_CEILING` (24h by default). A non-positive value persists as NULL, so the sweeper's `COALESCE` falls back to the global `RUN_TIMEOUT`. `--interactive` handoffs persist NULL **and** are excluded from the wall-clock sweep entirely (`SweepRunningTimeout` skips `interactive` runs), so no `RUN_TIMEOUT` deadline applies to them at all — an interactive task's backstop is instead `WORKER_TASK_IDLE_TIMEOUT`, which finalizes it only once it has sat *parked without a follow-up* for that long (continued follow-ups keep the session alive), not a fixed task-wide ceiling. |
| `RUN_IDLE_TIMEOUT` | `10m` | No-SDK-message idle cap, enforced **worker-side**; read here and shipped in the claim payload (`IdleTimeoutSeconds`). Unaffected by milestone-scaled budgets (below) — it stays the real stall detector regardless of how large the iteration or wall-clock budget grows. |
| `RUN_MAX_ITERATIONS` | `5` | Cap on completed implement ⇄ review iterations per invocation, enforced worker-side; read here and shipped in the claim payload. Eligible zero-attempt runs with negotiated support park at exhaustion; explicit owner Resume grants a fresh finite iteration allowance without adding wall time. See [Paused at the iteration limit](./run-pause.md#paused-at-the-iteration-limit) for eligibility, compatibility and resume rules. On an `issue` run with an approved (frozen) milestone list, this value is the base the effective iteration ceiling scales from — see [Milestone-scaled budgets](#milestone-scaled-budgets-prd-122-m2) below. |
| `HANDOFF_RUN_MAX_ITERATIONS` | `10` | Implement ⇄ review loop cap for a non-interactive `uzi handoff`, decoupled from `RUN_MAX_ITERATIONS`, so the longer wall clock is not wasted by the iteration cap. A value that is non-positive or above the `int32` maximum persists as NULL and falls back to the global `RUN_MAX_ITERATIONS`; interactive handoffs likewise persist NULL and fall back to `RUN_MAX_ITERATIONS`. |
| `PLAN_MAX_REVISIONS` | `3` | Cap on the number of `revise_plan` rounds per run before the plan-approval gate refuses more (PRD #41). Enforced **server-side** (the authoritative bound, counting all persisted revise rows) and again worker-side; read here and shipped in the claim payload. |
| `QUESTION_MAX` | `5` | Cap on clarifying questions (`ask_user`, PRD #88) per run attempt, enforced **worker-side**, read here and shipped in the claim payload like `PLAN_MAX_REVISIONS`. Fresh executor execution resets this in-memory counter. With no other fresh executor execution, worker-death retries contribute `QUESTION_MAX × (RUN_MAX_REQUEUES + 1)` — 20 questions on the defaults — or `× (RUN_MAX_REQUEUES + 2)` only in the initial episode if the once-per-run finalize-resume allowance is used with a positive cap. Ordinary transient/limit/credential redispatch can reset question budgets within the same episode without changing its number or charged `requeue_count`. `RUN_MAX_REQUEUES` bounds charged worker-death retries, not total attempts or questions per episode or lifetime. |
| `QUESTION_TIMEOUT_SECONDS` | `86400` (24h) | Cumulative time a worker execution may spend parked at `awaiting_input` on a question before the worker fails it with "clarification timed out" — fail-closed, no configurable default action. The charge starts when the server accepts the park and stops when the answer or cancel settles or the park is declined; working, plan-gate and owner-pause time between questions is not charged, and a later question draws on the remaining budget instead of a fresh window. Re-parking the same question continues the same interval. The completion-question window (`completion_hold_window_seconds`) is separate and never charged. Fresh executor execution resets the worker-in-memory budget. With no other fresh executor execution, worker-death retries contribute `QUESTION_TIMEOUT_SECONDS × (RUN_MAX_REQUEUES + 1)` — 96h on the defaults — or `× (RUN_MAX_REQUEUES + 2)` only in the initial episode if the once-per-run finalize-resume allowance is used with a positive cap. Ordinary transient/limit/credential redispatch can reset question budgets within the same episode without changing its number or charged `requeue_count`. `RUN_MAX_REQUEUES` bounds charged worker-death retries, not total attempts or questions per episode or lifetime. |
| `RUN_MAX_REQUEUES` | `3` | Maximum automatic worker-death requeues per recovery episode (issue #2394). Requeue after one stale window and over-cap disposition after a second consecutive stale window (`WORKER_HEARTBEAT_STALE`, issue #1390) retain the existing readoption protection and `SWEEPER_BOOT_GRACE`. At exhaustion, recorded checkpoint/capture evidence, pending publication/capture, unresolved source custody or unknown server evidence parks the run at owner-only `recovery_wait` / `worker_requeue_exhausted`; no recorded recovery evidence or unresolved custody keeps `worker_lost`, without proving absence of unrecorded worker work. A witnessed departure of a retained continuation that was claimed but never started also spends this budget (issue #3859; see [Unwitnessed continuation hold](run-recovery-wait.md#unwitnessed-continuation-hold)). Each explicit owner Resume starts an episode with the current maximum, preserving lifetime charged `requeue_count` and generation-proven readoption refunds. `0` grants no **automatic** requeues; owner Resume still queues one explicit attempt. **Initial-episode exception, once per run (issue #1742):** a worker-authenticated durable finalize-pending record at the exact current generation, still running under that worker with no live terminal lease, permits one extra requeue only in episode 0, with a positive maximum, exhausted episode allowance and unused `runs.finalize_resume_generation`. The lifetime marker is never renewed; ordinary under-budget requeues do not stamp or overwrite it, and charged automatic worker-death retries in owner-started episodes cannot exceed the configured cap. Completion uses the normal claim-generation fences and completion permit where interlocked; the record is not an outcome. No durable record or no timely attested proof uses ordinary disposition: under-budget requeue, otherwise evidence-based hold or `worker_lost`. See [Worker recovery exhausted](run-recovery-wait.md#worker-recovery-exhausted) and [ADR-1742](../adr/1742-finalize-resume-allowance.md). |
| `RUN_LIMIT_MAX_WAITS` | `5` | How many times one run may park at `limit_wait` on a recognized Claude or Codex subscription usage window (PRDs #35/#2360, `runs.limit_wait_count`) before the next limit failure fails it instead ("usage-limit retry budget exhausted") rather than parking again. `0` is legal and means "never park" — the off switch for an operator who wants today's fail-immediately behaviour, matching how `RUN_MAX_REQUEUES=0` means "no automatic requeues". |
| `RUN_LIMIT_MAX_PARK` | `192h` (8 days) | Ceiling on how far out a single park's `retry_not_before` may reach; a run whose computed wait exceeds this fails instead of parking, so a compromised or buggy worker can't hold a run parked for years. Longer than a weekly usage window (`seven_day`) to leave headroom for jitter and clock skew. This is a per-park bound, not a lifetime wait budget; without a usable reset, the 15m-doubling fallback (capped at 4h) can exhaust `RUN_LIMIT_MAX_WAITS` before a weekly window reopens. A park holds the issue lock and worker disk, and can hold a run-bound hosted worker and PVC. **Cannot be disabled**: unlike a set-but-unparseable `UZI_AUTOSTOP_ENABLED`, an invalid or non-positive value here is not a boot guard — it silently falls back to the default, so a mistyped `RUN_LIMIT_MAX_PARK=0` does not remove the clamp. |
| `RUN_RECOVERY_PARK_BASE` | `1m` | Wait for the **first** `recovery_wait` park a run enters when a resumed SDK turn keeps coming back empty or the provider is transiently failing, after bounded in-process retries (issue #1197; see [Recovering from a transient interruption](run-recovery-wait.md)). Subsequent ordinary parks use the lifetime recovery-wait count to double the wait, clamped at `RUN_RECOVERY_MAX_PARK` below. Retained-recovery exhaustion instead uses its separate `retained_park_count` for this cadence (1m, 2m, 4m plus jitter at defaults). There is no `RUN_RECOVERY_MAX_WAITS`: empty-turn and resumed-gate recovery keep auto-resuming without a lifetime cap; negotiated Codex idle stalls instead use `RUN_CODEX_IDLE_STALL_MAX_PARKS`. Provider-origin parks use the separate elapsed streak bound below. This knob and `RUN_RECOVERY_MAX_PARK` shape retry *cadence*. |
| `RUN_PROVIDER_PARK_MAX_DURATION` | `24h` | Go duration bounding a feature-negotiated `provider_outage` streak from its first park. At the next qualifying provider park at or past the bound, the run waits for its owner as `paused` / `provider_unavailable`, without failing. `0` disables the hold while typing and counting remain enabled; negative or malformed values fall back to `24h`. Positive `productive_turns` on a provider park starts a new streak, and positive `provider_progress_turns` on an ordinary, typed idle-stall or disk recovery park clears one; provider-outage owner Resume, early credential-driven promotion and credential switching clear it, while automatic and vault-unlock promotion preserve it. Evaluation is at park time, so backoff, jitter, queue/claim delay and the next attempt can delay detection; no maximum overshoot is promised. The same bound also limits a publication-phase forge wait (#1324), measured from the first park of the owner episode: at the bound the run holds for its owner with a NULL retry time and `publication_hold_reason=publication_retry_exhausted`; `0` means no hold, timed retries only. See [Provider outage streaks](./run-recovery-wait.md#provider-outage-streaks) and [Forge unreachable while publishing](./run-recovery-wait.md#forge-unreachable-while-publishing). |
| `RUN_CODEX_IDLE_STALL_MAX_PARKS` | `3` | Integer `0..2147483646` bounding automatic `codex_idle_stall` parks for both zero-evidence and productive stalls. Qualifying zero-output silence after a current-turn provider retry uses `RUN_PROVIDER_PARK_MAX_DURATION` instead; see the [provider-retry exception](run-recovery-wait.md#codex-idle-stalls). Parks 1–3 are timed by default; the fourth is held for owner Resume/Cancel with a NULL retry. `0` holds on the first park. Malformed, negative or above-bound values fall back to `3`. Positive completed `provider_progress_turns` on an idle park restarts the count at 1; otherwise it increments with saturation. Owner Resume resets it to 0 and grants a fresh wall window; automatic promotion also grants a fresh wall window but preserves the count. The counter is internal storage, not a public DTO field. Wired into the Compose API environment and `.env.example`; Helm accepts `api.config.RUN_CODEX_IDLE_STALL_MAX_PARKS` through its existing ConfigMap and API `envFrom`, with no new chart machinery. See [Codex idle stalls](run-recovery-wait.md#codex-idle-stalls) and [deployment and schema rollback](#codex-idle-stall-deployment-and-schema-rollback). |
| `RUN_RETAINED_RECOVERY_MAX_PARKS` | `3` | Nonnegative cap on automatic `retained_recovery_exhausted` parks; `0` holds immediately. Below the cap, increment the cause-specific count and schedule a timed retry, except a capacity-only window (every reservation refused for data volume capacity, reported with `retained_capacity_only` to an API advertising `retained_recovery_capacity_hold_v1`), which is held for owner Resume/Cancel without consuming the cap, incrementing the count or setting a retry time. At the cap, hold for owner Resume/Cancel without incrementing that count or setting a retry time; lifetime recovery-wait count still increments. The fourth exhaustion is held by default. Resume preserves the count and cap. Timer promotion grants a fresh run wall window; manual Resume preserves remaining wall and may require extension. Both forms retain source custody and can block image rolls. See [Retained recovery exhausted](run-recovery-wait.md#retained-recovery-exhausted). |
| `RUN_RECOVERY_MAX_PARK` | `30m` | Ceiling on a single timed `recovery_wait` park's backoff wait — the same role `RUN_LIMIT_MAX_PARK` plays for `limit_wait`, just clamped far shorter by default (30m vs. 8 days), because a transient interruption is expected to be short-lived rather than a multi-day usage-limit window. |
| `RUN_FORGE_UNREACHABLE_MAX_PARKS` | `6` | Lifetime allowance of timed `forge_unreachable` parks after transient DNS/connect/5xx clone or fetch failures, and after claim-time guardrail refusals of started runs caused only by a transient api-side forge read failure (see [Refused by the guardrail at claim](run-recovery-wait.md#refused-by-the-guardrail-at-claim)). After up to this many timed parks, the next exhausted retry group holds the run in `recovery_wait` with cause `forge_unreachable` and a NULL retry time, without terminal failure or a judge run. The hold leaves `forge_park_count` at the consumed allowance; `recovery_wait_count` still increments. Explicit owner Resume queues one ordinary bounded attempt without resetting counts, custody, cooldown or unrelated grants, preserves remaining wall and banks hold time after execution starts; an exhausted wall may need extension. Another exhausted group reholds. Resume does not guarantee admission past cooldown, cordon, a custody limit of one, already-saturated custody or worker capacity. `0` deliberately means unlimited timed parks. Compatible serving APIs are required to keep timer/token/`set-token`/generic promotion from releasing NULL holds; an older API's `set-token` promoter can queue one extra attempt with the legacy cap-failure outcome. No new worker ACK protocol is required. Permanent auth refusals and local protected-source admission are unchanged; no new checkpoint/archive is promised for a clone/fetch park. Run backoff is separate from the owner/worker/canonical actual Git-origin cooldown: claims are excluded before due, then one ordinary claim reserves a half-open attempt. Expiry is not success; human/model waits preserve the reservation and stopped flights release it unverified. Direct clone/fetch success telemetry or exact admitted guarded worker-finalize completion for issue/mr_rework/self_improve can clear it. Legacy workers without direct proof serialize for the active flight, without perpetual stopped-flight holds. Heartbeat liveness is not forge reachability; immediate affinity escape requires complete guarded immutable positive FINAL/source history 1..G with no open hold in any generation. See [Forge unreachable at clone](run-recovery-wait.md#forge-unreachable-at-clone) for protected local-only cases, the original incident (#3585), partial non-closing first delivery and older-worker wording. Publication-phase parks (#1324) are separate: they never count against this allowance; see [Forge unreachable while publishing](run-recovery-wait.md#forge-unreachable-while-publishing). |
| `RUN_GATE_REFUSAL_MAX` | `3` | Cap on how many times one run may have a plan-gate re-presentation refused (issue #1795: a worker retrying, or reclaiming, a gate it cannot present exactly as it was last shown) before the next refusal fails the run instead, with `fail_origin=gate_presentation_refused`, rather than parking it at `recovery_wait` again. Counted once per claim generation, so a single claim's own retries never exhaust the budget on their own. `0` means unlimited, the same "off switch" convention as `RUN_LIMIT_MAX_WAITS=0`. |
| `UZI_DISK_PRESSURE_THRESHOLD` | `0.90` | Used/total fraction in `(0,1]` at or above which a worker's self-reported `/nix` or `/data` byte usage counts as under legacy disk pressure (PRD #837 M4), or DinD byte/inode usage qualifies for its separate terminal-only maintenance arm (#1760; at least two distinct fresh samples from the current registration) — the signal `fleet.disk` and hosted [disk self-heal](hosted-workers.md#disk-self-heal) use. After the fixed #3852 controller deploys, Docker data pressure is reported for supported manual recovery while explicit nix pressure permits nix-only recycle; plain workers retain nix/data recycling. The signal is display/lifecycle-only otherwise. As of PRD #1809 D5 the api also hands this same value to every worker on its heartbeat response (`disk_pressure_threshold`, only when it parses in range), so a worker derives its own [reclaim, admission and hard-stop thresholds](worker-setup.md#worker-disk-safety-prd-1809) as margins below it instead of carrying an independent number; an older worker, or a response with no value, falls back to the worker's own 0.90 default. A malformed or out-of-range override keeps the 0.90 default and only warns — this is a display/lifecycle tuning knob, not a security lever. Wired into the Helm chart (`api.diskPressureThreshold`); **not** wired into `docker-compose.yml`/`.env.example`. |
| `UZI_RUN_DISK_PARK_MAX` | `3` | Lifetime allowance of timed **counted** `data_volume_full` recovery parks (#3969; see [Worker data volume full](run-recovery-wait.md#worker-data-volume-full)). After three at the default, the next counted park holds in `recovery_wait` with a NULL `recovery_retry_not_before` for owner Resume/Cancel, preserving `disk_park_count`, custody, worker/session affinity and unrelated budgets. Resume queues one ordinary attempt without resetting the allowance; admission may refuse it, and a subsequent counted park reholds. Timer, credential and generic promotion cannot release the hold on compatible serving APIs; finish the serving-API rollout before relying on this application policy. `disk_park_count` is this run's counted-only lifetime counter — a preventive park (the soft, per-run cache-cap park) never increments it and is never capped. Counted parks include the separate full-volume executor-failure deferral (#1829), which does not attribute the failed write; this allowance bounds automatic counted retries, not misclassification. `0` means unlimited timed counted parks; an invalid or negative value falls back to the default of `3` rather than being honored, unlike `0`. **Not yet wired into `docker-compose.yml`/`.env.example`** or the Helm chart. |
| `UZI_AUTOSTOP_ENABLED` | `true` | Operator kill switch for the automatic stop of a run whose updates cannot be saved (PRD #108 M5). See [Why was my run stopped automatically?](run-auto-stopped.md). Setting it to `false` disables **only the stop** — the run is still flagged `looping` with a truthful reason, so you keep the visibility and give up the intervention. It is deliberately **not** the admin [Run health](admin-settings.md#run-health) toggle: an admin turning health off must not silently disable loop protection, and an automatic destructive behaviour should not depend for its off switch on the database it might be misbehaving against. Unlike the tuning knobs above, a set-but-unparseable value **aborts boot** rather than defaulting — a typo like `flase` would otherwise leave you believing you had disarmed something that kills runs. |
| `WORKER_HEARTBEAT_STALE` | `45s` | No heartbeat past this and the sweeper marks a worker offline; eligible non-terminal runs are re-queued within their episode allowance, otherwise held or failed as described under `RUN_MAX_REQUEUES`. |
| `SWEEP_INTERVAL` | `15s` | Run-liveness sweep cadence (stale-worker requeue, run-health detection, timeout sweeps). `0` or unset ⇒ the sweeper's built-in 15s default, so leaving it unset keeps current behaviour. |
| `SWEEPER_BOOT_GRACE` | `60s` | How long after the api starts (measured from the moment every worker-facing listener is bound, not from process start) the stale-worker sweep passes (mark-offline, over-cap disposition, requeue) stay deferred (issue #1390). Covers the case where the api itself was down but its workers were fine: without the grace, every worker looks stale the instant the api comes back and the boot sweep would mark them offline and re-queue their live runs. Every other sweeper pass runs at boot as before. `0` restores the pre-#1390 behaviour of sweeping immediately. |
| `TERMINAL_PENDING_LEASE` | `1h` | How long a run stays protected from the stale-worker, timeout, and claimed-never-started sweeps while its worker has journaled an outcome for it but the api hasn't yet accepted it (or the worker has reported a pending-outcome overflow) — the lease that stops a normal recovery race from clobbering an in-flight completion (issue #1390). The run reverts to the ordinary stale-recovery path once the lease expires without the outcome landing. |
| `ACTIVE_SNAPSHOT_MAX_ENTRIES` | `256` | Server-side ceiling on how many entries a single worker's active-run snapshot (the list of run-lane attempts it reports executing on every heartbeat and claim, issue #1390) may hold; an oversized snapshot is rejected rather than truncated. |
| `WORKER_OUTBOX_MAX_PENDING` | `32` | Cap on how many terminal-pending (journaled-but-unaccepted) entries a worker may list in its active-run snapshot at once; past this the worker instead reports a pending-outcome overflow, which the api treats as a lease on the whole worker rather than per-run (issue #1390). |
| `WORKER_GAP_FILL_MAX` | `10000` | Ceiling on how many seqs may be missing from a run's stored message trace before the terminal fence gives up recovering them: once a `completed`/`failed` report's `messages_through_seq` leaves more than this many seqs missing, the api refuses the transition outright with a typed 409 (`gap_unrecoverable`) instead of the recoverable `messages_pending`, so one absurd fence value can never imply an unbounded gap-fill (PRD #1391 Run B M3). The `agent` binary reads a same-named var with the same default as its own local bound on one gap-fill pass through the message-gaps read; the two are independent knobs that happen to share a name and a default. |
| `UZI_ACTIVE_SNAPSHOT_DISABLED` | unset (off) | Rollback switch for the active-run snapshot feature (issue #1390): set it to start the api with the feature omitted from the negotiated `protocol_features`, so every connecting worker decodes and sends heartbeats exactly as it did before #1390, with no snapshot, no re-adoption, and no claim dedupe against it. A live-fleet lever to fall back to the pre-#1390 sweeper behaviour without a worker-side change. While it is set, a Codex retained stop whose row stays `running` after its attempt (post-attempt, interactive or untimed) is not supervised, and an owner cancel on it is not consumed; only timed pre-attempt rows still get the wall park (#3630). |
| `RUN_PUBLICATION_RESUME_ENABLED` | `true` (on) | Switch for the write-ahead publication intent (#1324). Unset or empty means on; accepted values, case-insensitive and trimmed, are `true`, `on`, `1`, `yes`, `t`, `y` (on) and `false`, `off`, `0`, `no`, `f`, `n` (off); any other value fails startup. Off stops advertising the `publication_resume_v1` feature and refuses new enrollment only; existing intents keep their meaning and stay guarded, so it is not a rollback of the schema or of already enrolled runs. Before rolling the API back, convert enrolled queued runs and timed publication waits to NULL holds. See [Forge unreachable while publishing](run-recovery-wait.md#forge-unreachable-while-publishing). |
| `UZI_PREREQUISITE_CLOSURE_FORGES` | empty (off) | Prerequisite pin admission (#3591) and thin-archive custody release (#3727). Comma-separated `github`, `gitlab`, `forgejo`; trims whitespace, lowercases, deduplicates and ignores empty entries. Unknown kinds abort boot. Syntax acceptance does not enable a strategy: actual S0 currently requires `github` at `https://github.com` (trailing slashes normalized), an open guarded hold, 1–64 bound prerequisites and the original authenticated uploading worker's registered `recovery_prerequisite_closure_v1`. The API feature list advertises `recovery_prerequisite_closure_v1` only while this knob contains `github` and the closure FINAL port and admission limiter are wired; the same predicate gates releasing a thin archive FINAL against its pin (only GitHub.com is authorized, other forges are unprobed; refusals `prerequisite_pin_missing`, `prerequisite_pin_foreign` and `prerequisite_pin_unavailable`; an admitted request is charged one unit on the proposal limiter, never refunded, and costs at most two `GetProject` calls and one `ls-remote`; replays and precheck refusals are not charged). Turning it off stops new releases and admissions; a FINAL that was already committed still replays. Other hosts/forges/policies require a reviewed probe. Off contains incoming S0 only; in-flight uploads are not instantly cancelled, existing rows continue, and receipts/retries/sweeps never backfill. See [prerequisite pins](run-recovery.md#prerequisite-pins-lifecycle-and-custody-release). O10 accepts unbounded unresolved/leaked pins and tombstones; the active-capture cap (default 256) does not bound them. Preserve diagnostics/bytes and repair connectivity under the frozen binding; no rebind, resend or ceiling reset. S7 requires expired/discarded capture, expected-tip CAS and confirmed absence. After eight cleanup attempts keep the live blocker and list only, with backoff capped at one hour; no manual delete, DB override or owner shortcut is authorized. |
| `UZI_HELD_PUBLICATION` | `true` (on) | Switch for new held-work publications (#2545/#3030). V1 remains failed-current-generation only. Both the server feature and worker capability `recovery_held_publication_v2` are required to widen to eligible failed/cancelled terminal runs and completed runs without an applicable receipt, including exact ended earlier generations on the original live custodian. Excluded origins `push_secret_blocked` and `worker_residue_blocked` remain excluded. Failed/cancelled runs try held publication first; completed runs stay archive-first, with a held alternative only for a prerequisite-bearing thin archive or structured typed oversize/quota refusal on the same frozen record. The API publishes freshly scanned work create-only to `refs/uzi-held/<run-id>/<generation>` using the stored forge connection. Off, the API stops advertising **both** `recovery_held_publication_v1` and `recovery_held_publication_v2` and refuses new uploads/publications; existing immutable FINAL replay, exact-hold read/reconciliation, owner list/expire and cleanup remain available. Retention is the existing `UZI_RECOVERY_READY_RETENTION`, default 168 hours (7 days), from acknowledgement; persisted `expires_at` is not renewed by reuse/replay, and the owner can expire earlier with `uzi run held expire`. Retention below 1 second refuses new held FINAL; without a qualifying archive fallback, custody/source stay protected. See [terminal held publication](run-recovery.md#publishing-terminal-held-work). Accepts `true`/`on`/`1`/`yes`/`t`/`y` and `false`/`off`/`0`/`no`/`f`/`n` (case-insensitive); any other value **aborts boot**. |
| `UZI_FRESH_RESUME` | `false` (off) | Activation gate for **fresh resume** (#4628): an owner may Resume a held worker-exhaustion run on a separate persistent hosted worker from durable evidence (see [Fresh resume](run-recovery.md#fresh-resume-on-a-separate-hosted-worker)). Accepts `true`/`on`/`1`/`yes`/`t`/`y` and `false`/`off`/`0`/`no`/`f`/`n` (case-insensitive); any other value **aborts boot**. While off, the preview reports `disabled` and a start is refused; the destination worker's routes for a transfer already in flight ignore the gate, so a live claimant still finishes. **Set it to the same value on every API replica**: deploy the release with it off everywhere, then turn it on everywhere. Turning it off drains pending transfers (refused `gate_off`) on the next sweep tick; a claimed transfer still finishes or is refused on loss evidence. See [Fresh resume rollback](#fresh-resume-rollback) before rolling the binary back. |
| `WORKER_AFFINITY_GRACE` | `2m` | Own-worker grace for re-queued chats and plan cross-check children. A plan checker is pinned to its lead's worker at creation; another eligible worker of the same user may claim it after this grace (a Codex checker already claimed once stays held for its last worker, [ADR-4476](../adr/4476-codex-claim-provenance.md)). Ordinary run-lane affinity uses `WORKER_AFFINITY_CEILING` below instead. |
| `WORKER_AFFINITY_CEILING` | `2h` | Run lane analog of the grace above: a promoted or re-queued run stays pinned to the worker that already had it for as long as that worker is a live, non-draining claim target — no fixed window — and this ceiling only bounds the residual live-but-can't-serve edge case (a worker that stays alive but never picks the run back up). PRD #759 M3 raised it 30m→2h so a run parked on a provider usage limit (see [Paused on a usage limit](run-limit-wait.md)) stays pinned to its original worker for the length of a typical park, with session resume conditional on a resolvable retained session and work recovery conditional on successful capture (Docker attempt paths start a fresh session/thread); it bounds post-promotion **queue-dwell**, not the park duration itself, and stays flat rather than park-duration-aware — see [ADR-628](../adr/0628-cross-worker-resume-durability.md) D3a for why. PRD #1030 additionally holds affinity **through a worker image roll**: a cordoned/draining owner whose worker row and PVC survive keeps the pin on its parked run and resumes it on that same worker once its current work clears, instead of falling open the moment it starts draining; only a genuine **teardown** (the worker row deleted) still falls open immediately — see ADR-628's PRD #1030 amendment for the roll-vs-teardown discriminator. **Not yet wired into `docker-compose.yml`/`.env.example`** (unlike every other row in this table): setting it in `.env` on the bundled stack has no effect today, and the Go default is what actually applies. **Codex exception (issue #4476):** a Codex run that has been claimed at least once is never released to another worker by this ceiling; it stays held for the worker that last ran it (see [Codex credentials](codex-credentials.md#a-codex-run-held-for-its-last-worker) and [ADR-4476](../adr/4476-codex-claim-provenance.md)). |
| `WORKER_STALE_REQUEUE_GRACE` | `10m` | How long a run that the stale-worker sweeper requeued stays pinned to its previous worker, measured from when it went back to `queued` (issue #2705). The pin holds only while that worker's row still exists, so a worker that restarts with the same identity can reclaim its own run at once and resume from its local recovery source instead of a peer starting cold; a deleted worker row falls open immediately. While it holds, the run normally shows `waiting_worker` with a reason naming the time the pin ends and the previous worker, and no nudge is sent for it (handoff setup, vault, custody, Codex account and isolated egress lane blockers are reported instead once the run is past the queued-health threshold). The `WORKER_AFFINITY_CEILING` arm above still releases the run, and ephemeral provisioning does not count a run held by the pin as demand. `0` disables the pin (immediate takeover, the pre-#2705 behaviour); an invalid or negative value falls back to `10m`. Chat runs keep their own `WORKER_AFFINITY_GRACE`, and plan cross-check children are unaffected. Cost: a genuinely dead owner whose worker row remains delays takeover by up to this grace. Limitation: the grace and the ceiling are per queued episode, and a Codex account park followed by a promotion starts a new episode, so repeated cycles renew both and there is no global bound across them (see [ADR-628](../adr/0628-cross-worker-resume-durability.md) D3a, issue #2705 amendment). **Codex exception (issue #4476):** the lapse of this grace does not release a Codex run that has been claimed at least once to another worker; it stays held for the worker that last ran it, and the health reason for such a run is a provenance-hold reason ("held for worker NAME..." or, with no usable provenance, "held: predecessor provenance unavailable...") rather than the "waiting until" reason above, so it is not excluded from `queue.waiting` or `fleet.capacity` ([ADR-4476](../adr/4476-codex-claim-provenance.md)). |
| `WORKER_SPREAD_GRACE` | `3× WORKER_POLL_INTERVAL` (9s) | How old a queued run must be before the fleet-aware claim spread (PRD #216) stops applying to it. Below this age, a worker already holding an active run defers a fresh queued run to a live, eligible peer that is strictly less loaded and has a free slot, rather than taking a second run while that peer sits idle; the run's own affinity leg (`WORKER_AFFINITY_CEILING` above) is checked first and always wins. Past this age the run is exempt from the spread and claimable by any eligible worker — fail-open, so a run can never be stranded waiting for a peer that isn't there. |

Defaults and invalid-value handling are documented per row. Settings documented as lenient still fall back to their defaults; unknown kinds in `UZI_PREREQUISITE_CLOSURE_FORGES`, malformed `UZI_HELD_PUBLICATION`, and set-but-unparseable `UZI_AUTOSTOP_ENABLED` abort API startup (see their own rows).

### Fresh resume rollback

Fresh resume adds the `run_fresh_resumes` table and a trigger on `runs` (migration 00535; the number may be renumbered at merge). Turning `UZI_FRESH_RESUME` off is not a rollback of either.

**Binary rollback precondition.** Before starting an API binary that predates fresh resume, this query must return no rows:

```sql
SELECT 1 FROM run_fresh_resumes t JOIN runs r ON r.id = t.run_id
WHERE t.state IN ('pending','claimed') AND r.status NOT IN ('completed','failed','cancelled');
```

A row means a transfer is in flight that an older binary does not know about. Turn the gate off, wait for the sweep to drain pending transfers, and let claimed ones finish or be refused (or cancel the run), then re-run the query.

**Schema Down.** The migration's Down refuses while the same query with `t.state IN ('pending','claimed','seeded','superseded')` returns a row, because a seeded run's original worker is still excluded from taking it. Seeded rows end when the run ends. After a binary rollback with seeded rows left, the original worker's lane for that run stays stalled until the run ends. The Down also restores the earlier custody admission functions.

On the bundled stack, setting a variable in `.env` takes effect when it is wired into the `api` service's `environment:` block in `docker-compose.yml`; `WORKER_SPREAD_GRACE` is wired there. The existing exposure exceptions `WORKER_AFFINITY_CEILING`, `UZI_DISK_PRESSURE_THRESHOLD`, and `UZI_RUN_DISK_PARK_MAX` remain documented in their own rows. `UZI_PREREQUISITE_CLOSURE_FORGES` is passed through to the API with an empty default and documented in `.env.example`, so setting it in `.env` takes effect on the bundled stack.

### Milestone-scaled budgets (PRD #122 M2)

On an `issue` run whose plan carries a milestone breakdown approved at the plan
gate (see [`prds/done/122-milestone-structured-runs.md`](../prds/done/122-milestone-structured-runs.md),
Decisions 5 and 5b), `RUN_MAX_ITERATIONS` and `RUN_TIMEOUT` above are the **base**
values a per-run budget scales from, not the budget itself. A plan may store up to
50 milestones, but only the first **12** count toward this scaling — the count used
below is always `min(n, 12)`.

A run whose plan carries **zero or one** milestone uses the base
`RUN_MAX_ITERATIONS` (5 turns) and `RUN_TIMEOUT` (6h), except a large-repo run
(`size_class = l`): its floor is 5 times the base iterations (25 turns) and
`min(RUN_TIMEOUT × 5, RUN_WALL_CEILING)` wall time (24h on the defaults).

For a plan with `n` frozen milestones, the effective budget is:

- **Iteration ceiling** = `RUN_MAX_ITERATIONS × min(n, 12)` — at most 60 turns on
  the defaults.
- **Wall clock** = `min(RUN_TIMEOUT × min(n, 12), RUN_WALL_CEILING)` (at most 24h on the
  defaults), a server-enforced ceiling that holds regardless of how many milestones
  the plan carries.

Both numbers are derived **server-side, once, at plan-approval (freeze) time**,
from the count of milestones actually frozen onto that run's row — not from
anything a worker reports afterward, so a worker cannot grant itself a larger
budget by claiming more milestones later. The iteration ceiling is shipped to the
worker in the claim payload and enforced the same way `RUN_MAX_ITERATIONS` always
was; the wall clock is enforced the same way `RUN_TIMEOUT` always was — by the
sweeper — except checked against this **per-run effective timeout** instead of a
single global cutoff, so a scaled run does not park at the plain
`RUN_TIMEOUT` value.

`RUN_IDLE_TIMEOUT` takes no part in any of this and is unchanged: it remains the
real stall detector no matter how large the scaled iteration or wall-clock budget
gets. The near-timeout health flag stays proportional to the effective budget;
`needs_attention` and idle detection continue to flag stalled work before the larger
wall budget is exhausted. A longer wall budget can still spend more tokens on a
run that keeps producing activity. Operators who relied on the previous defaults
can explicitly set `RUN_TIMEOUT=2h`, `RUN_WALL_CEILING=8h`, and `RUN_MAX_REQUEUES=1`;
a job created without `wall_seconds` then gets 8h (the ceiling), not the old `RUN_TIMEOUT` fallback.
The chart inherits these server defaults unless `api.config` overrides them;
the render-test fixture's explicit `RUN_TIMEOUT=6h` is already aligned.

Operators can re-run the read-only [budget measurement query](../scripts/run-budget-measurement.sql)
over the latest 200 runs. It separates extensions from current exhausted parks,
includes censored observations, and reports completed issue-run percentiles by
milestone count, harness, repository size, and model. Historical parks cannot be
reconstructed after resume because no durable park event is stored.

**A parked run's disk cost.** `limit_wait`, `recovery_wait` and owner-requested
`paused` runs retain their skills plugin directory and per-run SDK home for
same-worker session resume, plus recovery refs in the shared bare repository.
The runner clone is normally removed after capture. A failed recovery capture
also retains its source clone until capture succeeds or a terminal outcome is
acknowledged. One SDK home was measured holding 167.3 MB of Go module cache
(see `UZI_HOME_RECLAIM` below); this is an example, not an upper bound.

Each Claude CLI start also prepares `<HOME>/.uzi-claude-config` (the CLI's config
directory, see [Run variables](run-env-vars.md)). Anything unexpected found at that
path, or a broken `.claude`, is renamed aside as `.uzi-claude-config.stale-*` or
`.claude.stale-*` and rebuilt, so a planted entry needs no operator action. When
space matters, remove those aside copies under `agent-home/`; a reclaimed HOME takes
its own with it. Some cases refuse the start instead: the run or chat then fails with
"Claude CLI config directory could not be prepared by the worker" or "Claude CLI
config directory refused: <reason>". Check, by class: the data volume is writable
(the rename aside failed); the home directory is worker-owned and its parent's modes
match the layout `agent/templates/entrypoint.sh` creates (a boundary refusal); for a
transient failure under load, start again. A directory that keeps changing, or a
second failure preparing the transcript directories, also refuses the start.

Size storage for shared repositories plus active clones, all retained
plugin/HOME directories, pending-capture clones and operating headroom. A
Codex run's clone is a full object copy, not a `--shared` borrow: it is
dissociated from the worker bare at seed (see
[Proc hardening](proc-hardening.md)), so it carries every branch the bare had
already mirrored at first clone, not just the objects the run itself
touches. Size for that when Codex runs are part of your workload mix. Measure the
high-water size of those directories under your workloads and multiply by
your chosen operational allowance for concurrent retained runs.
Monitor both retained-run count and free bytes/inodes, and alert before that
allowance or storage headroom is exhausted. Expand storage or explicitly
cancel unwanted runs; do not delete nonterminal recovery state to reclaim space.

There is **no built-in hard bound on the number of parked runs per worker**:
parks release execution slots, so worker concurrency does not bound retained
directories. `RUN_LIMIT_MAX_WAITS` limits cycles for one usage-limited run, not
concurrent parked runs. Empty-turn/resumed-gate recovery and owner pauses have no
lifetime cap. Typed provider recovery has an elapsed retry-streak bound,
but its owner hold retains storage without an expiry; backoff limits retry
frequency, not disk use. Do not treat either value as a
fleet capacity bound. These cleanup and capacity distinctions were verified
against runner cleanup and the recovery lifecycle on 2026-09-08.

**The two caps are asymmetric on purpose, and there is no env spelling that removes the park ceiling.** `RUN_LIMIT_MAX_WAITS=0` is honored and means "never park" — a legitimate policy choice an operator may zero away. `RUN_LIMIT_MAX_PARK=0` is not honored: it silently falls back to `192h` (see its own row), because it is a security bound rather than a policy knob, and a bound with an off switch is not a bound.

`config.Load` also parses `WORKER_HEARTBEAT_INTERVAL` and `WORKER_POLL_INTERVAL` into the server's `Config` struct. The api reads its copy of `WORKER_HEARTBEAT_INTERVAL` for the active-run snapshot freshness fences (`WORKER_HEARTBEAT_STALE` plus one interval) and the [run health](run-health.md#what-the-flags-mean) undelivered-outcome threshold (4 intervals); the stale-worker sweeper itself acts on `WORKER_HEARTBEAT_STALE`. `WORKER_POLL_INTERVAL` now has one API-side use: its parsed value is the multiplier `WORKER_SPREAD_GRACE` defaults from (`3×`, see the row above) — otherwise it, too, is not a server knob despite being parsed here. The values that actually matter for pacing the worker's own poll loop are the **worker's own copy** of these same-named variables, consumed by the `agent` binary and wired to the `agent` compose service; see the Worker container table below.

### Task checkpoint rollout and rollback

Upgrade the API before enrolling tasks with workers advertising
`task_checkpoint_coordinates_v1`. Enrollment is a fresh compatible claim's
immutable server snapshot; existing active legacy tasks are not converted.
Old workers receive no task coordinate descriptor and cannot claim or readopt
enrolled tasks. Invalid lineage remains unsupported.

**Rolling back to an old API can reduce availability.** Database guards can
stall queue-head claims or reject a whole readoption batch containing an
enrolled task, including otherwise compatible peers in that batch. Roll forward
to a compatible API to restore progress. Capability overrides cannot bypass
coordinate compatibility or these database guards.

Migration 00352's schema Down refuses while enrolled rows exist, including
terminal rows, and requires READ COMMITTED isolation. Do not clear frozen
descriptors to force a downgrade. Keep the compatible schema/API and preserve
custody while resolving the incident. See [ADR-3343](../adr/3343-task-checkpoint-coordinates.md)
for the rollout boundary and [task checkpoint recovery](./run-recovery.md#task-checkpoint-recovery)
for publication evidence.

### Checkpoints: two tiers (PRD #122 M8, PRD #267)

A run's committed work is published to origin (`refs/uzi-checkpoints/<checkpoint-key>`, credential-free — the worker never `git push`es; a pack is brokered through the api) on two independent triggers, so a different worker that later re-claims the run can recover it (`seededFrom: "checkpoint"`) instead of redoing it (a Codex run that has been claimed at least once is re-claimed only by the worker that last ran it, [ADR-4476](../adr/4476-codex-claim-provenance.md)):

1. **Milestone-cooperative.** When the lead signals a completed milestone, the worker reaps the agent tree, fetches the committed work back, and publishes it to origin. This is the original mechanism (PRD #122 M6/M8) and applies to the existing issue-only milestone policy; task checkpoint enrollment does not make task runs milestone-eligible.
2. **Time-gated iteration boundary** (PRD #267). Every iteration boundary the lead does *not* cooperatively checkpoint already fetches committed work back locally without reaping (so a backgrounded process the lead is using, e.g. a dev server, survives). That fallback now *also* publishes to origin — without reaping — once `CHECKPOINT_INTERVAL` has elapsed since the last logical origin publish attempt, provided the branch tip has moved. This bounds worst-case data loss from a worker-disk loss to roughly one `CHECKPOINT_INTERVAL` of committed work, instead of a whole milestone's worth on a long first milestone where nothing has reached origin yet.

Only **committed** work is captured either way — a checkpoint fetches back commits, not the dirty working tree, so uncommitted changes are not protected by either tier. Cross-worker recovery uses the same `refs/uzi-checkpoints/<checkpoint-key>` mirror for both. Dirty work requires the separate verified recovery-capture overlay path. Keys remain exactly `agent/issue-<iid>` and `uzi/self-improve/<run-id>` for existing issue and self-improvement runs; a prompt run uses `uzi/prompt-<run-id>`; an enrolled task uses `uzi/task/<its-own-run-id>`, independently of its validated root's work branch. See [task checkpoint recovery](./run-recovery.md#task-checkpoint-recovery).

**Checkpoint HTTP retries (issue #296).** Each logical checkpoint publish makes at most three HTTP requests total, retrying only explicit numeric HTTP 500–599 after 250ms and 1000ms. Any supplied caller deadline or abort signal is shared across attempts. Once the initial pack is prepared, the HTTP attempts and retry backoffs share one 480 s publish allowance that retries never renew, even when a caller supplies no outer signal. Each retry opens a fresh producer stream for the fixed original source, candidate and floor after rechecking ownership, scratch/floor safety and the remediation hold; the abandoned producer is explicitly cancelled and settled before replay. HTTP 4xx, nonconfirming 2xx, skips, local errors, transport exceptions and aborts are not retried. The `CHECKPOINT_INTERVAL` gate (default `20m`) measures logical operations, not these internal requests. A confirming ACK also requires producer exit zero; ambiguous attempts remain available for later overlay chaining. Intermediate 5xx responses appear in numeric operator retry logs; a continuing 5xx failure reaches the deduped feed only after the third request. A successful retry emits one positive “checkpoint publishing recovered — published to origin” feed line even when no earlier failure was recorded there. These retries do not guarantee durability for divergent heads or resolve the cause of production HTTP 500 responses.

**Mid-turn tick (issue #1597).** Both tiers above fire only at a turn boundary, so a single very long turn — the case this closes — could previously commit real work and reach no checkpoint at all until the turn ended. A repeating mid-turn tick, `CHECKPOINT_TICK_INTERVAL` (default `5m`; `0` disables it), fetches the runner clone's committed work back into the worker's bare repository at most once per tick, when the branch tip has moved and the clone is not busy, and publishes it to origin through the same credential-free broker once the branch tip differs from the last confirmed published tip and `CHECKPOINT_INTERVAL` has elapsed since the last publish attempt, not the last success — the same publish cadence as the iteration-boundary tier, just triggered without waiting for the turn to end. Worst-case loss is therefore roughly `CHECKPOINT_INTERVAL` plus one tick interval, as a best-effort bound rather than a guarantee: it holds only while the tick actually runs (the clone is not git-busy and no retained bare lock remains), the scan is trusted and finding-free, and the broker accepts the publish, so sink reachability alone does not provide it — a lingering git-busy marker defers the tick indefinitely, a finding or untrusted scan keeps that tick's work on worker-local storage (#1964 also holds remembered findings at the upload seam within the current flight; for unenrolled flights, that memory does not survive reclaim), and the tick starts a failed publish's next logical operation at most once per `CHECKPOINT_INTERVAL` (each operation may make up to three HTTP requests); there is no durability claim while every sink is down, and a fetch-back with no successful remote publish is never reported as durable. A per-flight sink gate serializes the tick against every other path that moves the run's durable state (checkpoint closure, pause/wall/completion-hold parks, credential switch). A metadata-only git-busy probe (one non-blocking open of `.git`, then `lstat` of each marker; no git child) skips the tick whenever one of a fixed set of git lock files or merge/rebase/cherry-pick/revert markers is present in the runner clone, or its gitdir is unreadable, regardless of age. Scanning covers every checkpoint publish that goes through the checkpoint body without an overlay context — the mid-turn tick, the time-gated iteration-boundary tier, and milestone publishes on non-GitHub forges — over the pinned commit range being packed, minus content already public, before that range ever reaches origin; a finding or an untrusted scan skips the remote publish and keeps only the local fetch-back. On a Codex run such an overlay-less (non-GitHub) milestone publish is instead deferred (`scan_deferred`) rather than scanned inside the boundary permit. For unenrolled flights, the park/shutdown/pause/capture checkpoint publishes and GitHub milestone (`reap:true`) publishes retain their unscanned policy — a GitHub milestone carries an overlay context and, when the #1964 hold permits publication, publishes unscanned, whether or not an overlay commit is actually built. Enrolled attempt-bound sources require the additional proofs described below.

**Done checkpoint budgets (issue #3123).** Explicit reaped Codex `done_checkpoint` calls with `executor.safety` use an absolute 60 s cooperative soft allowance and 90 s hard allowance, starting before sink-gate admission, preliminary reads, queue admission, reconciliation, quiescence and action. Commands share the remaining time. The initial checkpoint and the existing fresh advisory snapshot request each get one allowance, so together they may approach 180 s. A soft stop skips optional publication after owned work settles; local import alone does not establish origin durability. Milestones retain 10 s soft / 30 s hard budgets (#3304): the pre-import bare-lock wait can be cancelled; started import, preservation and in-import stage cleanup stay hard-only. After the import settles and retained-head notices are emitted, ownership readback, steering and bridge reads can stop cooperatively, even without new work to publish. A started bridge adoption stays hard-only through the tracking update, ownership readback and checkpoint-floor advancement. A clean stop reports `soft_deadline` and milestone progress without claiming publication or origin durability; the next checkpoint, park or finalize re-evaluates the skipped work. Successful-import cleanup checks the tracking ref before scanning owed inventory, but its checked ref read and stage deletion can still exhaust the hard boundary. Repeated skips leave work local and unpublished; Docker pod replacement can still lose it (#3153). Code-head reads for the advisory code snapshot (#3304) settle at the soft or hard stop instead of waiting on the code-head path's generic 600 s read timer (the prompt-run changed-files read), which is retired once the boundary stops; a clean soft stop or ordinary failure still gives `snapshot_failed`, and the done body's soft stop still ends the attempt `soft_stop`. The phase reports `checkpoint-code-head-runner-tip`, `-tracking`, `-default-tip`, `-pin` and `-changed-files`. The hard-stop settlement and timer retirement also apply in other boundary scopes such as the mid-turn tick. Shared Claude and non-reaped paths otherwise keep these budgets unchanged; finalize independently imports work under its existing guards and separate 50-minute boundary.

An unavailable advisory snapshot gets the [existing single fresh request](./cross-check.md#owner-guidance-and-repository-instructions) for the retained exact candidate, or the successfully settled normal completion-record callback's head if the initial head was unreadable. A null or moved candidate is `snapshot_failed`, with no fresh-head substitution. Ordinary failure and a clean soft stop disclose SHA-free incomplete evidence. This adds no model turn, completion attempt, checker invocation or repair rerun; finalize is not the snapshot retry.

Git masks cooperative stopping across its ownership mutation through committed receipt readback, then honors the stop after settlement. Hard/authority fences remain; awaited filesystem writes/fsync cannot be interrupted. A soft stop may retain one private stage per attempt, without sweep, deletion or receipt-adoption authority. Only a proven clean soft stop avoids registry poisoning; credential/lifecycle faults, `refresh_unknown`, uncertain operations, hard expiry and unsafe cleanup remain authoritative. Shutdown stops active and queued done attempts across runs and blocks fresh snapshots, while keeping the original absolute shutdown grace (15 s default). Critical storage settlement is unbounded and unsafe cleanup can consume that grace, retaining source and custody on failure. These allowances add no general scheduler, hard storage deadline or ephemeral-storage crash guarantee. Fixed sink/substep, duration and outcome diagnostics contain no remote content or credentials. The reported 28.3 s suboperation and 32-minute finalize were not reproduced or diagnosed; the issue reported combined sink timings, not hosted acceptance.

**Worker shutdown result (issue #4066).** After the first SIGTERM/SIGINT, or when the worker stops on its own, the worker joins its own already-authorized authority settlements (in-flight producers, Git children and pin continuations, open transactions and their inline applies), then seals new authority transactions and drains what is queued. It logs one `worker_shutdown_result` line within 35 s, measured from the first signal (or from barrier entry when no signal came): `result` is `drained` or `incomplete`, with fixed `reasons`, `counts`, at most 16 `operations` ids, `elapsed_ms` and `budget_ms`, and no paths, footprints or error text. `incomplete` exits 1 and never certifies anything: any unresolved record keeps its protections (a successor still refuses it), while a write already started may still complete after the diagnostic, and `incomplete` can also occur with no enrolled operation; the deadline reports but never cancels a join, and the process exits only when the join completes or it is killed. The 15 s publication grace above is unchanged. Compose sets the agent's `stop_grace_period: 40s` and hosted worker pods render `terminationGracePeriodSeconds: 40` (see [Hosted workers](./hosted-workers.md#pod-shutdown-grace)). Durable means the settlement slot's write and directory sync returned; the proofs cover process crashes only, and power loss is not re-proven. An unresolved record is still refused indefinitely and there is no generic force-clear; the guarded operator discard remains the only takeover ([ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md)). Hosted or compose end-to-end acceptance is pending.

A bare-repository mutation refused because of an unresolved earlier record logs one `bare_slot_refusal` warning per operation per process (capped at 256 operations) with the operation id, a classified `deletion_class`, `subject_run`, `generation`, slot epoch, pending status and kind, `self_owned`, `local_settlement`, `actor` (always `unknown`) and a digest when the footprint did not parse; it never logs a path or footprint text, and a logging failure never changes the refusal.

**Actual graceful-shutdown capture (issue #3101).** The actual `execute()` graceful-shutdown durability sink has a typed exception to the Codex execution lifecycle's shutdown abort: execution stays aborted while one logical bounded credential release/refresh, proof, WIP capture, publication and unwind share the original absolute grace's remaining time. This is a credentialed path, with no credential-free fallback or poisoned-registry revival; other shutdown-labelled reconciliation sinks keep their lifecycle checks and disposal is unchanged. Already-delivered terminal stops, claim fencing and credential switches block admission. An owner `stop` that requests normal finish leaves shutdown preservation eligible. Effective revocation, claim/credential authorization and deadlines still apply, with no control-observation loop or polling during grace. Only a late remote owner cancellation after successful reconciliation may still permit bounded broker publication for the still-bound same claim generation through [PRD #1810's terminal route](../prds/done/1810-retain-failed-run-checkpoint-ref.md), consistent with #3030. Terminal cancellation still refuses credential release/refresh on the server; a pending queued cancellation is not itself that terminal refusal.

Shutdown WIP capture makes a bounded best-effort attempt to include dirty and untracked work before fetch-back. This does not extend the ordinary tiers' committed-only coverage or guarantee ignored files, bytes written after proof/capture or work from late writers. Quiescence/completion proofs, missing-source refusal, the [#1036 post-reap workflow overlay](../adr/1036-checkpoint-workflow-overlay.md) and existing secret/remediation and workflow guards still apply. D3's credential-free settle after a typed deferral is unchanged; see [ADR-1766](../adr/1766-codex-vault-lock-park.md#amendment-3101-actual-graceful-shutdown-durability). The separate episode failure remains unsolved; this exception changes no retention, deletion, drain, recovery framework or episode journal.

**Remembered-finding upload hold (issue #1964).** For unenrolled flights, checkpoint uploads — usage-limit park, shutdown, pause, credentialed or credential-free recovery, credential switch, completion-hold/wall park, and checkpoint-body publishes with overlays or pinned ranges — are held by #1964 while the current flight has nonempty known or blocked findings, overflow, or a retained flagged SHA in the actual candidate's ancestry. Unknown ancestry or a git error holds the upload too. After a finding has ever been known, boundary (`reap:true`) publishes additionally require the source tip to match the last trusted clean tip; `reap:false` retains its exemption from that equality check. The guard checks the actual overlay candidate before `pack-objects`, so a held upload starts neither a pack producer nor a remote attempt. Local captures still run and are verified, but provide no origin durability on a hold. A fresh pause whose upload is held fails and the run continues; the already-durable pause shortcut is unchanged.

**Enrolled remediation sources.** The worker persists flagged commits, displaced heads and excluded roots for the attempt-bound sources enrolled under [ADR-1296's source-selection amendment](../adr/1296-durable-run-recovery.md#amendment-2026-11-02--durable-remediation-source-selection). Fresh consumers independently confirm source identity, attempt ledger, tracking ownership and journal readback after syncing both config and directory. Trusted merge-aware history scans and checks of the actual candidate and required floors precede execution, publication bridges, packing, pushing and replay. Unknown or unavailable proof holds the operation; a conflicting required floor is not removed. Selecting clean execution history grants no publication, archive-closure, FINAL, release or ACK authority over the retained coverage envelope. Enrolled retirement, reanchor and unproven metadata rebind refuse; a successful path is unimplemented and needs a reviewed authority design. The worker manages these records without a new configuration knob or user action.

**Flagged-commit log line (issue #4918).** Each time the worker persists at least one flagged commit to the remediation record, it writes one `remediation flagged commits persisted` line to the worker's run log, never the activity feed. It carries `run_id`, a `call_site` from a closed set (`launch_scan`, `checkpoint_scan`, `midrun_gate`, `preexit_gate`, `bridge_preflight`, `bridge_tracking`, `finalize_push`, `checkpoint_hold`, `checkpoint_pack`, `adoption_callback`) and up to 20 findings, each only the detector, rule id, the variable name when one applies, the 12-character commit and how the commit was attributed. It carries no path and no value, and a latch kept only in memory writes no line. Nothing reads it for a decision. The hold's reason and finding appear on the [activity feed](./run-health.md#publication-withheld) and, for an adoption-refusal park, to the run owner ([What held the adoption](./run-recovery-wait.md#retained-recovery-adoption-failed)).

**Retained recovery refusals (issue #3747).** Coverage wrappers with missing or unverified `restoreSource`, and divergent marker-free coverage without verified remediation evidence, refuse before successor creation even outside enrolled remediation. Local work, pins and custody remain retained. Legacy source-less wrappers that previously reached the required-base check now refuse earlier. An owner-held `retained_recovery_adoption_failed` park for a failed adoption requires the existing API feature, persisted blocker, ownership and quiescence proofs, and a fresh owned grant to retry; unsupported cases retain the existing fallback. The issue #4058 hold for a predecessor's remediation record uses the same cause with only the API feature and a current claim generation, because nothing is touched or adopted. The issue #3644 hold for an independent-restore predecessor this release does not support (canonical, hosted or no boundary record) also uses the same cause with only the API feature, a current claim generation and an acknowledged first `running` report; no adoption was attempted, no blocker is persisted and no quiescence is proven. Without the API feature the claim stops nonterminally and server charging applies.

**Explicit residual boundaries.** For unenrolled flights, the sinks described above as unscanned remain **UNSCANNED**; #1964 itself added no scan. Unknown, never-flagged content and workflow tree content copied from non-parent commits remain outside remembered-SHA ancestry containment. Unenrolled remediation memory is process-local `RunFlight` state and is lost on reclaim or a new flight, including same-worker reclaim. Local commits can survive on the same worker; a later unscanned publish before another finding is recorded may ship the previously flagged content. Persisting that unenrolled memory and mandatory resume scanning remain separate work. The enrolled exception does not change repository-wide scan policy or remediate already-published content. Private local capture, archive upload and export remain available under their existing guards; retained private bytes do not establish publication or release authority.

Neither `CHECKPOINT_TICK_INTERVAL` nor `CHECKPOINT_INTERVAL` is exposed via the Helm chart or the controller, so hosted workers run the defaults. See [ADR-1597](../adr/1597-midturn-checkpoint-durability.md) for the full design, including the scan's size caps, merge-commit handling, and the Codex-permit deferral.

### Worker container (`agent`)

Set on the `agent` compose service (profile `agent`) or on a standalone `docker run` — see [worker-setup.md](worker-setup.md).

| Var | Default | Notes |
|---|---|---|
| `UZI_API_URL` | — (required) | Base URL the worker uses to reach `api`. The bundled compose profile sets `http://api:8080` (the compose network); a remote/standalone worker points this at wherever `api` is actually reachable. |
| `UZI_WORKER_TOKEN` | — (required, unless `_FILE` is set) | The join token from Settings → Workers, sent as a Bearer credential on every worker call. |
| `UZI_WORKER_TOKEN_FILE` | — (optional, preferred) | Path to a file containing the join token; the worker reads it once at startup. The bundled compose profile mounts it as a read-only compose file secret at `/run/secrets/worker_token`, which the root-started entrypoint forces to `0400 worker`-owned so the cap-less `runner` uid cannot read it (PRD #51; a restricted-namespace non-root single-uid start runs without the split — the PRD #58 posture); the post-read unlink no-ops on the read-only mount, so the file persists and the uid boundary — not removal — is the close. Takes precedence over `UZI_WORKER_TOKEN` when set. Keeps the token out of every process's `/proc/<pid>/environ`; see [proc-hardening.md](proc-hardening.md). A hosted worker's controller sets it; on OpenShift the Secret mounts elsewhere (`workers.secretMountPath`, see [openshift.md](openshift.md)) and the entrypoint's ownership check and the guardrails follow this path. |
| `UZI_DATA_DIR` | `/data` | Persistent storage: the bare-clone cache, per-run git worktrees, and the pinned Claude Agent SDK session directory. Must be a durable volume for resume-after-restart to work. In the bundled compose profile this is **hardcoded** to `/data` (matching the `agentdata` volume mount), not read from `.env`; it's only a real knob for a standalone `docker run` or a compose override. One worker per data directory: the worker takes an exclusive lock under `<dataDir>/.uzi-authority` at startup and refuses to start when another worker holds it, when util-linux `flock` or a procfs descriptor path is missing, when the volume is not local ext4 or XFS, or when the path is not absolute and normalized (no trailing slash, `.`/`..` segment or final-component symlink). A path reached through a symlinked parent or an alias starts the worker, but every protected source operation (admission, publication, retirement) is refused until it is the canonical real path. The per-transaction authority lock `<dataDir>/.uzi-authority/authority.lock` (a separate lock from that startup lock, which the worker holds for its whole lifetime) is also held across a recovery capture cycle, including its bundle upload, so a slow upload can make other runs' bounded authority waits expire (see [What an operator must provide](run-recovery.md#completed-sources-after-a-worker-restart), item 6). See [Completed sources after a worker restart](run-recovery.md#completed-sources-after-a-worker-restart). |
| `UZI_RECOVERY_DECODED_LIMIT_BYTES` | `8589934592` (8 GiB) | Cumulative delivered decoded object-content limit per recovery operation; nested operations share the counter and verified objects are deduplicated per bare identity within that operation. Positive decimal bytes, fixed ceiling `68719476736` (64 GiB); invalid values reject worker startup. Parsed once; restart required. Worker/operator setting, not a RAM limit. Bundled hosted Helm chart and docker-compose do not expose it yet and use the default. See [Recovery decoded-history limit](#recovery-decoded-history-limit). |
| `UZI_WORKER_NAME` | container hostname | Display name shown in Settings → Workers / Admin. |
| `UZI_AGENT_VERSION` | — (baked into the image at build) | The release this worker image was built from. CI's `publish:agent` stamps it from the release tag as `<release>+g<short-sha>` and the templates bake it into image `ENV` with a leading `v` stripped. It therefore matches the worker image tag (`workers.image.tag`, independent of `appVersion` since ADR-422) **up to the `+g…` build metadata**: a worker on the `0.11.7` image reports `0.11.7+g1a2b3c4`, not `0.11.7`. The suffix names the commit the image was built from, and SemVer excludes build metadata from precedence, so every version comparison still treats the two as the same release — but the strings differ, which is expected and not a sign that the wrong image is deployed. Reported **at register only** — the api discards the `version` a heartbeat carries and never reads the `X-Client-Version` header, so a running worker's stored value does not change until it re-registers. Unset on a locally built or MR-validation image, and deliberately so: the worker then reports no version at all (`-` in `uzi worker list`) rather than a placeholder a version comparison could not tell apart from a real report. Shown in Settings → Workers and `uzi worker list`. |
| `UZI_EXECUTOR` | `sdk` | `sdk` runs real Claude Agent SDK turns (the product path); `stub` is a no-AI executor the project's own tests use — leave at `sdk` for real use. |
| `UZI_STUB_PLAN_GATE` | `false` | Only meaningful with `UZI_EXECUTOR=stub`: makes the stub drive the M4 plan-approval gate before committing, instead of committing immediately. Test/harness use only. |
| `WORKER_HEARTBEAT_INTERVAL` | `15s` | How often the worker posts a heartbeat. |
| `WORKER_POLL_INTERVAL` | `3s` | How often an idle worker asks the server for a run to claim. |
| `WORKER_MESSAGE_BATCH_INTERVAL` | `500ms` | How long the worker accumulates SDK output before a batched `POST .../messages` call. |
| `WORKER_HTTP_TIMEOUT` | `30s` | Per-request timeout on the worker's own control-plane HTTP calls to `api`. Checkpoint publish does not use this timeout: it has its own fixed 480 s allowance, shared across its retries. |
| `WORKER_PLAN_APPROVAL_TIMEOUT` | `24h` | How long a run may sit at `awaiting_approval` before the worker expires it: an unanswered ordinary plan gate (forced cross-check and semantic human gates included) ends the run **cancelled** with reason `plan approval timed out`, not failed. The worker sends a typed `plan_approval_expired` report (api feature `plan_approval_expiry_v1`) and the server decides in one transaction: an approve or revise committed first wins, and an owner reject or cancel already recorded keeps its own outcome. If the server answers that a verdict is pending (or an owner verdict is already recorded), the worker keeps waiting, re-sends the expiry every 2 minutes and honours the verdict if it arrives, for up to 30 minutes. If the expiry is refused for good, its outcome is uncertain, or that 30-minute bound passes, the worker stops its flight without a terminal report and keeps the source and custody: if the run is still at the gate, a later claim re-presents it with a fresh deadline (once its automatic requeue budget, `RUN_MAX_REQUEUES`, is spent, it instead parks at owner-only `recovery_wait` for an owner Resume, or fails `worker_lost` with no recorded recovery evidence or custody); if the expiry did commit, the run is already cancelled. The expiry still fails the run, as before, against an api without `plan_approval_expiry_v1`, on a claim without input receipts, and on a witnessed (recovery) gate. The retained same-gate handoff deadline is separate: it is a custody stop that keeps the hold and work for the next reclaim. Generous so a human has time, finite so an abandoned plan never pins its slot indefinitely — at the default cap of 1 (`WORKER_MAX_CONCURRENT_RUNS`) that means its whole run lane; chat and dedicated cross-check slots remain separate. |
| `WORKER_CROSS_CHECK_SLOTS` | `1` | Concurrent plan checker slots, separate from run and chat capacity. Integer range 0–16; invalid agent values fall back to 1. Registration rejects out-of-range advertised values. Zero is registered but disables `cross_check_lane_v1` advertisement and polling; it cannot use legacy run-slot fallback. Compose exposes the same variable. Shared memory/isolation caveats: [Cross-check slots](./worker-setup.md#cross-check-slots). |
| `WORKER_MAX_CONCURRENT_RUNS` | `1` | How many run-lane runs this worker executes concurrently, each in its own slot; advertised at registration for run capacity in Settings → Workers. The worker bounds its pool; the API also uses this cap for legacy plan-check admission. Honored above a soft ceiling of 8 but warned at boot. See [worker-setup.md](worker-setup.md#concurrent-runs) for sizing guidance and the residuals of raising it. |
| `CHECKPOINT_INTERVAL` | `20m` | Minimum time between the time-gated iteration-boundary checkpoint's logical origin publish attempts (PRD #267 — see [Checkpoints: two tiers](#checkpoints-two-tiers-prd-122-m8-prd-267) above); only fires when the branch tip differs from the last *confirmed* published tip, and the interval is measured from the last publish *attempt*, not the last success, so a persistent broker failure starts a new logical operation at most once per interval, with up to three HTTP requests within that operation. `0` disables the time-gated path, restoring milestone-only checkpoint behaviour. Only committed work is captured — a lead that doesn't commit isn't protected by a shorter interval. Also gates the mid-turn tick's origin publish (issue #1597) — the tick itself runs on `CHECKPOINT_TICK_INTERVAL`, but still only starts a logical publish once this interval has elapsed. Setting this to `0` keeps that normal publish gate permanently closed: with a nonzero `CHECKPOINT_TICK_INTERVAL` the mid-turn tick still fetches the runner clone's committed work back into the worker's bare repository, but never publishes it to origin. The one exception is an owed `scan_deferred` publish (a milestone publish deferred out of a Codex permit), which bypasses the gate once regardless of this setting; after that attempt the normal gate governs retries again. Not exposed via the Helm chart or the controller — hosted workers run the default. |
| `CHECKPOINT_TICK_INTERVAL` | `5m` | How often the mid-turn checkpoint tick (issue #1597 — see [Checkpoints: two tiers](#checkpoints-two-tiers-prd-122-m8-prd-267) above) fetches the runner clone's committed work back into the worker's bare repository while a turn is still in progress. `0` disables the mid-turn tick's fetch-back and origin publish, so checkpoints happen only at turn boundaries again (milestone and iteration-boundary, still secret-scanned when overlay-less); a non-GitHub Codex milestone's deferred (`scan_deferred`) scan+publish then runs right after the permit ends, before the milestone checkpoint returns, instead of waiting for the next iteration boundary. Otherwise, a fetch-back happens at most once per tick, when the branch tip has moved and the clone is not busy; an origin publish still additionally requires `CHECKPOINT_INTERVAL` to have elapsed and the branch tip to differ from the last confirmed published tip. With `CHECKPOINT_INTERVAL=0` the fetch-back keeps running on this interval, but the origin publish never happens except for an owed `scan_deferred` publish, which bypasses the closed gate once. Not exposed via the Helm chart or the controller — hosted workers run the default. |
| `WORKER_TRANSIENT_TRIP_MS` | `10m` (matches the batcher's built-in trip window) | How long an unbroken run of transient api-message failures may last before the batcher stops flushing to the network and starts spilling to the [message outbox](worker-setup.md#message-outbox) instead of tripping the run. Overridable so an e2e outage phase doesn't have to wait ten real minutes for the real default (PRD #1391 M2). |
| `WORKER_OUTBOX_RUN_MAX_BYTES` | `64 MiB` | Per-run byte quota for the [message outbox](worker-setup.md#message-outbox). Before a segment write would exceed it, the run's oldest segment is replaced by one compact range record instead (PRD #1391 M1). |
| `WORKER_OUTBOX_MAX_BYTES` | `512 MiB` | Worker-total byte quota across every run's outbox. When it binds, the globally-oldest segment across all runs is evicted to a range record the same way (PRD #1391 M1). |
| `WORKER_OUTBOX_SPILL_BUFFER_BYTES` | `2 MiB` | Hard cap on the batcher's in-memory buffer **while spilled** to the outbox. A message past the cap is dropped and folded into a compact range record the next spill flush writes durably, so a spilled batcher can never grow memory without bound; replay expands a range record into one gap marker per missing seq, so the stream stays contiguous (PRD #1391 M2). |
| `WORKER_OUTBOX_RETENTION` | `7d` | How long a fully-drained run's outbox subtree is kept before the retention sweep age-deletes it. Only a run whose records are all retired is eligible; a run with undrained segments is never removed by retention (PRD #1391 M1). |
| `WORKER_OUTBOX_TERMINAL_MAX_BYTES` | `1.25 MiB` | Per-field cap the terminal canonicaliser enforces on each optional string of a journaled `completed`/`failed` report (not a whole-report bound), applied identically before the first send and to the journal so first-send and replay stay byte-identical. It sits above the 1 MiB preserved patch a report can carry: the preserved patch is truncated rune-safely at a line boundary with a marker, and every other oversized optional field is dropped whole — so no value is ever byte-cut mid-token and a secret can never leak as an unrecognisable prefix past the api's scrubber (PRD #1391 Run B M3). |
| `WORKER_OUTBOX_RESERVE_TERMINALS` | `4` | How many terminal-sized journals (`WORKER_OUTBOX_TERMINAL_MAX_BYTES` each, plus per-record overhead — about 5.25 MiB at the defaults) the outbox's physical reserve is sized to always have room for, so a terminal outcome can still be journaled crash-safely on a full volume. A terminal past the reserve is sent unjournaled as it always was before this feature existed — logged and counted, never silently lost (PRD #1391 Run B M3). |
| `UZI_HOME_RECLAIM` | `true` | One-off startup sweep (PRD #108 M6) that reclaims `agent-home/<runId>` directories stranded by an older worker image's cleanup — a `0555`-mode Go module cache subtree that plain `fs.rm` could not remove (167.3 MB measured for one run). Deletes a directory only when the api positively reports its run **terminal** (`completed`/`failed`/`cancelled`); every other outcome — non-terminal, a could-not-ask (api down/5xx/timeout), or a 404 (the run row is already gone) — skips without deleting. The sweep bails after 3 consecutive could-not-ask failures (a 404 does not count and resets that streak) and is bounded by a 500-directory / 60s wall-clock budget per boot, so a hanging api cannot turn cleanup into hours of blocked startup; a later boot resumes where the last one stopped. `false`/`0` disables the sweep entirely — a destructive startup pass an operator cannot turn off is a bad thing to ship even with its guards right. |
| `UZI_LOG_LEVEL` | `info` | Worker log verbosity: `debug`/`info`/`warn`/`error`. At `debug` the worker also writes every raw run event (each `tool_use`, `tool_result`, status, etc.) to its stdout as it is emitted, so `docker logs uzi-agent-1` becomes the full-frame debug surface. Secrets are redacted before logging. `info` stays terse (no per-event lines). |

Duration values accept the same Go-style strings used server-side (`15s`, `3s`, `500ms`, `2h`) or a bare integer read as milliseconds.

### Worker Go concurrency defaults

Three optional settings (issue #3382) cap the Go build and runtime parallelism, and
set a soft memory target, for commands the worker launches. All are **unset by
default**: nothing is rendered and no `GOFLAGS`, `GOMAXPROCS` or `GOMEMLIMIT` is
injected.

| Worker environment variable | Helm `workers` key | Default | Meaning |
|---|---|---|---|
| `WORKER_GO_BUILD_PARALLELISM` | `goBuildParallelism` | empty | Sets `GOFLAGS=-p=N`: how many packages `go build` and `go test` build or run in parallel. |
| `WORKER_GO_MAXPROCS` | `goMaxProcs` | empty | Sets `GOMAXPROCS=N`: the Go runtime's CPU parallelism. The `go` command's `-p` defaults to `GOMAXPROCS`, so this also bounds package parallelism when no `-p` is set. |
| `WORKER_GO_MEMLIMIT` | `goMemLimit` | empty | Sets `GOMEMLIMIT`: a per-process soft memory target for the Go runtime's garbage collector. |

For `goBuildParallelism` and `goMaxProcs`, string values (quoted YAML,
`--set-string`, and the controller and worker environment) must be positive
decimal digits up to `2147483647`; surrounding
whitespace is trimmed, empty means unset, and leading zeros are accepted
(`007` is `7`). Zero, signs, fractions, non-digits and larger values are
rejected: the chart render fails, the controller refuses to start, or the worker
refuses to start, depending on where the value is set. Helm decodes typed
numbers (unquoted YAML, `--set`) before the template sees them, so those are
checked by numeric value: a whole number from `1` to `2147483647`, relayed as its
canonical decimal (`+1` arrives as `1`; in a values file `0x10` and `1e3` also
arrive as `16` and `1000`, while `--set` decodes only decimal integers). Quote the
value in YAML or use `--set-string` to have the spelling checked. There is no general `GOFLAGS` passthrough.

`WORKER_GO_MEMLIMIT` / `goMemLimit` has its own rule: a positive integer from `1`
to `2147483647` followed by a required unit, `MiB` or `GiB` (for example `6GiB`).
Only ASCII space, tab, CR and LF are trimmed from both ends; empty means unset;
leading zeros are stripped (`007GiB` is `7GiB`). Lowercase or other units, signs,
fractions and a missing unit are rejected. In Helm the value must be a string:
a typed number has no unit and fails the render. An invalid value makes the chart
render, the controller or the worker refuse to start.

Precedence: `GOFLAGS` and `GOMAXPROCS` set here always win. `GOMEMLIMIT` instead
yields to a run variable named `GOMEMLIMIT`, which reaches only lead-lane agent
Bash (Claude) and Codex commands, including Codex delegated (subagent) commands
and the worker's Codex Go helpers. Worker checks, JavaScript installs, the
PR-description helper and non-lead lanes always get the operator value. A
`GOMEMLIMIT` from a provisioned tool profile does not win: the operator value
replaces it. The
validation guarantee is only that a malformed operator value never reaches Go; a
malformed run variable named `GOMEMLIMIT` still makes Go programs fail to start
(existing behaviour).

The values apply to the scrubbed environment of Claude commands (native and
guarded), Codex commands, worker-run checks and JavaScript dependency installs.
Compose relays all three variables from `.env`; hosted workers use the chart keys,
and the controller receives them as `UZI_WORKER_GO_BUILD_PARALLELISM`,
`UZI_WORKER_GO_MAXPROCS` and `UZI_WORKER_GO_MEMLIMIT` and relays them into worker pods. Setting or changing
any hosted value rolls every hosted worker pod once it holds no non-terminal
run; compose and self-run workers
pick it up on restart. Both the controller and the worker image must come from a
release containing this change; older ones ignore the settings.

Limits:

- This is not a worker-wide process or memory limit. Each concurrent command gets
  the same value on its own.
- An explicit `-p` flag, or a command or Taskfile that sets its own `GOFLAGS`,
  replaces `-p=N`. `GOMAXPROCS` still applies, so `goMaxProcs` is the more
  robust knob.
- It does not cap per-test internal concurrency or child processes, and command
  code can replace its own environment.
- `GOMEMLIMIT` is per process, not a total, and covers only Go processes (not
  Postgres or other non-Go programs). It is a soft GC target, not enforcement: set
  below a command's live heap it makes the GC thrash, so size it for the heaviest
  command. Inline overrides such as a Taskfile recipe's own `GOMEMLIMIT=12GiB`
  (`deadcode:api`) win. Enforcement is the worker memory guard (opt-in
  `WORKER_MEMORY_GUARD_ENABLED`) or the container limit.
- On Codex, the worker's own Go helper processes (supervisor, sandbox and
  file-operation helper) launched with the command environment also inherit
  `GOMAXPROCS` and `GOMEMLIMIT`.

See [Worker setup](./worker-setup.md#3-run-the-worker) for supplying the values
to a self-run worker.

### Worker memory guard

The proactive worker memory guard is **off by default** (issue #2396).
Enabling it requires six explicit numeric settings; there are no calibrated
production thresholds; fixture values are unmeasured inputs, not production
recommendations. Configure the worker container, not the API:

| Worker environment variable | Helm `workers.memoryGuard` key | Default | Meaning / ceiling |
|---|---|---|---|
| `WORKER_MEMORY_GUARD_ENABLED` | `enabled` | `false` | Opt in to the guard. |
| `WORKER_MEMORY_GUARD_RESERVE_BYTES` | `reserveBytes` | empty | Headroom below the cgroup limit; bytes, maximum `9007199254740991`. |
| `WORKER_MEMORY_GUARD_SAMPLE_MS` | `sampleMs` | empty | Sampling interval; milliseconds, maximum `2147483647`. |
| `WORKER_MEMORY_GUARD_HYSTERESIS_BYTES` | `hysteresisBytes` | empty | Gap between high and quiet thresholds; bytes, maximum `9007199254740991`. |
| `WORKER_MEMORY_GUARD_REARM_MS` | `rearmMs` | empty | Fresh low-usage dwell required before rearming; milliseconds, maximum `2147483647`. |
| `WORKER_MEMORY_GUARD_RESPONSE_BUDGET_MS` | `responseBudgetMs` | empty | Bounded intervention response budget; milliseconds, maximum `2147483647`. |
| `WORKER_MEMORY_GUARD_MAX_INTERVENTIONS` | `maxInterventions` | empty | Persisted maximum per run memory episode; maximum `9999`. |

Compose relays these seven `WORKER_MEMORY_GUARD_*` variables from `.env`.
Hosted workers use the chart keys above; the controller receives the same
suffixes with a `UZI_` prefix (for example,
`UZI_WORKER_MEMORY_GUARD_RESERVE_BYTES`) and relays them into worker pods.
Standalone workers need the variables explicitly injected into their container.
Restart to change worker settings; hosted configuration changes roll workers.

The enabled flag is trimmed and case-insensitive: empty, `0`, `false`,
`no` and `off` disable it; `1`, `true`, `yes` and `on` enable it.
Other flag values reject startup/rendering. Disabled configuration ignores
the numeric fields. When enabled, each numeric field must be a trimmed,
positive decimal integer within its ceiling. Leading zeroes are accepted;
missing/blank values, signs, fractions, exponent notation, zero and values
above the ceiling reject worker/controller startup or chart rendering.
These `_MS` settings take decimal milliseconds, not Go-style durations.

For a finite cgroup limit `L = memory.max`, the guard computes
`H = L - reserveBytes` and `Q = H - hysteresisBytes`, requiring
`0 < Q < H < L`. Unavailable, stale or incompatible cgroup evidence inhibits
intervention; an unlimited cgroup does not supply a usable limit. Pressure
is the working set, `max(0, memory.current - inactive_file)`; it is compared with `H`
and drives the early projection and the below-`Q` quiet dwell (the early
projection runs only with PSI).
`memory.stat` must contain `inactive_file`, else the sample is unavailable.
The working set is an estimate, not guaranteed non-reclaimable memory and not
an OOM predictor: inactive file pages can be dirty, under writeback or slow to
reclaim, so the subtraction can underestimate pressure (dirty/writeback
validation is deferred). Feedback's `observed_total_bytes` stays the raw
`memory.current` and can exceed the working set that triggered.
The `worker_memory_pressure` feed event also carries an optional
`memory_diagnostics` object with the decision metric, thresholds and
`memory.stat` breakdown, including `active_file`, `file_dirty` and
`file_writeback`. These are diagnostics only: the metric is unchanged and the
guard still does not use dirty/writeback. Its `tree.rejections` lists, best effort,
each candidate command the guard could not select, by run and command ID, with a
closed-set reason (for example `observation_timed_out`,
`observation_unavailable` with the supervisor's `stale`, `overlap` or
`pid_collision`) and the tree RSS when it is known. The worker also logs these
rejections as a warning, even when no command was selected. See
[ADR-2396](../adr/2396-worker-memory-guard.md).

Cgroup memory PSI (`memory.pressure`) is optional. A read failing with exactly
`ENOENT` or `ENOTSUP` marks PSI absent; any other error, or malformed or
oversized PSI, makes the whole sample unavailable. Early intervention needs real
PSI in two consecutive samples, an increasing full-PSI total, growth in
`anon`, `shmem`, `slab_unreclaimable` or `unevictable`, and a working-set
projection reaching `H` within the response budget. Without PSI only the hard
path (working set at or above `H`) can fire. The worker logs one `warn`
("worker memory guard: cgroup memory PSI unavailable; early intervention
disabled, hard intervention continues on valid core accounting", field `reason`) on initial absence or
loss, and one `info` ("worker memory guard: cgroup memory PSI restored; early
intervention resumes after consecutive PSI samples") on restoration; repeats are silent.
Approximate command-tree RSS ranks eligible targets; it does not measure
cgroup usage or prove that memory was freed.

**Sizing input:** use `max(1Gi, 10-15% of memory.max)` as a reserve sizing
input, subject to workload measurements. This is neither a shipped default
nor a production recommendation. Measure allocation bursts, sampling delays,
cleanup/capture costs and the shared run/chat/cross-check workload before
choosing the six values. The guard does not force concurrency to one.
Node memory pressure and separately accounted Docker-in-Docker sidecar
memory remain outside the worker cgroup budget.

Enabled workers require API feature `worker_memory_pressure_v1` and a valid
registration incarnation. Roll out the API advertising that feature first,
then enable workers. An enabled worker against an older API, or a registration
without a valid incarnation, refuses startup with `UnsupportedMemoryAPI`.
For a worker-first rollout, keep the guard disabled until the API is ready,
then enable it with a fresh registration/restart. Heartbeat feature growth
does not create memory authority; feature shrink revokes it before further
reservation or signalling. Original settlement, feedback and source-custody
obligations remain with the captured flight after revocation; an unconfirmed
ACK does not establish release. Intervention uses the captured worker
incarnation, claim generation and memory episode.
The delivered adapters enroll trusted Codex and Claude model shell commands
through their exact registered supervisor handle and process start ticks.
Internal probes, provider/credential processes,
boundary/checkpoint/capture operations and cross-checker authority are outside
the adapters' scope. See [ADR-2396](../adr/2396-worker-memory-guard.md).

With the guard enabled, a Claude run's shell is a worker-owned foreground
command tool in place of native `Bash`; see
[Worker setup](./worker-setup.md#proactive-memory-guard) for what changes
(deadlines, an 8-command limit, output caps, unavailable `Monitor` and
scoped-only `Bash` roles). Enabling the guard also runs a launcher preflight at
startup, and a worker that fails it refuses to register, including a
Codex-only worker. If a Claude run loses memory authority mid-turn (for
example, the API stops advertising `worker_memory_pressure_v1`, or the worker shuts
down), the turn is aborted and continues through the existing recovery/requeue
policy.
A guard-enabled worker that loses memory authority this way is gated at
claim time: the api withholds every run-lane kind that reaches the memory
runtime (all except judge, job, cross-check, review and isolated-fetch runs)
so those runs stay queued instead of failing in "Worker memory enrollment
requires the full worker claim and registration". Chat and the cross-check
lane are unaffected. Restart the worker to regain authority, as for Codex:
registration runs once at startup, and only a fresh registration restores it.
Known limits, which apply until that restart: runs the worker aborted and
requeued stay pinned to it while its heartbeat is fresh (up to
`WORKER_AFFINITY_CEILING`, default 2h); the ephemeral provisioner and the
capacity and queued-reason counts still count the worker as able to take
guard-bound runs, which is not time-bounded; and a busy worker may defer a run
to it for up to `WORKER_SPREAD_GRACE`. The gate prevents failing admissions; it
does not promise automatic rerouting. A claim already in flight when authority
is lost still fails in `bindWorkerMemory`. See
[Lost memory authority](./worker-setup.md#lost-memory-authority) and
[ADR-2396](../adr/2396-worker-memory-guard.md). Workers that fail the launcher
preflight still refuse startup; a broader check that sends Claude work only to
capable workers is not built.

After an intervention, another intervention/retry requires confirmed drain,
a resolved outcome and fresh samples below `Q` for `rearmMs`; a low sample
alone does not clear uncertainty. The API persists the episode's maximum
and spent allowance across ordinary redispatch. Exhaustion, uncertain drainage
or unconfirmed outcome reporting invokes capture and an owner-held `worker_memory_pressure` recovery
park attempt. Unconfirmed capture or park retains local custody. Owner Resume
starts a fresh memory episode subject to existing budget, custody and lifecycle
fences; Cancel is terminal. See
[Memory-pressure holds](./run-recovery.md#memory-pressure-holds) and
[Worker setup](./worker-setup.md#proactive-memory-guard) for scope and
recovery limitations.

To disable operationally, turn off the worker flag and restart/roll workers;
preserve existing holds, episode accounting and retained source. Migration
00342 Down is destructive schema rollback: it fails memory-held runs as
`worker_lost` and drops intervention history and episode columns. It is not
an operational disable procedure.

Implementation: [worker parsing](../agent/src/config.ts),
[controller parsing](../controller/internal/config/memory_guard.go),
[cgroup policy](../agent/src/worker-memory-guard.ts) and
[episode persistence](../api/internal/store/queries/memory.sql).

### Recovery decoded-history limit

`UZI_RECOVERY_DECODED_LIMIT_BYTES` bounds delivered decoded object contents
cumulatively within a recovery operation. The default is **8589934592 bytes
(8 GiB)**; the fixed ceiling is **68719476736 bytes (64 GiB)**. An unset
variable uses the default. A set value is trimmed and must contain decimal
digits representing a positive safe integer in `1..68719476736`. Leading
zeroes are accepted. Blank or malformed values, fractions, exponent notation,
signs, zero, negatives, nonfinite values, unsafe integers and values above the
ceiling reject worker startup. The startup error names the variable and valid
range without echoing the raw value.

The worker parses this once at startup and keeps it in its GitCache instance;
restart the worker to change it. This is an operator setting on the worker
container, not a server/API setting or repository/model input. The bundled
hosted Helm chart and docker-compose **do not expose it yet**: those workers
use the 8 GiB default. Setting it in `.env`, the API or controller alone does
not inject it into the worker. No chart or compose wiring ships in #2743.

For a standalone worker, add `-e UZI_RECOVERY_DECODED_LIMIT_BYTES=17179869184`
to the [standalone docker run command](./worker-setup.md#3-run-the-worker)
before its image argument to select 16 GiB. Alternatively, explicitly inject
the variable through an operator-managed container environment override.
Preserve the worker's existing token delivery, volume and security options.

The finite ceiling is eight times the default, allowing larger histories
while retaining exact arithmetic and existing deadlines; it is not a memory
guarantee. Every verification still walks the full reachable history, including
prerequisites, and checks object presence and metadata. Within one operation,
only uncached objects are hashed and charged; nested operations share the cache
and delivered-byte counter. The cache is bound to the bare and object-directory
identities, and stores entries only after complete hash verification and a clean
producer exit. Its total entry count is bounded across all identities; objects
not cached still hash and count. A fresh operation starts empty. There is no
history exclusion. Cache reuse assumes immutable worker-owned object storage:
corruption, replaced loose objects or pack files, or an added alternate object
store can escape later hashing when directory identities and cached type/size
metadata remain unchanged. This additional risk was explicitly
accepted by the user on 2026-10-14; it is not the prior verification guarantee. Cap exhaustion fails closed with local
work and custody retained. Cancellation, deadlines, encoded archive caps and
storage quotas are unchanged.

Object contents stream through a pipe chunk and bounded header without
content buffers proportional to the cap. Metadata listings retain the 64 MiB
output cap (`GIT_MAX_BUFFER`), with object arrays bounded by that listing.
The cap is **not a RAM limit** and does not bound Git-internal delta
decompression. Sibling runs share worker resources; the residual exhaustion
risk accepted under ADR-1197 #2512 remains deferred.

Errors report exact cap bytes, adding GiB for caps of at least 1 GiB.
An already blocked recovery journal stays blocked after restart or a cap
increase; its reason reports previous decoded verification exhaustion, the
current cap and "prior cap not recorded". See
[Retained-source failure and local proof](./run-recovery.md#retained-source-failure-and-local-proof)
and [ADR-1197's amendment](../adr/1197-transient-recovery-park.md#amendment-2026-10-11--2743)
for the reported offline measurement and policy history.

### Worker disk safety (PRD #1809)

Admission and the periodic hard layer use the higher valid byte or inode used fraction. A missing or invalid pair, including missing or zero inode totals, falls back to the valid pair; neither valid means unknown. Thresholds and switches are unchanged (#1829). Periodic selection depends on registered runs with measured cache bytes and a server-confirmed running executor; it cannot guarantee that a particular failing run parks before failure. Approval revisions keep existing in-place cache relief and are not covered by the new executor-failure deferral.

See [worker-setup.md](worker-setup.md#worker-disk-safety-prd-1809) for how these fit together (the reclaim pass, the two-layer per-run cache bound, and the disk-full park) and [Worker data volume full](run-recovery-wait.md#worker-data-volume-full) for what a run sees during timed retries or an owner hold. `UZI_DISK_PRESSURE_THRESHOLD` (server-side; the shared threshold every margin below is measured against, and now also sent to workers on their heartbeat) is documented above, in the Agent runtime Server (`api`) table, and `UZI_RUN_DISK_PARK_MAX` (server-side; the timed counted disk-park allowance) alongside it.

| Var | Default | Notes |
|---|---|---|
| `UZI_DISK_RECLAIM` | `true` | Whether the worker runs its periodic, non-destructive disk reclaim pass (PRD #1809 D7): every `UZI_DISK_RECLAIM_INTERVAL`, and whenever the data volume reaches the soft threshold, it removes a terminal run's HOME/provision directories, a parked-with-its-process-ended run's rebuildable caches, and an over-age model-pass HOME — never a live run's working tree. `0`/`false`/`no`/`off` disables the pass entirely. |
| `UZI_DISK_RECLAIM_INTERVAL` | `10m` | How often the periodic reclaim pass above runs, independent of any pressure crossing. |
| `UZI_DISK_SOFT_MARGIN` | `0.10` | The soft threshold's distance below `UZI_DISK_PRESSURE_THRESHOLD` — at the default settings, `0.80` against the api's `0.90`. Crossing it triggers an out-of-cycle reclaim pass and (if enabled) the admission stop below. A fraction in `[0, 1)`; anything else falls back to the default. |
| `UZI_DISK_HARD_MARGIN` | `0.03` | The hard mid-turn stop's distance below `UZI_DISK_PRESSURE_THRESHOLD`, read by the per-run cache cap's hard layer: at or over this threshold the worker selects the registered Claude run with the largest measured cache bytes, stops it only with a server-confirmed running executor, and parks it with a **counted** `data_volume_full` park. A Claude run that is not running (cloning, at its plan gate, in a revision turn, waiting on a question or follow-up, finalizing) is not stopped; its rebuildable caches are dropped in place instead. A fraction in `[0, 1)`; anything else falls back to the default. |
| `UZI_DISK_ADMISSION` | `true` | Whether the admission stop is armed (PRD #1809 D5): while on, the run lane claims no new run while the data volume is at or over the soft threshold, for at most `UZI_DISK_ADMISSION_MAX_WAIT` after a reclaim pass has run. `0`/`false`/`no`/`off` disables it, so a full-ish volume never blocks a new claim on this worker. |
| `UZI_DISK_ADMISSION_MAX_WAIT` | `15m` | How long the admission stop above may keep holding once a reclaim pass has run since the volume crossed the soft threshold. Past it, claims reopen (with a warning) until the next fresh crossing — the run lane cannot restrict a claim to this worker's own parked runs, so an unbounded stop could idle a worker that has nothing left to reclaim. |
| `UZI_RUN_CACHE_CAP_ENABLED` | `true` | Whether the **soft layer** of the per-run cache cap is armed (PRD #1809 D4): a Claude run whose caches exceed its cap is trimmed (least-recently-used entries first) at a proven quiet point between turns, with no process of the run alive, and parked preventively (`disk_park_preventive: true`, uncounted) if it stays over the cap. `0`/`false`/`no`/`off` disables it. |
| `UZI_RUN_CACHE_CAP_FRACTION` | `0.5` | The share of the data volume all currently-running runs' caches may use together. One run's cap is this fraction of the volume's total size, divided by `WORKER_MAX_CONCURRENT_RUNS`, and also limited by `UZI_RUN_CACHE_CAP_MAX_BYTES` below. A fraction in `(0, 1]`; anything else falls back to the default. Hosted chart key: `workers.runCacheCapFraction` (see the [controller table](#controller)). Bundled `docker-compose.yml` passes it through, empty by default. |
| `UZI_RUN_CACHE_CAP_MAX_BYTES` | `16106127360` (15 GiB) | An absolute per-run ceiling on the soft cap: one run's cap is `min(UZI_RUN_CACHE_CAP_FRACTION × volume ÷ WORKER_MAX_CONCURRENT_RUNS, this ceiling)`. A positive decimal byte count (leading zeros allowed) is taken as given; `off` (trimmed, case-insensitive) disables only the ceiling; unset, blank, zero, negative, fractional, non-finite, unsafe-integer or malformed values fall back to the default, and it never fails boot. A very small value is honoured, so a run whose caches exceed it is trimmed and, if it stays over, parked preventively (soft layer only). An unknown or zero volume size still means no cap. With two slots a 25 GiB volume caps at 6.25 GiB (trim target 3.75 GiB) and a 50 GiB volume at 12.5 GiB (7.5 GiB), both unchanged; a 100 GiB volume now caps at 15 GiB (9 GiB), not 25 GiB (15 GiB). On large volumes this trades more Go cache rebuilds, possible whole-module-cache drops on a trim and more uncounted preventive parks for long `-race` runs for a lower ceiling; it is a mitigation, not a within-turn bound (#4203). Hosted chart key: `workers.runCacheCapMaxBytes` (see the [controller table](#controller)). Bundled `docker-compose.yml` passes it through, empty by default. |
| `UZI_RUN_CACHE_LOW_WATER` | `0.6` | Where a soft-layer trim stops, as a fraction of the run's cap: a trim evicts cache entries until the run's caches are at or under this share of its cap, rather than trimming to zero every time. A fraction strictly in `(0, 1)`; anything else falls back to the default. |
| `UZI_DISK_HARD_STOP_ENABLED` | `true` | Whether the **hard layer** of the per-run cache cap is armed (PRD #1809 D4): a data volume at or over `UZI_DISK_PRESSURE_THRESHOLD` minus `UZI_DISK_HARD_MARGIN` selects a registered Claude run by measured cache bytes and parks it only with a server-confirmed running executor (a **counted** `data_volume_full` park), independent of turn boundaries; any other Claude run has its rebuildable caches dropped in place and keeps its gate. `0`/`false`/`no`/`off` disables it. |
| `UZI_RUN_DISK_SAMPLE_INTERVAL` | `10m` | How often the worker's background per-run HOME measurement runs, feeding the heartbeat's `run_disk` report (PRD #1809 D8) that powers the `HOME` row on `uzi run get`, the `LARGEST RUN` column on `uzi worker list`/`uzi admin workers`, and the `fleet.rundisk` [admin health](admin-health.md#the-checks) check. The heartbeat only ever reads the latest finished sample, so a slow measurement never delays a heartbeat. `0` turns the sampler off (no `run_disk` reported). Matches the reclaim cadence by default because one sample may walk a large HOME tree. |

Invalid values for the fraction knobs (`UZI_DISK_SOFT_MARGIN`, `UZI_DISK_HARD_MARGIN`, `UZI_RUN_CACHE_CAP_FRACTION`, `UZI_RUN_CACHE_LOW_WATER`) and the boolean toggles fall back to their defaults, the same lenient-parse behavior as the core table; none of those is a boot guard. `UZI_RUN_CACHE_CAP_MAX_BYTES` is equally lenient: an invalid value falls back to its 15 GiB default, and `off` disables it. The three duration knobs, `UZI_DISK_RECLAIM_INTERVAL`, `UZI_DISK_ADMISSION_MAX_WAIT`, and `UZI_RUN_DISK_SAMPLE_INTERVAL`, are stricter: each is parsed by the shared duration parser (a bare integer, or an integer followed (optionally after spaces) by `ms`/`s`/`m`/`h`/`d`, e.g. `10m` or `15000` — no fractions, no other unit), and a malformed value (e.g. `1.5m`) throws at startup and the worker **fails to boot** rather than falling back to its default. `UZI_RUN_CACHE_CAP_MAX_BYTES` and `UZI_RUN_CACHE_CAP_FRACTION` are passed through by the bundled `docker-compose.yml` (`${X:-}`, empty by default, which means the worker default). The other ten vars in the table are not wired into the `agent` service's `environment:` block, matching `UZI_HOME_RECLAIM` above; they're documented in `.env.example` for a standalone `docker run` or a compose override, but setting one in `.env` on the bundled compose stack has no effect on its own. The VPS stack `deploy/compose/compose.yaml` forwards these same two variables; the other ten are not forwarded by that stack.

**Proxied deployments and worker egress.** The worker's git operations (`gitEnv`) and the self-improvement check runner (`buildCheckEnv`, PRD #46 M9/M10) run under a scrubbed *replacement* environment — a deliberate security measure that keeps the join token and API URL out of worker-spawned git/test subprocesses. That replacement env does **not** carry `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`. On the default internal-forge / direct-egress deployment this is fine (the e2e is green), but a deployment that reaches the forge (git push over HTTPS) or the npm registry (`npm ci` for the self-improvement job's test evidence) **through a proxy** must allowlist those vars in the two env builders, or the push / `npm ci` will fail (the checks then degrade to an honest "skipped", never a false failure).

## Chat (PRD #39)

The in-app chat agent ([chat.md](chat.md)) rides the run machinery as a `chat` run kind, so it reuses the run knobs above and adds its own. See [ARCHITECTURE.md](../ARCHITECTURE.md#chat-with-uzi-the-fifth-surface) for how they fit together.

**The worker's chat lifecycle windows are delivered by the `api` in the claim, not read from the worker's own env.** Set `WORKER_CHAT_IDLE_TIMEOUT`, `WORKER_CHAT_TURN_TIMEOUT`, and `CHAT_MAX_TURNS` on the **`api`** service — the worker prefers the per-claim value and treats its own same-named env var only as a fallback default when a claim omits one. This mirrors how `RUN_IDLE_TIMEOUT` etc. are shipped in the claim.

### Server (`api`)

| Var | Default | Notes |
|---|---|---|
| `CHAT_IDLE_TIMEOUT` | `70m` | Server-side idle sweep: completes a claimed/running chat whose newest message is older than this. A backstop **above** `WORKER_CHAT_IDLE_TIMEOUT` so the worker normally completes an idle chat first; this catches a dead/silent worker. |
| `WORKER_CHAT_IDLE_TIMEOUT` | `60m` | Worker-side idle window, **shipped in the claim**: the worker completes a parked chat after this with no new user message. |
| `WORKER_CHAT_TURN_TIMEOUT` | `10m` | Per-turn wall-clock cap, **shipped in the claim** (the idle timer re-arms on every SDK message, so a busy single turn needs its own bound). |
| `CHAT_MAX_TURNS` | `50` | Per-conversation turn cap. Enforced **server-side** (counted from persisted inputs, so a compromised worker can't exceed it) and also shipped in the claim; the seeded first message counts as turn 1. |
| `CHAT_RATE_LIMIT_MAX` / `CHAT_RATE_LIMIT_WINDOW` | `60` / `1m` | Per-user fixed-window limiter on chat create + message endpoints. |
| `PROPOSAL_RATE_LIMIT_MAX` / `PROPOSAL_RATE_LIMIT_WINDOW` | `20` / `1m` | Per-worker limiter on the `propose_issue` worker endpoint (bounds a prompt-injected propose loop; the per-run pending-proposal cap of 10 is a separate, non-env constant). The same settings also size the separate per-worker buckets of the worker findings and recovery-settle endpoints (so a looping worker can't burn the owner's forge budget through the settle route) and of the prerequisite-closure FINAL listing (`prereq-final-list`, at most one admission per thin archive FINAL, charged only once the FINAL passes the unlocked precheck and never refunded; see [custody release](run-recovery.md#releasing-custody-on-a-pinned-closure)). Buckets are fixed-window and per API process. |
| `PROPOSAL_CONFIRM_STUCK_TIMEOUT` | `2m` | The sweep reverts a proposal stranded in the transient `confirming` state (a crash between the claim-first flip and the forge write) back to `pending` after this. **Boot-clamped up to at least 2× `FORGE_HTTP_TIMEOUT`** so a slow-but-alive confirm is never reaped mid-flight and re-confirmed into a duplicate issue; `0` disables the sweep. |

### Worker container (`agent`)

| Var | Default | Notes |
|---|---|---|
| `WORKER_CHAT_POLL_MS` | `1000` | How often the worker polls the chat claim lane (`?lane=chat`) — faster than the run poll so a chat turn starts promptly. |
| `WORKER_CHAT_SESSIONS` | `1` | How many chat sessions the worker runs **concurrently** with its independently bounded run and cross-check lanes. `1` means one live conversation per user-worker; a second chat queues until the first ends. |

`CHAT_MAX_TURNS`, `WORKER_CHAT_TURN_TIMEOUT`, and `WORKER_CHAT_IDLE_TIMEOUT` are also parsed on the worker as fallback defaults, but the value shipped in the claim (from the `api` config above) wins — set them on `api`.

## Run judge (PRD #46)

See [judge.md](judge.md) for what the feature does; it's also gated by
settings in **Admin → Instance** (global on/off on the Run judge card, judge model on Instance model defaults), not
env vars. Self-improvement is no longer an admin instance setting or an env
var — it's the `self-improve` [default job](scheduling.md#default-jobs),
enabled per repo from the Schedules page; see [judge.md](judge.md) for how
its recommendations feed that job.

| Var | Default | Notes |
|---|---|---|
| `JUDGE_RATE_LIMIT_MAX` / `JUDGE_RATE_LIMIT_WINDOW` | `60` / `1m` | Per-user limiter on the "re-run judge" action. Dedicated budget, separate from `CHAT_RATE_LIMIT_MAX`/`_WINDOW` — re-running the judge and chatting don't share an allowance. |

## Evals (issues #5136, #5142)

See [Evals](evals.md#paired-admission) for what paired admission does and how to roll it back, and [Extending the time limit](evals.md#extending-the-time-limit) for what extending a running eval's trial time limit does and how to roll it back. [ADR-4809](../adr/4809-evals-core.md) records the decisions.

| Var | Default | Notes |
|---|---|---|
| `UZI_EVAL_PAIRED_ADMISSION_ENABLED` | `false` | Lets a new eval request paired admission (`uzi eval create --paired`, `"paired": true` on `POST /api/evals`, **Run A and B together** in the web form). Empty or unset keeps the default; a value that is not a boolean fails boot. While it is off, a paired create is refused with HTTP 409 and reason `paired_admission_disabled`, after the idempotent replay check, so a create that already made an eval with the same idempotency key still replays it. Only creation is gated: an existing paired eval keeps admitting rounds together. **Enable it only after every API and maintenance process runs this release**: an older process admits one trial of a paired round at a time and the round then waits, which defeats pairing for that round. |
| `UZI_EVAL_WALL_EXTEND_ENABLED` | `false` | Lets the owner of a running eval extend its trials' wall-clock limit (`uzi eval extend`, `POST /api/evals/{id}/extend`, **Extend time limit…** on the eval page). Empty or unset keeps the default; a value that is not a boolean fails boot. While it is off, an extension that is not a same-key replay is refused with HTTP 409 and reason `eval_extend_disabled`, after the replay check, so a request that already extended an eval still replays. Only new extensions are gated: extensions already recorded keep their deadlines and deliveries. An extension is also bounded by the admin setting `run_extension_cap_seconds` (one request; `0` turns extending off) and by `RUN_WALL_CEILING`. **Enable it only once every API and maintenance process runs this release and the trials claimed under the previous release have settled**: an older replica accepts an early `wall_exceeded`, has no eval-wall routes, and for an eval that has a recorded extension its base-only stamp at a trial's first claim is refused and retried, stalling that owner's claims. Claiming does not check the worker capability `eval_wall_extend_v1`; extending does: an extension is refused with `eval_extend_worker_unsupported` while a worker holding a running trial does not advertise it. |

**Helm.** There is no first-class chart value for either flag. Set `api.config.UZI_EVAL_PAIRED_ADMISSION_ENABLED: "true"` or `api.config.UZI_EVAL_WALL_EXTEND_ENABLED: "true"` in the freeform `api.config` map, as a quoted string. **Compose.** Set `UZI_EVAL_PAIRED_ADMISSION_ENABLED=true` or `UZI_EVAL_WALL_EXTEND_ENABLED=true` in `.env`; `docker-compose.yml` and `deploy/compose/compose.yaml` both pass each through.

## uzi CLI (PRD #64)

See [cli.md](cli.md) for the user-facing install/auth/command guide. The one
server-side knob:

| Var | Default | Notes |
|---|---|---|
| `CLI_POLL_RATE_LIMIT_MAX` / `CLI_POLL_RATE_LIMIT_WINDOW` | `60` / `1m` | Dedicated budget for `POST /api/auth/cli/poll` (the `uzi login` poll loop). Deliberately separate from the shared `authLimiter` (`RATE_LIMIT_MAX`/`_WINDOW`, `10`/`1m`): an RFC 8628 poll at the server-returned 5s interval is 12/min, which would trip the shared limiter at poll #11. This budget and the returned poll interval are one decision — if the interval ever changes, this must still comfortably exceed it. |

## Claude rate limits (PRD #53)

See [rate-limits.md](rate-limits.md) for what the meters show. The background poller reads each user's Anthropic 5-hour/7-day rate-limit windows with their own token; see [ARCHITECTURE.md](../ARCHITECTURE.md) for the poller design.

| Var | Default | Notes |
|---|---|---|
| `UZI_USAGE_POLL_INTERVAL` | `5m` | How often the poller ticks. `0` disables the engine entirely (existing rows are still served, always marked stale). A nonzero value below `1m` is clamped up to `1m` with a boot warning — the header-probe fallback spends a user's own Anthropic tokens, so a too-tight interval is a footgun, not a convenience. |
| `UZI_USAGE_PROBE` | `true` | `false` disables the ~1-token header-probe fallback entirely; affected users (whose credential the free usage endpoint refuses) then show `unavailable` instead of a reading. See [rate-limits.md](rate-limits.md#the-probe-and-turning-it-off) for the token-cost accounting. |
| `UZI_ANTHROPIC_HTTP_TIMEOUT` | `15s` | Hard per-call timeout on every outbound request to Anthropic (usage endpoint and header probe), mirroring `FORGE_HTTP_TIMEOUT`'s and `UZI_OIDC_HTTP_TIMEOUT`'s posture. |

## Codex account rate limits (PRD #1209)

See [rate-limits.md](rate-limits.md#codex-account-limits) for what the meters
show. A sibling background poller (`api/internal/codexusagepoller`) reads
each linked Codex **subscription** account's usage with its own saved
login — no worker, run, or model call involved; an OpenAI API key is never
sent to it. Every outbound request from this poller targets the fixed Codex
usage host only, refuses a redirect, and reads a bounded response body — see
[ARCHITECTURE.md](../ARCHITECTURE.md) for the poller and credential design.

| Var | Default | Notes |
|---|---|---|
| `UZI_CODEX_USAGE_POLL_INTERVAL` | `5m` | How often the Codex poller ticks. `0` disables the engine entirely (no boot pass, no ticker, no poke-on-save, no staged-login reconcile); existing rows are still served, always marked stale. A nonzero value below `1m` is clamped up to `1m` with a boot warning — not because the read spends a token (the Codex usage GET is free), but to bound provider egress to the fixed usage host: a too-tight interval fires one request per linked account per tick for no added freshness. |

`UZI_USAGE_POLL_INTERVAL` and `UZI_USAGE_PROBE` above keep their existing,
Claude-only meanings; the Codex poller has no header-probe fallback to
toggle.

## Auto-selecting an Anthropic token (PRD #111)

A worker can pick its Anthropic credential automatically from the pool its owner
opted in, by default preferring the account whose weekly allowance resets soonest. These knobs are
the operator's policy for that choice — one policy for the instance, not a per-user
setting. All three integer values are **percentage points**, because the gauge they
read is a 0–100 percentage.

Headroom means `min(100 − 5-hour %, 100 − 7-day %)`: the two windows are a
conjunction, so a token at 10% of its 5-hour allowance and 98% of its 7-day one has
2 points of usable capacity, not 46. A token with no 5-hour window (some plans
have none) is measured on its 7-day window alone.

| Var | Default | Notes |
|---|---|---|
| `UZI_AUTOSELECT_ORDER` | `reset_first` | How tokens (and pooled Codex accounts) with at least the minimum headroom are ranked. `reset_first`: the soonest weekly reset wins (Claude: the 7-day window; Codex: the main `codex` window reporting a 7-day duration); ties go to the higher in-flight-penalised headroom, then the lowest id; a candidate with no known future weekly reset sorts after every one with one. `headroom_first`: the previous ranking, most headroom first, near-ties (`UZI_AUTOSELECT_HEADROOM_TIE_PCT`) to the soonest reset of the binding window. An unknown value logs a boot warning and falls back to `reset_first`. When every measured token is under the floor (`best_of_pool`) the headroom ranking applies under either order. **Cost:** `reset_first` deliberately concentrates work on the soonest-expiring token until it falls under the floor, and a burst of claims inside one poll interval can land on a token just above the floor, giving more mid-run limit pauses and resumes; set `headroom_first` to spread work. No dedicated Helm chart value; on Helm set it under `api.config`. See [ADR-3844](../adr/3844-reset-first-pool-order.md). |
| `UZI_AUTOSELECT_MIN_HEADROOM` | `15` | The floor below which a token is not picked by preference. `0` means no floor. A value above `100` is unsatisfiable (headroom never exceeds 100) and is clamped to `100` with a boot warning — left unclamped it would classify every token as below-threshold and auto-selection would look broken rather than mis-tuned. |
| `UZI_AUTOSELECT_HEADROOM_TIE_PCT` | `5` | Tokens within this many points of the emptiest are treated as tied, and the tie is broken by whichever replenishes soonest. `0` means only an exact tie counts. Used by `headroom_first` and by `best_of_pool` picks; ignored for `auto` picks under `reset_first`. |
| `UZI_AUTOSELECT_MAX_STALENESS` | `3 × UZI_USAGE_POLL_INTERVAL` | How old a usage reading may be and still steer a choice — steering on numbers Anthropic has moved past is worse than not steering. The default **tracks** the poll interval and matches what the meters already call stale, so the two agree; overriding it re-opens that divergence. **With the poller disabled (`UZI_USAGE_POLL_INTERVAL=0`) this computes to `0`, nothing is ever fresh, and auto-selection degrades to the worker's ordinary binding** — the correct outcome for a gauge nothing updates. |
| `UZI_AUTOSELECT_INFLIGHT_PENALTY` | `3` | Points subtracted from a token's ranking score per run currently spending it, so several claims inside one poll interval do not all pile onto the same emptiest credential. `0` disables the bias. Under `reset_first`, for `auto` picks, it only breaks exact weekly-reset ties, so it no longer spreads a burst of claims; `headroom_first` and `best_of_pool` use it as before. |

## Job files and product skill sets (PRD #1909)

See [Jobs](jobs.md#job-files) for what a job file is and [Agent skills](skills.md#product-skills) for product skill sets; [ADR-1909](../adr/1909-stored-file-budget.md) records why job files and recovery archives share one budget. Every byte limit is an integer number of bytes; `UZI_JOB_FILES_RETENTION` and `UZI_JOB_UPLOAD_TTL` are Go durations (`168h`, `1h`). A set-but-malformed or non-positive value falls back to its default rather than failing boot, except the allowlist at the end of the table. The byte limits and durations are parsed strictly (`10abc` is malformed and falls back); the two file-count limits (`UZI_JOB_INPUTS_MAX_FILES`, `UZI_JOB_OUTPUTS_MAX_FILES`) use the lenient integer parse the other count knobs use, which reads a leading integer, so `10abc` is read as `10`.

| Var | Default | Notes |
|---|---|---|
| `UZI_CI_ARTIFACT_MAX_FILES` | `50` | UTF-8 text files admitted per CI-watch repair run. Can be lowered; values above the fixed worker ceiling of 50 are clamped at boot. |
| `UZI_CI_ARTIFACT_MAX_BYTES` | `16777216` (16 MiB) | Total extracted text bytes admitted per CI-watch repair run. Can be lowered; values above 16 MiB are clamped at boot. The per-file ceiling is fixed at 4 MiB, with no environment override. |
| `UZI_JOB_INPUT_FILE_MAX_BYTES` | `26214400` (25 MiB) | The largest single input file `POST /api/v1/files` accepts (413 `file_too_large` over it). Clamped to the worker's fixed ceiling of 256 MiB: a higher value is lowered at boot with a warning, because a worker refuses any job input over its own ceiling and a higher limit would accept jobs every worker then refuses. |
| `UZI_JOB_INPUTS_MAX_FILES` | `10` | Input files one job may carry. Clamped to the worker ceiling of 64. |
| `UZI_JOB_INPUTS_MAX_BYTES` | `52428800` (50 MiB) | Total input bytes one job may carry. Clamped to the worker ceiling of 1 GiB. |
| `UZI_JOB_OUTPUT_FILE_MAX_BYTES` | `26214400` (25 MiB) | The largest single output file the api stores. A larger one is refused and listed in the result's `refused_files`; the job still completes. |
| `UZI_JOB_OUTPUTS_MAX_FILES` | `50` | Output files stored per job. |
| `UZI_JOB_OUTPUTS_MAX_BYTES` | `104857600` (100 MiB) | Total output bytes stored per job. |
| `UZI_JOB_FILES_PER_OWNER_BYTES` | `268435456` (256 MiB) | Retained job-file bytes, including CI repair inputs (every state except expired, reservations included), per owner. Over it, an upload is refused 507 `storage_quota_exceeded`. |
| `UZI_JOB_FILES_INSTANCE_BYTES` | `1073741824` (1 GiB) | Retained job-file bytes across the whole deployment. |
| `UZI_STORED_FILES_BUDGET_BYTES` | `4294967296` (4 GiB) | The shared ceiling on **job-file bytes plus recovery-archive bytes**, reservations included. Both stores admit against it, and recovery wins a conflict: see [Recovering unpublished work](run-recovery.md#shared-stored-file-budget). |
| `UZI_JOB_FILES_RETENTION` | `168h` (7 days) | How long a finished job's files or CI repair inputs stay downloadable, counted from when the job or repair run ends. After it the bytes are deleted and the file row stays as an expired record (a download is 410 `file_expired`). |
| `UZI_JOB_UPLOAD_TTL` | `1h` | How long an uploaded input that no job has attached stays before it expires. |
| `UZI_PRODUCT_SKILLS_ALLOWED_BASE_URLS` | *(empty)* | Comma-separated SSRF allowlist for a product's skills repo URL; every entry must be a bare `https://host[:port]` (optional trailing `/`); an entry with userinfo, a path, a query or a fragment fails boot (previously reduced silently to the host). A **separate** list from `AGENT_SOURCE_ALLOWED_BASE_URLS`, so enabling one never widens the other. An **empty** list is not a boot error: it turns product skill sets **off**. No product skills repo URL can be saved, a sync is refused, and claim-time delivery stops too, so skills a product already has applied stay in the database but no job receives them until you set an entry again. |

CI-watch artifact inputs reuse sealed job-file storage, the per-owner and instance quotas above, and the shared stored-files budget; they do not use the job upload size limits. See [Artifact repair evidence](./scheduling.md#artifact-repair-evidence) for GitHub-only fetching, manifest and logs-only fallbacks, worker capabilities and pending acceptance.

**Sizing the database volume.** Job files are stored in Postgres (sealed 1 MiB chunks), on the same volume as everything else. The 4 GiB `UZI_STORED_FILES_BUDGET_BYTES` default equals the recovery-archive instance quota the database volume was already sized for (the chart's default install, `database.mode: simple`, gives it 8Gi; the CNPG cluster, off by default, 5Gi), so turning job files on never lets stored files exceed that quota. The budget is a fixed number, not scaled to the volume (the api cannot reliably know the volume size). If you raise `UZI_STORED_FILES_BUDGET_BYTES`, `UZI_JOB_FILES_INSTANCE_BYTES` or the recovery quotas, size the database volume for the budget plus your ordinary data. Deleted chunk space is reused after vacuum rather than returned to the filesystem, so the quota, not the disk size, is the control.

**Helm.** None of these has a first-class chart value. Set them in the freeform `api.config` map (rendered into the api ConfigMap by `deploy/chart/templates/api-configmap.yaml`), for example `api.config.UZI_JOB_FILES_RETENTION: "72h"`.

### Database storage capacity

| Variable | Default | Effect |
|---|---|---|
| `DB_STORAGE_CAPACITY_BYTES` | *(unset)* | The database-size budget, in bytes, that the [admin health](admin-health.md#database-storage-signals) `db.size` check measures `pg_database_size(current_database())` against: `warn` at 75%, `danger` at 85%. A positive base-10 integer of at most 1 EiB (1152921504606846976). Unset is ignored; a nonpositive, unparseable or over-the-bound value is ignored with one warning at boot. Either way `db.size` reads `na`. It is a budget you declare, not a measurement of the volume, and excludes WAL; see [Database storage signals](admin-health.md#database-storage-signals) for its blind spots and the recommended infrastructure free-space alert. |

**Helm.** The chart renders `DB_STORAGE_CAPACITY_BYTES` itself from `database.simple.storage.size` (simple mode) or `postgres.cluster.storage.size` (`database.mode: cnpg`), converting the Kubernetes quantity (`8Gi`, `500M`, `8e9`, a plain byte count) to bytes, rounded up. The render fails for an invalid quantity, a nonpositive one, one above 1 EiB, or when `api.config` also sets the key (a duplicate ConfigMap key). With `database.mode: external` the chart cannot know the size: set `api.config.DB_STORAGE_CAPACITY_BYTES` as a quoted string (`DB_STORAGE_CAPACITY_BYTES: "107374182400"`); an unquoted number is parsed by Helm as a float and renders as `1.073741824e+11`, which the api rejects (`db.size` reads `na`, with only a boot warning). In simple mode the PVC comes from a StatefulSet volume claim template, so the rendered capacity is the size at creation; after expanding the PVC by hand follow the steps in the comment above `database.simple.storage.size` in `deploy/chart/values.yaml`. `task render:db-capacity-check` asserts the rendering offline (needs `helm` and `yq`; CI runs it through `task render:openshift-check`). Docker Compose: `docker-compose.yml` does not pass the variable through, so `db.size` reads `na` until you add `DB_STORAGE_CAPACITY_BYTES` to the api service's `environment`, set to the size you want to budget for the `pgdata` volume.

## History retention (issue #4695)

uzi records three kinds of analytics history that nothing deletes by age by default: [PR merge and close history](pr-history.md), [provider usage history](provider-usage-history.md) (Anthropic and Codex) and [worker capacity samples](worker-capacity-samples.md). Age-based expiry is opt-in.

| Var | Default | Notes |
|---|---|---|
| `UZI_HISTORY_RETENTION` | *(unset, off)* | A Go duration (`720h`; there is no `d` unit, so 30 days is `720h`). Unset, empty, `0` and `0s` all mean off: nothing is deleted and the pass does no database work. The minimum is `24h`; there is no maximum. A negative, shorter-than-`24h` or malformed value **aborts boot** with an error naming the setting (`parseHistoryRetention` in `api/internal/config/config.go`). uzi suggests no age: choose one that matches how long you need the history. |

**Helm.** There is no first-class chart value. Set it in the freeform `api.config` map, as for the other settings in this file, for example `api.config.UZI_HISTORY_RETENTION: "720h"`.

### What is deleted

The `history_retention` sweeper pass (`api/internal/historyretention/retention.go`) deletes ordinary history older than `statement_timestamp() - UZI_HISTORY_RETENTION`, a cutoff read from the database clock:

| Table | Expiry column | Rows never deleted |
|---|---|---|
| `pr_history_events` | `observed_at` | `first_merge` events |
| `anthropic_usage_samples` | `bucket_start` | none |
| `codex_usage_samples` | `bucket_start` | none |
| `worker_capacity_samples` | `bucket_start` | none |

`pr_history_heads` is never touched. The protected records (`pr_history_heads` and `first_merge` events) keep the existing repository cascade, and the owner and repository cascades are unchanged by this setting.

**Deletes are irreversible.** A database backup taken before you enable it is the only recovery.

### Growth, to size an age

Measured on PostgreSQL 17 with synthetic data; they are figures to size from, not predictions for your workload.

- PR history: about 223 B per `pr_history_events` row and about 206 B per `pr_history_heads` row (10,000 PRs, 3 events each). Heads grow by one per PR uzi records (any state); kept `first_merge` events grow by one per merged PR.
- Anthropic usage: about 22.9 MB per identity-year.
- Codex usage: about 70 MB per typical identity-year and 224 MB for the largest measured; a less compressible admissible sample takes more still.
- Worker capacity: about 22 MiB per worker-year (218 B per row).

The per-profile tables are in [provider usage history](provider-usage-history.md#growth) and [worker capacity samples](worker-capacity-samples.md#growth).

### Cost per tick and how a backlog drains

- Each sweeper tick spends at most a 2 s client budget. A cross-replica session advisory try-lock lets a second replica skip the tick.
- Each tick deletes at most 1000 rows per table, oldest first, and the starting table rotates between ticks.
- Each batch runs with a 300 ms statement timeout and a 200 ms lock timeout. On a statement timeout the table's batch halves (floor 50 rows) and the size that timed out is remembered: the batch then grows back below that size for 20 successful ticks before it probes upward again. A warning names the table after 5 consecutive timeouts, and also when it keeps deleting full batches below the maximum (every 20th), which means a backlog may be growing.
- A table whose 50-row batch still exceeds 300 ms makes no progress, and the warning names it.
- The first enable drains at most 1000 rows per table per tick. With full batches, that outpaces the stated sample workload of about 1000 rows per minute per table only while `SWEEP_INTERVAL` (default `15s`) is under 60 s. That is a theoretical ceiling: actual drain depends on the cadence, the committed batch sizes and failed ticks.

Measured (PostgreSQL 17, 1M-row synthetic fixtures, compressed time; one workload, so indications only): with the shipped indexes there were no statement timeouts in a backlog drain or a churn run on any of the four tables. In a 5-minute real-engine smoke (about 30,000 to 35,000 expired rows per table on the 1M-row fixtures, no writer) the slowest tick took 35 ms and 20,000 rows were deleted per table in 20 ticks. A cold first batch on one table took under 16 ms including open and close (the delete statement under 14 ms); "cold" there means emptied PostgreSQL buffers, not an emptied host cache. PostgreSQL 16 was not measured.

### Indexes and the boot-time build

Migrations 00555 to 00558 add four btree indexes: `pr_history_events (observed_at) WHERE NOT first_merge`, and one on `bucket_start` for each of the three sample tables. They are built with `CREATE INDEX CONCURRENTLY` at boot, one non-transactional migration each, and they are built and maintained **even while retention is off**. The migration comments carry the measurements behind the choice of btree over BRIN. Migration 00567 adds one more build of the same kind, a partial unique index on `run_user_inputs (client_ref) WHERE client_ref IS NOT NULL` (PRD #4847); it is not a retention index and is built regardless of the retention setting.

- **Do not drop them.** Without a valid index each batch sorts every expired row and will likely hit the statement timeout.
- **The build can be slow.** `CREATE INDEX CONCURRENTLY` waits for transactions that modified the table before each of its two scans, then for every transaction holding an older snapshot, and the four builds run back to back. While one runs it blocks VACUUM and autovacuum on that table, and the index's write-ahead log is shipped to replicas.
- **The API is down during the build anyway** (the chart's api Deployment uses `Recreate`), so the upgrade is not zero-downtime.
- **A slow or blocked build can crash-loop the API.** The chart's `startupProbe` allows 300 s (`periodSeconds: 5` times `failureThreshold: 60` in `deploy/chart/values.yaml`); the kubelet kills a pod that is still migrating after that. On large tables, or with long-running database clients, raise `api.startupProbe.failureThreshold` for the upgrade.
- **Building the index by hand first does not help.** The migration drops and rebuilds a same-named index that no migration recorded.
- **Recovery** from an interrupted build is to restart the API: the migration is re-run from its `DROP INDEX`.
- **Exactly one migrating API process per database**, on every deployment path. The migration relies on a single migrator, and two at once can drop each other's build. For the chart that means `api.replicaCount: 1` during the upgrade, which the chart does not enforce; for Docker Compose, one stack per database.
- **Decision (#4788): the existing concurrent builds stay on the boot path.** This covers only the 24 migrations, from 00208 to 00567, that run `CREATE INDEX CONCURRENTLY` (or `CREATE UNIQUE INDEX CONCURRENTLY`) in SQL. It is not a rule for future migrations. Goose runs at boot before the API serves, and moving builds off that path would need a new background-migration mechanism with its own ordering, recovery and readiness semantics. The limits above still apply: one migrating API per database stays an operator prerequisite the chart does not enforce, and raising `api.startupProbe.failureThreshold` only lengthens the startup window. A build waiting on a long-running transaction continues once that transaction ends (find it in `pg_stat_activity`); if the startup probe killed the pod or the build failed meanwhile, restart the API, which re-runs the migration from its `DROP INDEX`. A unique build that fails on duplicate keys fails again on every retry until the duplicates are resolved.
- **Direct database connection.** The retention pass holds one pinned connection for its session advisory lock, so a direct connection to PostgreSQL is assumed, with no transaction-mode pooler between the API and the database.

### Long-held snapshots slow retention

Long-running or idle-in-transaction sessions, `pg_dump`, and lagging replicas with `hot_standby_feedback` on hold back vacuum and slow every batch, and can make it time out until they end. Retention then resumes by itself.

## Run-usage history refold (PRD #1079)

Each Claude Agent SDK `query()` call reports only its own leg's cost, not a session
total. Before PRD #1079 the per-run token/cost ledger keyed every leg by the same
`(run, session, model)` and kept only the largest, under-counting a multi-iteration
run's cost 2x–3.8x. The fix keys each leg by its position in the run's `init`-frame
history; a one-off boot pass re-folds every run that existed before the migration so
its stored total becomes the sum of its legs. The pass is self-scoping — a run created
after the upgrade is born refolded and is never touched — so these knobs only matter on
the first boots after upgrading.

| Var | Default | Notes |
|---|---|---|
| `UZI_USAGE_REFOLD_ENABLED` | `true` | Kill-switch for the boot-time history refold. `false` skips it entirely (the incremental fold still keeps new runs correct; pre-migration runs keep their under-counted totals until a boot with this enabled). Like the other control switches, a set-but-unparseable value **aborts boot** rather than silently defaulting to on. |
| `UZI_USAGE_REFOLD_BATCH` | `50` | How many pending runs the refold processes per batch (each run is its own transaction, so this bounds outstanding rewrites, not one query's size). A per-run failure marks nothing and is retried on the next pass. A set-but-malformed or non-positive value **aborts boot** rather than silently defaulting, so a tuning typo is loud. |

## Database query plans (issue #1620)

**Symptom.** `/api/runs` (the run list backing the web board and TUI) times out with
"could not refresh: cannot reach uzi … context deadline exceeded", while the database
itself is healthy. This came from PostgreSQL's query planner: pgx caches statements
server-side, and after five executions PostgreSQL may switch a prepared statement to a
generic plan, planned without that call's actual parameter values. A run list that
`LEFT JOIN`ed the `run_usage_totals` view onto a generic plan's row estimate could
nested-loop the view once per run row instead of folding it once, turning a 60 ms query
into 10+ seconds.

**A release with this fix needs no configuration change.** The run list no longer joins
`run_usage_totals`; the page's usage is fetched separately, keyed by the page's run ids,
a query shape PostgreSQL pushes to an index scan under either plan. See
[ADR-1620](../adr/1620-custom-plan-cache-mode.md) for the full measurement and the
durable query-shape rule new consumers of the view must follow.

**Stopgap for an instance still on an older release.** Force PostgreSQL to plan every
execution with the actual parameter values, which forecloses the whole failure class at
the cost of planning on every call:

```sql
ALTER ROLE <app-role> SET plan_cache_mode = force_custom_plan;
```

This applies only to **new** connections, so restart the `api` for it to take effect on
the pool. It is a real trade, not a free fix: the ADR's measurement found it roughly
triples the per-call time of the worker claim and the message append, two of the
hottest paths in the system. Revert it once you've upgraded past the fix:

```sql
ALTER ROLE <app-role> RESET plan_cache_mode;
```

A per-connection alternative to the role-wide `ALTER ROLE`: a `plan_cache_mode=...` key
in `DATABASE_URL` is kept by pgx as an unrecognized DSN parameter and passed to
PostgreSQL as a connection runtime parameter, so it applies only to connections made
with that DSN.

## API memory limit and `GOMEMLIMIT` (issue #4910)

Helm only. The chart sets `GOMEMLIMIT`, the Go runtime's soft heap limit, on the api
container to **90% of `api.resources.limits.memory`**, rounded down, as a plain byte count.
A hard container limit alone lets a large live heap grow past it between garbage
collections; the soft limit makes the collector work harder first. It is a soft limit and
does not replace sizing the container limit for the api's peak (see
[API memory budget](#api-memory-budget-issue-4910), which sizes the chart's default limit).
`docker-compose.yml` does not set `GOMEMLIMIT` for the api.

With the chart's default `limits.memory: 6Gi` the api gets `GOMEMLIMIT=5798205849` (about
5.4 GiB). The value is derived on every render from the limit you set, so changing the limit
changes the soft limit with it (`1Gi` gives `966367641`, `2Gi` gives `1932735283`).

The entry is rendered only when **all** of these hold:

- `api.resources.limits.memory` is set.
- Neither `api.config` nor `api.secretEnv` has a `GOMEMLIMIT` key. A chart `env:` entry takes
  precedence over `envFrom`, so a derived entry would otherwise silently override your
  `api.config.GOMEMLIMIT`; with a `GOMEMLIMIT` in either map the chart renders no derived
  entry at all.
- The limit is written in a supported spelling (below) and the derived value is above zero
  (a limit of `0` or one byte renders nothing, since `GOMEMLIMIT=0` is a zero-byte soft limit).

**Supported spellings.** A decimal number with an optional fractional part (`1.5Gi`),
followed by nothing, a binary suffix (`Ki` `Mi` `Gi` `Ti` `Pi` `Ei`), a decimal suffix
(`n` `u` `m` `k` `M` `G` `T` `P` `E`), or a decimal exponent (`e` or `E`, an optional sign
and an integer from `-9` to `18`, such as `1e9`). The byte count is rounded up to a whole
byte and capped at 2^62 before the 90% step, so `1500m` (1.5 bytes) is 2 bytes and derives
`1`, and `1Ei` derives `1037629354146162278`. A plain number is a byte count
(`1073741824` derives `966367641`).

**Limitation: an unsupported spelling gets no derived default.** A limit written in a form
outside that grammar (`1GiB`, `.5Gi`, `1e19`, anything Kubernetes itself would refuse)
renders no `GOMEMLIMIT` and **never fails the render**; the limit is still rendered into the
container's `resources` as written. Set `api.config.GOMEMLIMIT` yourself in that case, for
example `api.config.GOMEMLIMIT: "966367641"` or `"900MiB"` (quote it so Helm keeps a
string). To keep the Go default (no soft limit) while a memory limit is set, set
`api.config.GOMEMLIMIT: "off"`.

**Caveat for `api.secretEnv`.** The chart renders every `api.secretEnv` entry as a
`secretKeyRef` with `optional: true`. A `GOMEMLIMIT` entry whose Secret key is missing
therefore starts the api with **no** `GOMEMLIMIT` at all; the derived default does not step
in, because the key is reserved to your entry. Prefer `api.config.GOMEMLIMIT` unless the value
must come from the Secret.

`task render:api-memory-check` asserts all of the above offline, with exact values per
spelling (it needs `helm` and `yq`; CI runs it through `task render:openshift-check`).

## API push broker scratch (issue #4910)

The api's checkpoint push broker fetches repository content from the forge (a shallow base
snapshot per destination ref) and applies the worker's pack on top of it before it publishes.
The broker's object store, that fetched content, lives on **disk**, in a private directory
the broker creates for each request and removes when the request ends (a held-publication or
terminal-preservation request keeps its directory until after its send). The uploaded pack
and the pack parser's per-object index stay in the api's memory. The scratch budget counts
**disk bytes only**; the memory the publication paths take is sized separately, in
[API memory budget](#api-memory-budget-issue-4910).

| Variable | Default | Notes |
|---|---|---|
| `UZI_BROKER_SCRATCH_DIR` | the OS temp directory (`os.TempDir()`) | A directory the api can write to. The api creates `uzi-pushbroker` (mode `0700`) inside it and refuses to boot unless that is a real directory owned by the api's user with no group or other access, and unless it can take an exclusive lock on it, because two processes must never share a scratch root. At boot it removes the `req-<32 hex>` directories a previous process left behind. |
| `UZI_BROKER_SCRATCH_BYTES` | `2147483648` (2 GiB) | The process-wide scratch budget, shared by every concurrent request, in plain decimal bytes (no suffix). |
| `UZI_BROKER_SCRATCH_REQUEST_BYTES` | `1073741824` (1 GiB) | One request's budget, in plain decimal bytes. It must not exceed `UZI_BROKER_SCRATCH_BYTES`: the api refuses to boot otherwise. |

`docker-compose.yml` sets none of them, so a compose api runs on these defaults.

### Helm: `api.brokerScratch.sizeLimit`

The chart has one knob, `api.brokerScratch.sizeLimit` (default `2Gi`). It is the `sizeLimit` of
a **disk-backed** `emptyDir` (never `medium: Memory`), mounted at
`/var/lib/uzi/broker-scratch` in the api container only. The chart derives the three
variables from it:

| `sizeLimit` | `UZI_BROKER_SCRATCH_DIR` | `UZI_BROKER_SCRATCH_BYTES` (50%, rounded down) | `UZI_BROKER_SCRATCH_REQUEST_BYTES` (the smaller of 1 GiB and the total) |
|---|---|---|---|
| `2Gi` (default) | `/var/lib/uzi/broker-scratch` | `1073741824` | `1073741824` |
| `4Gi` | `/var/lib/uzi/broker-scratch` | `2147483648` | `1073741824` |
| `1Gi` | `/var/lib/uzi/broker-scratch` | `536870912` | `536870912` |
| `512Mi` | `/var/lib/uzi/broker-scratch` | `268435456` | `268435456` |

The three variables are **reserved**: setting any of them in `api.config` or `api.secretEnv`
fails the render. A container `env:` entry takes precedence over `envFrom` (which carries
`api.config`), and of two entries with one name the later wins (the chart renders its own
after `api.secretEnv`), so your value would be silently overridden: the setting would look
applied and not be. The chart also fails the render when:

- **`sizeLimit` leaves less than a 256Mi margin.** The render requires `sizeLimit` minus the
  total budget to be at least `256Mi`. At the 50% budget that means `sizeLimit` of `512Mi` or
  more (`511Mi` fails).
- **`sizeLimit` is not a supported spelling.** The budget cannot be derived from it, so,
  unlike `GOMEMLIMIT` above, the render fails and asks for a supported spelling. The
  grammar is the one under "Supported spellings" above (`2Gi`, `2048Mi` and `2147483648`
  work; `2GiB` does not).
- **`api.resources.limits.ephemeral-storage` is set and is below `sizeLimit` plus `256Mi`**
  (the render's floor is `2304Mi` with the default `sizeLimit`; `2303Mi` fails the render). A limit
  written in an unsupported spelling (`3GiB`) fails the render too, so it cannot bypass the
  rule. An unset limit is not checked.

`api.resources.requests.ephemeral-storage` defaults to `2560Mi`: the default `sizeLimit` plus
the 64Mi `/tmp` volume and headroom for container logs. The chart does not tie the request to
`sizeLimit` or to a limit, so raise it when you raise `sizeLimit`.

**A limit you set must be at least the larger of `sizeLimit` plus `256Mi` and
`api.resources.requests.ephemeral-storage`.** The render enforces only the first. The
Kubernetes API server enforces the second: it rejects a container whose request is above its
limit, and the chart does not check that. With the defaults (`2Gi`, request `2560Mi`) the
larger is `2560Mi`, so `3Gi` is a valid limit. A limit from `2304Mi` up to (not including)
`2560Mi` passes the render, but the API server rejects the Deployment unless you also lower
the request to at most that limit.

### What the budget is, and what it is not

**The budget is a margin, not a filesystem-proof bound.** The broker reserves bytes before it
writes and, after each phase (the fetch and install, and the worker-pack apply), raises a
request's charge to the allocated size it measures on disk. Allocation that the reservations
under-count until the next measurement is covered **only by the margin** between the budget
and `sizeLimit`. That includes filesystem metadata, directory growth and, on XFS, speculative
preallocation. The measurement is also a check: a request it finds over a budget is refused
like a refused reservation (see [When the scratch is full](#when-the-scratch-is-full-busy)),
but only after the bytes are on disk, so the refusal does not replace the margin.

- **XFS:** the speculative preallocation of a single fetch near its budget can transiently
  use up the whole margin. Exceeding the `emptyDir` `sizeLimit` evicts the api pod, and the
  api is a single replica. This is disclosed, not prevented: on XFS, use a larger
  `sizeLimit` (the budget follows it), so the margin grows with it.
- **Node disk:** repository content sits on the node's disk while a request runs, and
  after an api crash until the next boot reclaims it. Size the node's ephemeral storage for
  `sizeLimit`, and keep the pod's `ephemeral-storage` request at or above it (the chart
  enforces `sizeLimit` plus `256Mi` only on a limit you set).
- **Node-pressure eviction:** kubelet can evict the pod for node disk pressure before
  any `ENOSPC` reaches the api, and the broker does not control that.

### When the scratch is full: `busy`

A publish that cannot get scratch is **refused before anything is sent to the forge**, and
answered as a busy skip that the caller retries: the live checkpoint publish answers `200`
with `{"published": false, "ref": "", "skipped": "busy"}`, and the held-publication and
terminal-preservation routes answer `429` `busy` with `Retry-After: 5`. This covers:

- a request whose scratch need passes **its per-request budget** (a repository whose base
  snapshot is larger than the per-request budget gets `busy` on every attempt: retrying does
  not help, and the chart caps the per-request budget at 1 GiB);
- a fetched base snapshot that **declares more than 500,000 objects**, which the broker
  refuses as soon as the pack header arrives, before downloading the rest;
- a **phase-end measurement that finds the request over a budget**. After the fetch and
  install, and after the worker-pack apply, the broker walks the request's directory and
  raises the request's charge to what it finds. When the charge is then over the request's
  budget, or when that raise found the process total over its budget (whichever request's
  charge put it there), the request is refused the same way, although every reservation it
  made was granted: what the walk finds is allocation written around the counter and
  directory growth. A walk that raised nothing is never refused for the total. The refusal
  comes before any invoke marker, terminal binding or send, and the raised charge stays
  until the request's verified cleanup; and
- the **process-wide total** being exhausted by other requests, which clears as they finish.

A per-request budget or object-count refusal logs a warning carrying the repository's UUID.
A live publish of a tip that the origin already holds (it would otherwise end with the logged
outcome `already_current`) is answered `busy` too when its fetch overran, because the
measurement that ends the fetch runs before the check for a tip the origin already holds.

The held-publication and terminal-preservation routes already answered this same `429`
`busy` **before** reading the body when no upload slot was free. A scratch refusal answers
the same status, `Retry-After` and body **after** the body is read, and before the service
writes any publication row, invoke marker or terminal binding, so a refused request leaves
no record behind and the worker's retry starts afresh. A terminal tip that only the
fetched base snapshots push past 500,000 objects used to be refused with the definitive
`422` `walk_too_large` and now gets this retryable `429` `busy`; a tip that passes 500,000
objects only because of the worker's own pack still gets the `422`.

**A disk error is not `busy`.** An I/O error from the scratch disk (`EIO`, `EACCES`,
`EROFS` and the like; not a missing file, and `ENOSPC` is the budget refusal above) is
recorded for the request and answered as a **retryable** fault instead of a definitive
refusal: the live checkpoint publish answers `500` (the class of any other fetch error), and
the held-publication and terminal-preservation routes answer `503` `forge_unavailable` with
`Retry-After: 30`. A recorded disk error therefore does not become a stored `foreign_tip`,
`pack_invalid` or `ci_config_guard` refusal. A persistent one (a volume the api cannot write,
say) makes every publication retry instead of refusing, and the api logs the errno once per
request so the cause is visible.

**A fetched pack is installed only if it is intact to its last byte.** Before it installs a
pack the forge sent, the broker checks that the pack's last 20 bytes are the checksum the
parser computed and that the SHA-1 of every byte before them equals it. The parser stops at
the trailer it finds and never reads past it, so a valid pack followed by more bytes (a
second trailer, say) passed the first check alone; the whole-file check refuses it. The
refusal is an install error, retryable and not `busy`: it is answered as a disk error is
(the live publish `500`, the held-publication and terminal-preservation routes `503`
`forge_unavailable` with `Retry-After: 30`), and nothing is sent to the forge. It applies to
fetched packs only; the worker's pack is applied through the parser under the pack caps.

**Degraded mode.** At boot, after it removes what a previous process left, the api scans
what remains in the scratch directory so it can charge that against the total. If that scan
fails, or if the api could not list the scratch's private root to remove what a previous
process left, the api starts **degraded**: it charges the whole total, and every publication
is answered `busy` (the same answer as above, so callers see no difference), with
`scratch_degraded=true` in the api's logs. A background rescan, at most every 60 seconds,
ends the degraded mode as soon as it succeeds, and it queues the leftover request
directories it finds for removal; the api logs an ERROR when it enters and an INFO when it
recovers. A scratch cleanup the api could not verify is likewise retried in the background,
and its bytes stay charged until it succeeds.

`task render:api-memory-check` also asserts the render rules above (exact bytes per
`sizeLimit`, the margin and ephemeral-storage refusals with their messages, and the reserved
keys).

## API memory budget (issue #4910)

The chart's default api memory limit is **6Gi** (`api.resources.limits.memory`, raised from
`1Gi`), set from measurements and not from a rule of thumb: the measured budget `G` is 3.87 GiB
(3968.0 MiB) and the default leaves headroom over it. `6Gi` was first chosen from an earlier run
of the same harness (`G` about 3.9 GiB) whose raw records were lost. A fresh 8 GiB run then
re-measured every term (`G` 3804.7 MiB), and the full 60-case matrix at 6 GiB and at 5 GiB, run
on the code this change ships with the chart's scratch budget, re-validated the limit. `G` is taken from
each full-matrix set's own terms (3968.0 MiB at 6 GiB, 3727.8 at 5 GiB, 3804.7 at 8 GiB), and
the budget is the largest, the 6 GiB one. `6Gi` is not the smallest limit that passed: `5Gi`
passed the same checks, and `4Gi` was not run. `6Gi` was kept over `5Gi` because `G` is 71.8% of
90% of `6Gi` against 86.1% of 90% of `5Gi` (73.2% against 87.8% with each `P` term taken at its
largest over the five candidate sets, `G` 4047.5 MiB, see "Noise" below), and `B` = 320 MiB is
an assumed, unmeasured baseline. `GOMEMLIMIT` is rendered at 90% of the limit
(`5798205849` bytes, about 5.4 GiB; see [API memory limit and `GOMEMLIMIT`](#api-memory-limit-and-gomemlimit-issue-4910)).
`api.resources.requests.memory` stays `320Mi`, so the pod is Burstable: the scheduler places it
by the request, and running above the request raises its eviction risk under node memory
pressure.

### What the limit covers

The limit is sized for the three publication routes below running at once: **one live upload
plus up to four held or terminal publications**, overlapping.

| Route | Admission | Beyond the cap |
|---|---|---|
| Live checkpoint publish, `POST /api/worker/runs/{id}/publish` | One upload at a time per api process | A request waits up to 3 s for the slot. If it is still taken, the body is drained (capped at the 64 MiB pack limit, discarded as it arrives). Only a completed drain answers `200` `{"published": false, "ref": "", "skipped": "busy"}`: a body over the cap answers `413`, one not fully received by the upload deadline `408`, and any other read failure `400`. It is not queued beyond that wait. |
| Held publication and terminal preservation, `POST /api/worker/runs/{id}/held-publication` and `.../terminal-preservation` | One pool of 4 per api process, and one in flight per authenticated worker | `429` `busy` with `Retry-After: 5`, before the body is read (the broker's scratch can also refuse a request after it; see [When the scratch is full](#when-the-scratch-is-full-busy)). |

The live slot is taken before the body is read and held until the publish returns (its
detached tail included), and a client that cancels does not free it, so a cancelled upload
still holds the slot while the work behind it runs. Both caps are fixed in code, not chart values: a
release that raises either one must raise this limit with it. Which run gets the one live slot
is a fairness question (#3892) that this budget does not address: any authenticated worker can
hold it for its upload (up to 60 s) plus the time the publish itself takes.

### What was measured

The terms below were measured for issue #4910 with `scripts/broker-mem-evidence.sh` (build tag
`brokermemevidence`). Each case runs in its own container with `--memory` and swap set to the
limit under test, `GOMEMLIMIT` at 90% of it and the default `GOGC`. The broker's scratch is a
plain host directory (ext4) and the git fixtures are served from the host, outside the
container's cgroup. An observer inside the container samples `memory.stat` and `memory.events`
every 10 ms, so the Go heap and the cgroup's memory are recorded separately.

- **Gate** is `anon + shmem + kernel + sock + file_dirty + file_writeback`: the memory the
  kernel cannot simply drop. `memory.peak` is the kernel's own high-water mark and also counts
  clean page cache.
- **Δ** is a peak minus the container's own idle baseline. The gate Δ subtracts the idle
  gate (12.5 to 16.7 MiB in the scratch-write control's records, both trees); the idle
  `memory.current` in the same records is 12.7 to 18.1 MiB.
- **Every figure is one sample.** Five candidate sets ran the same fixtures: the full matrix
  at 8 GiB, two earlier 25-case selections at 6 GiB and 5 GiB, and the full matrix at 6 GiB and
  5 GiB on the code this change ships (below). The six cases that drive `G` and Δ_max (the three depth-50
  singles, `hmix-full-D50x32` and, for `P_svc`, `hmix-full-O64` and `mix-c`) differ between
  the five sets in gate Δ by 70.7 MiB (`single-live-D50x32`), 56.1 (`single-held-D50x32`),
  64.3 (`single-term-D50x32`), 56.6 (`mix-c`), 108.5 (`hmix-full-O64`) and 187.0 MiB
  (`hmix-full-D50x32`). A full-matrix set differs from the earlier selection at the same limit
  by up to 173.6 MiB in gate Δ and 170.0 MiB in `memory.peak` (`hmix-full-D50x32` at 6 GiB)
  and 181.9 MiB in Go heap Δ (`mix-a` at 5 GiB), with the harness self-test `selftest-oom`
  (killed on purpose) left out; that difference combines the code change, the
  scratch budget and run-to-run noise. The same binary and budget at 5 GiB and at 6 GiB
  differs by up to 183.5 MiB in gate Δ (`hmix-full-D50x32`, lower at 5 GiB) and 103.1 MiB the
  other way (`mix-a`), again without `selftest-oom`. The comparison column of the heap table below is the in-memory object
  store this change replaced, built from the commit before it.
- **What ran.** On an earlier revision of this change (before the phase-end overrun refusal
  and the whole-pack check; "the earlier revision" below) the candidate and the in-memory
  store (the commit this change branched from, 6e8d7ab5d, plus the harness) each ran the full matrix
  at 8 GiB (60 cases, all valid; the in-memory store's `hmix-full-D50x32` was OOM-killed even
  there), the candidate also ran a 25-case selection at 6 GiB and at 5 GiB (all valid) and,
  with the in-memory store, both trees ran a 1 GiB pass of the singles, the broker mixes, the
  scratch-write control and the self-test (15 cases per tree; one candidate record was invalid
  and its rerun is valid). On the code this change ships (built from a clean tree) the candidate
  then ran the full 60-case matrix at 6 GiB and at 5 GiB (see "Confirmation": 120 records, all valid,
  none re-run, and the self-test the only case that did not end `ok`). `4Gi` was not run.
- **The scratch budget.** The 6 GiB and 5 GiB full matrices ran on the chart's budget at its
  default `sizeLimit`, 1 GiB in total and 1 GiB per request (the harness's `--scratch-total`
  and `--scratch-request`; all 120 records logged 1024 MiB for both at boot). The five-way
  mixes' scratch peaked at 616.0 MiB (60.2% of the total) and no case was refused for scratch:
  no record carries a scratch-refusal identifier and no call has an error (the `busy` answers
  in `hmix-live4` and `hmix-live4p` are the live slot's). The 8 GiB set and the two 25-case
  selections ran on the earlier revision on the broker's built-in default instead, 2 GiB in
  total and 1 GiB per request (the harness left it unconfigured), with the same 616.0 MiB peak.
- The environment was one Linux 6.12 host (ext4 scratch, Go 1.27.4, transparent huge pages
  `always`). The containers saw 24 CPUs (`GOMAXPROCS` 24, no CPU cap). Page-cache behavior
  depends on the kernel and filesystem, so treat the page-cache figures as that host's.

**Heap against object count, bytes and chain depth** (Go heap Δ in MiB at an 8 GiB container,
where no limit bites on these single-request series; the 8 GiB set, on the earlier revision
and the broker's built-in scratch budget):

| Axis | Disk scratch (this change) | In-memory store (before) |
|---|---|---|
| Fetched tip bytes, 16 to 256 MiB of 64 KiB blobs | 1.7 to 3.1 (flat) | 24.7 to 364.1 |
| Fetched objects, 10,023 to 500,000 (the cap) | 5.6 to 245.0 (414.2 to 590.6 B per object, 513.7 at the cap) | 7.5 to 367.4 (619.4 to 788.2 B per object, 770.5 at the cap) |
| Largest object, 8 to 96 MiB | 9.5 to 97.6 (1.00 B per B) | 32.9 to 468.5 (4.95 B per B) |
| Delta chain of depth 1, 10, 50 of 8 MiB objects | 25.5, 113.6, 272.3 | 51.1, 180.4, 710.5 |
| Delta chain of depth 1, 10, 50 of 32 MiB objects | 97.5, 385.5, 448.4 | 233.2, 712.3, 2811.7 |
| 200,001 advertised refs | 66.3 (347.6 B per ref) | 68.4 (358.4 B per ref), about the same |

In the measured tip-bytes series (16 to 256 MiB), fetched blob contents therefore no longer
accumulate on the heap as the tip grows. What remains is the parser's per-object index (the
count row), one buffer per object being inflated (the largest-object row) and the buffers of
a delta chain (the depth rows), which grow with depth but sublinearly in the measured range
(depth 1 to 50 is a factor of 10.7 at 8 MiB objects and 4.6 at 32 MiB objects). The 6 GiB
set on the chart's budget measured depth 1, 10 and 50 at 25.5, 113.5 and 256.3 MiB for 8 MiB
objects and 97.5, 417.6 and 512.3 MiB for 32 MiB objects (a factor of about 10 and 5.3). The
gate Δ of the tip-bytes series still grows about 1.03 MiB per MiB of tip (19.3 to 266.6 MiB), but
that growth is the dirty scratch pages the gate counts, not heap (see "Scratch page cache"
below).

**The delta depth is measured on the pack the api installed.** For every broker-level record
with a delta chain (`live-D*` and the `single-*-D50x32` cases, 15 records across the 8 GiB,
6 GiB and 5 GiB sets) the harness scans the pack the broker installed in its scratch, follows
`OFS_DELTA` and `REF_DELTA` entries to their bases, and fails the case unless the longest
chain equals the depth the fixture was designed for. All 15 match (depth 1, 10 and 50; the
depth-50 pack holds 54 objects), and each also matches the depth of a host-side replica of
the fetch. The handler-level cases (`hmix-*`, `hterm-*`) fetch the same depth-50 fixture but
their records carry no installed-depth measurement of their own. The in-memory store installs
no pack, so the comparison column has no installed depth.

**Terminal body decode.** A terminal-preservation body is decoded in memory before the broker
sees its pack. The harness reports the peak up to the end of that decode apart from the whole
request's peak. On the candidate at 8 GiB (the 8 GiB set), with the escaped body (90,522,967 bytes, 1,601,802
escaped characters; within 4,097 bytes of the 90,527,064-byte body cap), the decode phase
reaches a gate Δ of 287.1 MiB on the 64 MiB-tip fixture and 291.6 MiB on the depth-50 fixture,
against 190.3 and 192.6 MiB for the same pack in a plain body (82,513,957 bytes): the escaped
body costs 96.8 and 99.0 MiB more during the decode. The whole requests peak higher, at 422.0
and 633.5 MiB (escaped) and 445.6 and 616.9 MiB (plain), so the decode phase is 68%, 46%, 43%
and 31% of the whole request's gate Δ (escaped 64 MiB-tip, escaped depth-50, plain 64 MiB-tip,
plain depth-50). The decode-phase heap Δ is 337.5 MiB (escaped) and 251.2 MiB (plain) against
392.9, 571.4, 384.0 and 574.9 MiB for the whole requests. Both bodies reached the broker, and
the decoded pack was identical to the one sent.

### The measured terms and the budget

**Terms** (gate Δ in MiB). Each full-matrix set gives its own terms and its own `G`; the budget
is the largest `G`, the 6 GiB set's, and the other two sets are shown beside it. The worst
fixture of each class is a delta chain of depth 50 of 32 MiB objects with a near-cap 59 MiB
worker pack:

| Term | Meaning | 6 GiB, chart budget (the budget) | 5 GiB, chart budget | 8 GiB, built-in budget |
|---|---|---|---|---|
| `P_live` | One live publish | 700.0 | 635.8 | 706.5 |
| `P_held` | One held publication | 642.9 | 635.9 | 639.4 |
| `P_term` | One terminal preservation | 683.9 | 655.5 | 635.8 |
| `P_svc` | The service layer, per call (derivation below) | 42.48 | 29.96 | 44.07 |
| `G` | The budget (formula below) | **3968.0** | 3727.8 | 3804.7 |

The other singles are smaller (6 GiB set): 500,000 fetched objects gives 380.9 live and 378.9
held (the terminal case, on the largest snapshot its walk completes, 499,990 objects, gives
447.5); a 200,001-ref advertisement gives 300.2 live and 324.8 held; a 12,001-ref terminal
advertisement gives 301.8.

**`P_svc`.** With stub brokers the service layer costs 0.35 to 0.93 MiB per call on a single
call and 1.25 MiB per call in a five-way mix (6 GiB set; 0.27 to 0.32 MiB on a single call at
8 GiB). The full path (real handlers, real broker, production-wired service, Postgres) is
larger: on the 64 MiB-tip fixture at 6 GiB, one live plus two held plus two terminal
publications (`hmix-full-O64`) cost 212.4 MiB more than the broker-only mix of the same
composition started together (`mix-c`): 1820844032 - 1598132224 = 222711808 B. The same pair
measured 149.8 MiB more at 5 GiB on the chart's budget and 220.4 MiB more at 8 GiB (the largest
of the three gaps), and 61.1 and 127.4 MiB more in the earlier 6 GiB and 5 GiB selections.
`mix-d`, the same composition staggered 100 ms, gives gaps of 102.6, 53.8 and 88.0 MiB at 6, 5
and 8 GiB (-34.3 and 99.6 in the selections), smaller than the 212.4 used. No broker-only mix
ran on the depth-50 fixture. The gap contains everything the handlers add beyond the service
(the HTTP body read, the JSON decode and the terminal-body decode), not the service alone, and
the evidence does not isolate the cause. Each set's `G` uses its own gap, spread over the five
calls; the 6 GiB set's is 222711808 / 5 = 44542362 B = **42.48 MiB per call**, 34 times the stub
figure. With the stub-broker figure (1.25 MiB per call) the same formula gives `G` = 3761.8 MiB
(3.67 GiB), so this choice adds 206.1 MiB.

**The formula.**

```text
Δ_additive = (P_live + P_svc) + 4 × (max(P_held, P_term) + P_svc)
           = (700.0 + 42.48) + 4 × (683.9 + 42.48)          = 3648.0 MiB
Δ_max      = the largest Δ over every candidate case except
             selftest-oom (control-scratchwrite included)   = 3149.9 MiB
G          = B + max(Δ_additive, Δ_max) = 320 + 3648.0      = 3968.0 MiB  (3.87 GiB)
```

The figures come from unrounded byte counts, so recomputing from the rounded terms above
differs by a fraction of a MiB. `B = 320 MiB` is the api's scheduling request, **assumed** as
its baseline and not measured here. `Δ_max` is the largest gate Δ of the 59 candidate 6 GiB
records other than the harness self-test (driven to the limit by design). The scratch-write
control (it writes scratch with no publication; its gate Δ is about 1054 MiB) is one of them
and does not change the maximum: that is the full-path mix of one live, two held and two
terminal publications on the depth-50 fixture (`hmix-full-D50x32`). It is also the largest case
in the 5 GiB and 8 GiB sets (2966.5 and 3092.9 MiB). **`G` binds on the additive model, not on
a measured case**: on that fixture the additive sum is 498.0 MiB above the measured mix (3648.0
against 3149.9; 291.9 MiB above with the stub `P_svc`). The one place the broker-only figures
fall below the full path is the 64 MiB-tip pair (`mix-c` against `hmix-full-O64`), which is
where `P_svc` comes from. The measured-only reference, `B` plus `Δ_max`, is 320 + 3149.9 =
3469.9 MiB (3.39 GiB). Outside the budget: the analytics spike, the evaluation path and the
agent-source sync.

**Noise.** Taking each `P` term at its largest value over the five candidate sets (`P_live`
706.5 from the 8 GiB set, `P_held` 692.0 and `P_term` 700.1 from the 5 GiB selection) with the
largest `P_svc` of the three full-matrix sets (44.07) and the `Δ_max` of 3149.9 gives
`Δ_additive` = 3727.5 MiB and `G` = 4047.5 MiB (3.95 GiB). That is 73.2% of 90% of `6Gi`, 87.8% of
90% of `5Gi` and 109.8% of 90% of `4Gi`, and its smallest passing limit is 4497.2 MiB (4.39
GiB). The `max(P_held, P_term)` term enters `G` four times, so a difference of x MiB between two
measurements of it moves `G` by 4x MiB.

**Against the limit.** The budget is held to the rule that `G` must not exceed 90% of the
limit, that no case's `memory.peak` exceeds 90% of it, and that no case is OOM-killed or
records a `memory.events` `oom` count. The harness self-test (`selftest-oom`) is excluded from
the last two: it is killed on purpose and reaches the limit by design, with `memory.peak` at
100% of it in every set. The
smallest limit that satisfies the first rule is `G / 0.9` = 4408.8 MiB = 4.31 GiB (the next
whole GiB is `5Gi`).

| Container limit | 90% of it (MiB) | `G` as a share of 90% of the limit | Run here |
|---|---|---|---|
| `1Gi` (the previous default) | 921.6 | 430.6% | 15-case pass |
| `4Gi` | 3686.4 | 107.6% (102.0% with the stub `P_svc`) | not run |
| `5Gi` | 4608.0 | 86.1% | 60 cases, the full matrix |
| `6Gi` (the default) | 5529.6 | 71.8% | 60 cases, the full matrix |
| `8Gi` | 7372.8 | 53.8% | 60 cases, the full matrix |

The table uses the budget `G` (3968.0 MiB) at every limit. A limit's own set gives a share no
larger: 80.9% at `5Gi` (`G` 3727.8 MiB), 71.8% at `6Gi` and 51.6% at `8Gi` (`G` 3804.7 MiB).

At `6Gi`, `GOMEMLIMIT` (5529.6 MiB) is 1561.6 MiB (about 1.5 GiB) above `G`, and the container
limit (6144 MiB) is 2176.0 MiB (about 2.1 GiB) above it: `G` is 64.6% of the limit.

**Confirmation.** The disk-store build was run at container limits of 5 GiB, 6 GiB and
8 GiB (`GOMEMLIMIT` at 90% of each). The 5 GiB and 6 GiB runs are the full 60-case matrix on
the code this change ships (built from a clean tree) with the chart's scratch budget (1 GiB in
total and per request); the 8 GiB run is the full matrix on the earlier revision and the
broker's built-in budget:

| Container limit | Cases | OOM outside the harness self-test | `memory.events` `high` and `max` | `pgscan` | Highest `memory.peak`, excluding `selftest-oom` |
|---|---|---|---|---|---|
| `5Gi` | 60, the full matrix | none | 0 | 0 | 3088.4 MiB, 67.0% of 90% of the limit (the full-path mix on the depth-50 fixture) |
| `6Gi` | 60, the full matrix | none | 0 | 0 | 3268.1 MiB, 59.1% of 90% of the limit (the same case) |
| `8Gi` | 60, the full matrix | none | 0 | 0 | 3216.4 MiB, 43.6% of 90% of the limit (the same case) |

All 120 records of the two chart-budget sets are valid, and the record flags
`all_active_at_gate_peak` and `all_active_at_whole_peak` (every request window held the peak)
are true in all of them. Two earlier 25-case selections at 6 GiB and 5 GiB (the earlier revision, built-in budget: the nine
singles, the four broker mixes, the scratch-write control, the harness self-test, the six
handler-level mix cases and the four terminal-body cases) peaked at 3098.1 and 3085.5 MiB in
the same case; the full matrices replace them as the confirmation. A deliberately OOM-killed
case (the self-test) at each limit checks that the harness detects a kill: it recorded one OOM
kill at every limit run (`memory.peak` 6144.0 and 5120.0 MiB in the chart-budget sets). The
`events`, `pgscan` and `memory.peak` columns exclude it; it reaches the limit by design, so its
`memory.peak` is 100% of the limit.

**Why not `1Gi`.** At the previous 1Gi limit the first rule fails by a wide margin: `G` is
430.6% of 90% of 1 GiB (921.6 MiB), 408.2% with the stub `P_svc`. The maintainer raised the
limit instead of cutting slots: they stay at one live plus four held or terminal. A 1 GiB pass
of the singles, the four broker mixes, the scratch-write control and the self-test shows what
that limit does. The disk store was not OOM-killed in any case but the self-test, but the four
mixes and the scratch-write control ran pinned at the limit: `memory.peak` 1024.0 MiB, which
also fails the second rule (the limit is 921.6 MiB at 90%), with 2,846 to 3,415 `max` events
and 179,360 to 216,896 reclaimed pages on the mixes, and 4,133 events and 263,616 pages on the
control. The in-memory store was OOM-killed on the depth-50 fixture of 32 MiB objects (the
single live, held and terminal publishes) and on all four mixes. The disk store's 1 GiB gate Δ
values (940.6 to 974.9 MiB on the mixes) are bound by the limit, which squeezes out the
reclaimable file pages, and are not the demand: the same mixes measure 1521.2 to 1686.9 MiB at
8 GiB, 6 GiB and 5 GiB (1524.1 to 1649.5 MiB in the two chart-budget sets).

### Representative measurements

Eight cases of the 6 GiB set on the chart's scratch budget and the code this change ships,
one per kind of publication and overlap. Go heap Δ and gate Δ are peaks above the idle baseline; `anon` and
`file` are the `memory.stat` values at the sampler's highest `memory.current` sample, and the
scratch peak is the host-side walk of the case's scratch. Wall time is the case's own
`wall_ms`. Every case uploaded the near-cap worker pack (61,885,277 B) once per request:

| Case | Requests | Go heap Δ | Gate Δ | `memory.peak` | `anon` / `file` at the peak | Scratch peak | Wall time | Uploaded |
|---|---|---|---|---|---|---|---|---|
| `single-live-D50x32` | 1 live | 635.4 | 700.0 | 720.6 | 679.4 / 32.0 | 91.1 | 8.87 s | 61,885,277 B × 1 |
| `single-held-D50x32` | 1 held | 580.7 | 642.9 | 695.2 | 604.9 / 82.1 | 91.1 | 8.76 s | 61,885,277 B × 1 |
| `single-term-D50x32` | 1 terminal | 635.5 | 683.9 | 717.9 | 665.8 / 32.0 | 91.1 | 8.77 s | 61,885,277 B × 1 |
| `hmix-live4-O64` | 4 live (1 admitted, 3 `busy`) | 241.1 | 389.6 | 449.7 | 292.0 / 123.1 | 123.2 | 2.85 s | 61,885,277 B × 4 |
| `hmix-live4p-O64` | 4 live (2 admitted, 2 `busy`) | 240.4 | 391.6 | 453.2 | 287.7 / 123.1 | 123.2 | 5.21 s | 61,885,277 B × 4 |
| `mix-c` | 1 live, 2 held, 2 terminal, broker only | 816.6 | 1524.1 | 1559.3 | 884.5 / 615.7 | 616.0 | 3.34 s | 61,885,277 B × 5 |
| `hmix-full-O64` | 1 live, 2 held, 2 terminal, full path | 1097.5 | 1736.5 | 1798.6 | 1149.4 / 615.7 | 616.0 | 4.00 s | 61,885,277 B × 5 |
| `hmix-full-D50x32` | 1 live, 2 held, 2 terminal, full path | 2761.6 | 3149.9 | 3268.1 | 2805.2 / 437.3 | 455.7 | 10.40 s | 61,885,277 B × 5 |

Sizes are MiB. The `single-*` and `hmix-full-D50x32` cases run on the depth-50 fixture of
32 MiB objects; the `O64` cases and `mix-c` run on the 64 MiB-tip fixture.

What a live publish uploads does not follow the fixture it fetches. Across the fetched-tip-bytes
(`O`), largest-object (`L`) and delta-chain (`D`) series (`live-O*`, `live-L*`, `live-D*`, 63
records over the three full-matrix sets) the worker's delta is one small commit of 4 objects
whose largest object is 210 B, in a pack of 321 to 324 B, while the fetched tip ranges from
8 MiB to 1.6 GiB. The series differ in the base the broker fetches, not in what the worker
sends.

### Scratch page cache

The disk store adds page cache: the in-memory store's cases show no file-backed memory at
their peaks (the scratch-write control apart), and the disk store's do. A control that writes
1 GiB of scratch with no broker raised `memory.peak` by about 1 GiB (1071.7 MiB at an 8 GiB
limit, 1054.1 MiB over its idle baseline), all of its 1024.0 MiB of file pages dirty at the
peak, which the gate counts. The five-way mixes carry about 616 MiB of dirty scratch at
their peak (615.7 MiB of file pages). A scratch file's page cache cannot exceed its size,
so the cache is bounded in practice by the bytes in the scratch, at most
`UZI_BROKER_SCRATCH_BYTES` (1 GiB at the chart default); this is derived, not a measured
ceiling. On the chart's budget the control did the same at 6 GiB and 5 GiB (`memory.peak`
1071.6 and 1071.5 MiB, gate Δ 1054.4 and 1049.3 MiB, 1024.0 MiB of file pages, no `high` or
`max` events). At a `1Gi` limit the control completed with reclaim: `memory.peak` pinned at
1024.0 MiB, 4,133 `max` events and 263,616 reclaimed pages, no OOM. Its gate peak (gate Δ
240.5 MiB) held 752.0 MiB of 963.6 MiB of file pages clean (79.9 MiB dirty, 131.7 MiB in
writeback). At its `memory.current` peak, a different sample, 918.9 MiB of 982.9 MiB of file
pages were clean (13.8 MiB dirty, 50.2 MiB in writeback) and the gate Δ was 88.3 MiB. The
in-memory store's control did the same (4,101 `max` events). That is one
run per tree on one kernel and filesystem, not a guarantee that dirty scratch pages are always
written back as fast as they are produced.

### Tested range and what is not bounded

The budget is sized from measurements in the ranges below, not from a bound on memory. The
fetched-repository axes (delta depth, object size, object count, advertised refs) were not
crossed with one another except as the depth row says; the depth fixtures' tips hold every
chained version, so their tip bytes reach 1632 MiB at depth 50 of 32 MiB objects, beyond the
tip-bytes series; every `single-*` case carried the near-cap worker pack, the terminal-body cases ran on the 64 MiB-tip and depth-50 fixtures,
and the overlap row names the mixes. R1 and R8 are
residual risks, described under the table:

| Axis | Tested up to | Beyond it |
|---|---|---|
| Delta chain depth | 50 (depth 1, 10 and 50), measured only with objects of 8 and 32 MiB. The depth is measured on the pack the api installed, for every broker-level record with a chain; the handler-level cases fetch the same depth-50 fixture but carry no installed-depth figure of their own. | **Not bounded** (R1). |
| Largest object | 96 MiB, measured as a single blob without a delta chain (incompressible and compressible); a chain was measured only with objects up to 32 MiB | **Not bounded** (R1). |
| Fetched objects | 500,000, the broker's cap, measured directly (499,990 on the terminal path, the largest snapshot its walk completes) | Bounded by the cap: a base snapshot declaring more gets `busy`. About 257 MB of heap per request at the cap (245.0 MiB measured). |
| Fetched tip bytes | 256 MiB of 64 KiB blobs | Flat on the heap in this series; the per-request scratch budget (1 GiB) bounds the disk. |
| Advertised refs | 200,001 (about 348 B each) on the live and held paths; 12,001 on the terminal path, a tested point and not a bound (the 1 MiB advertisement cap covers that path's preflight, read-back and reconcile listing, not the fetch's own advertisement or any send's discovery) | **Not bounded** on any path (R8). |
| Uploaded worker pack | About 59 MiB, near the 64 MiB cap, and a 49,104-object pack (the cap is 50,000 objects) | The 64 MiB and 50,000-object caps. |
| Terminal request body | An escaped body within 4,097 bytes of the body cap (90,522,967 of 90,527,064 bytes), decoded in the handler before the broker | The body cap. |
| Overlap | One live with two held and two terminal, through the real handlers, broker and service (`hmix-full`, on the 64 MiB-tip and depth-50 fixtures); one live with four held or terminal, broker only (`mix-a` to `mix-d`, 64 MiB-tip fixture); four simultaneous live uploads through the real handlers, in two variants (below) | The slot caps above. |

**Per-publish ceiling, inside the tested range.** One publish's Go heap Δ was at most about
636 MiB in any of the 44 single-request case ids (`live-*`, `single-*`, `ceil-*` and `hterm-*`)
in each of the three full-matrix sets (132 records): 635.5 MiB (`single-term-D50x32`) at 6 GiB and 635.3 MiB
(`single-live-D50x32`) at 8 GiB. Its gate Δ was at most about 707 MiB (706.5 MiB,
`single-live-D50x32`, at 8 GiB). Per path, in the 6 GiB set (the budget's): live 635.4 MiB of
Go heap Δ (gate Δ 700.0), held 580.7 (642.9) and terminal 635.5 (683.9). Every one of those
maxima is a case that carried the near-cap worker pack (61,885,277 B, one 32 MiB object); the
largest case with the small worker delta is `live-D50x32`, at 512.3 MiB of Go heap Δ and 547.4
MiB of gate Δ at 6 GiB. The ceiling holds only inside the table above. Beyond it the heap grows
with the largest object (about 1.0 B per B), with the delta chain (its depth and the size of the
chained objects, R1), with the object count up to the 500,000 cap (about 245 MiB at the cap)
and with the advertisement (about 348 B per advertised ref, R8); of these only the object count
is bounded.

The two live-only overlap cases, `hmix-live4` and `hmix-live4p`, each send four live uploads of
a near-cap pack at once, on the 64 MiB-tip and the depth-50 fixtures:

- **`hmix-live4`** is the original 4-upload case, narrower than production. The slot wait is
  forced to 0 and the first upload goes 400 ms ahead. The other three are routed to the busy
  drain at once, and their bodies stall after 1 MiB until the first is answered, so one is
  admitted and three are drained busy, with all four active at the peak. On the candidate at
  8 GiB its gate Δ is 383.1 MiB (64 MiB-tip) and 678.2 MiB (depth-50).
- **`hmix-live4p`** is an added variant at production timing: the service's own 3 s slot wait,
  all four uploads started together and none held back. How many are admitted depends on how
  long the admitted publish takes against that wait, so the counts are recorded and not
  required, and the case deliberately does not require all four to be active at the peak: a
  busy request answers after the 3 s wait while the admitted publish runs longer. What it
  does require is that every busy body drain overlaps an admitted request. The 64 MiB-tip
  fixture admitted 2 and answered 2 busy; the depth-50 fixture admitted 1 and answered 3
  busy. Its gate Δ at 8 GiB is 391.8 MiB and 673.2 MiB.

The in-memory store has no live slot and admitted all four uploads in both cases: gate Δ
1880.7 and 1806.5 MiB on the 64 MiB-tip fixture and 7545.2 and 7788.5 MiB on the depth-50
fixture, against 383.1, 391.8, 678.2 and 673.2 MiB on the disk store.

- **R1: object and chain terms are unbounded.** The go-git indexer in the api inflates every
  fetched object whole and recurses through delta chains, one buffer per level, up to a depth
  of 4095. The scratch budget counts disk, not heap, and the 500,000-object cap bounds only
  the count term. A repository with deep delta chains or very large objects can take the api
  past its limit and OOM-kill it. A five-way mix at the object cap was not run, neither was a
  broker-only five-way mix on the depth-50 fixture (the broker-only five-way mixes ran on the
  64 MiB-tip fixture), and no five-way mix ran on a ref-heavy fixture; the additive budget
  covers the cap by sum (five times the largest single at the cap in the 6 GiB set, 447.5 MiB,
  is 2237.6 MiB, 2.2 GiB), which is a derived bound.
- **R8: the ref advertisement is decoded without a bound.** The 1 MiB cap
  (`MaxRefAdvertisementBytes`, applied by `boundedRefTips`) covers the terminal path's
  point-in-time preflight, before its base fetch, and its confirming read-back after the send,
  the held and terminal routes' reconcile listings (`ListRefTips` and `ListTerminalTip`) and
  the other `ListRefTips` callers. The advertisement the
  base fetch itself reads (the listing and the fetch's own discovery, on the live, held and
  terminal paths), the receive-pack discovery that precedes every send (all three paths) and
  the held path's read-back after its send are decoded without a cap. About 348 B of heap per
  advertised ref (347.6) was measured at 200,001 refs on the live and held paths. Above that
  count the term is unbounded and unmeasured on every path, and the 12,001-ref terminal fixture
  is a tested point, not a bound: the preflight refuses an origin whose advertisement is
  already over 1 MiB when it looks, and an origin that grows past it later reaches the
  uncapped reads.
- **Scratch page cache** (above) and the disk exposures of the scratch (node disk,
  node-pressure eviction, the margin) are covered under "What the budget is, and what it is
  not".

The full decision record, the risks R1 to R8 and the alternatives are in
[ADR-0122](../adr/0122-checkpoint-push-broker.md).

### Lowering the limit, or raising a slot cap

The evidence covers limits of 5Gi and above: `5Gi`, `6Gi` and `8Gi` were run and passed all
three rules (`selftest-oom` is excluded from the second and third, as above). `4Gi` was not
run, and its `G` share (107.6%) fails the first rule. Only the 6 GiB and 5 GiB full matrices
ran on the chart's scratch budget and the code this change ships; the 8 GiB matrix ran on the
broker's built-in budget on the earlier revision. Going below
`5Gi`, raising a slot cap or a pack, object or advertisement limit, or changing the broker
request store's settings (open descriptors, object cache, large-object threshold) needs a
re-measurement: run the harness again first. It needs Docker, git (with `http-backend`) and the Go toolchain on a
Linux host with at least as much free memory as the limit you test; it builds static test
binaries, starts a throwaway Postgres container for the full-path cases and removes only what
it created, by exact name.

```sh
scripts/broker-mem-evidence.sh --list                          # the cases
scripts/broker-mem-evidence.sh --tree candidate --matrix \
    --memory-limit 5g \
    --scratch-total 1073741824 --scratch-request 1073741824 \
    --results-suffix .5g                                       # the full matrix at the target limit, on the chart's scratch budget
```

Run `--matrix` (every case but the `smoke-*` ones) at the limit you are testing. Compute `G`
from each full set you run (its own terms and `Δ_max`) and take the largest, as the budget above
does. `--scratch-total` and `--scratch-request` take plain
bytes, are given together, and apply to the candidate tree only. The values above are the
chart's budget at its default `sizeLimit` (see the table under
[Helm: `api.brokerScratch.sizeLimit`](#helm-apibrokerscratchsizelimit)); use the pair your
`sizeLimit` derives. Each record's `scratch.budget` is what the broker logged at boot, and a case
whose budget differs from the one asked for is invalid. Without the two flags the broker runs
on its built-in 2 GiB total and 1 GiB per request, which is not what the chart sets.

`--tree candidate` measures the checkout you run the script from. Each case appends one JSON
line to `results-<tree><suffix>.jsonl` under the working directory
(`--dir`, default `.uzi/scratch/bme` in the checkout). `P_live`, `P_held` and `P_term` are the
largest `delta_all.gate` over the `single-live-*`, `single-held-*` and `single-term-*`
records. `Δ_max` is the largest over every record except `selftest-oom`
(`control-scratchwrite` is included). The stub `P_svc` comes from the `svc-*` cases (`svc-mix`: its gate Δ
less the request bodies it loads, divided by five), and the full-path `P_svc` from the gap
between the `hmix-full-O64` and `mix-c` records, divided by five (the matrix has no broker-only
mix on the depth-50 fixture to pair with `hmix-full-D50x32`). Then apply the formula above to
each full set and check that the largest `G` is at most 90% of the limit you ship, and that in every
case of every set other than `selftest-oom`
(which reaches the limit by design, so its `memory.peak` is 100% of it) `kernel.memory_peak_bytes`
is at most 90% of that set's own limit, the `outcome` is not `oom_killed`, and `kernel.events.oom` and
`kernel.events.oom_kill` are both zero (the `outcome` records only a kill, so an `oom` count
without one shows only in the events). The script's own header
documents every option. It runs one case at a time; keep the host otherwise idle while it
does, so other work does not skew the figures.

## Database connection memory and sizing (issue #4591)

Each api pool connection is one PostgreSQL backend process. pgx caches every parameterised
statement it sends as a server-side prepared statement, and the backend keeps each one's plan
in memory until the connection closes. The api uses pgx's default per-connection cache of
**512** statements, unchanged. [ADR-4591](../adr/4591-api-pool-backend-memory.md) measured
lower caps and shorter connection lifetimes on a synthetic fixture; that measurement was
inconclusive and changed no default.

**Release notes for operators.** No default changed. The synthetic measurement in ADR-4591
was inconclusive for a global default change, so the api keeps pgx's defaults. The overrides
below remain available if you want to trade backend memory against re-prepares for your own
workload.

**Overrides**, as keys in the `DATABASE_URL` query (or the keyword/value or service-file
form). pgx reads them and does not forward them to PostgreSQL:

```text
postgres://app:<password>@example.com:5432/uzi?statement_cache_capacity=256
```

| Key | Default | Notes |
|---|---|---|
| `statement_cache_capacity` | `512` (pgx's default, unchanged) | Per-connection prepared-statement cache. **Never set `0`**: with pgx's default exec mode it makes every query fail except an argument-less `Exec` ("cannot use QueryExecModeCacheStatement with disabled statement cache"); `0` is only valid together with a different `default_query_exec_mode`. |
| `description_cache_capacity` | pgx's `512` | No effect under the default cached-statement exec mode (`default_query_exec_mode` unset): pgx uses it only under `cache_describe`. |
| `pool_max_conn_lifetime` | `1h` | Unchanged pgx default. |
| `pool_max_conn_lifetime_jitter` | `0` | Unchanged pgx default. In the synthetic harness, `ClaimRun` spent about 69-75 ms planning on the first execution on a fresh connection (after a reconnect), and about 348-358 ms summed over its six prepared executions (further custom and generic planning on later executions). A re-prepare on a warm connection restarts the same custom-then-generic planning sequence, but its planning time was not measured separately. Harness observations, not production figures. |
| `pool_max_conn_idle_time` | `30m` | Unchanged pgx default. |

**Lowering the statement cache.** Lowering `statement_cache_capacity` in `DATABASE_URL`
trades backend memory for re-prepares once a connection runs more distinct statements than the
cap between two uses of a hot statement (worker claim, message append). In the synthetic
harness that showed as the `ClaimRun` per-execution mean rising from about 7 ms to about
68 ms at a cap of 32 under stress. To check after a change, compare `ClaimRun` latency, or, with the database
owner's agreement, compare `pg_stat_statements` plans to calls with `track_planning` on.

**JIT may add memory.** In the synthetic measurement with PostgreSQL's default `jit = on`,
the candidates that evict statements or recycle connections showed LLVM mapped and about 8.5-14 MiB more heap
than in the `jit = off` runs, plus about 51 MiB of shared library text (counted once per
instance). Whether statements whose plans cross `jit_above_cost` cause this is a hypothesis;
it was not established, and a library mapping alone is not proof of a JIT compilation. If you
want JIT off:

- `ALTER ROLE <app-role> SET jit = off;` affects **new sessions only**, so existing pool
  connections keep JIT until they are replaced. The change takes effect as sessions are
  replaced, or after an API restart. pgxpool's background health check closes idle connections
  that are past their lifetime, but a checked-out connection is not interrupted and is
  destroyed only when it is released, so there is no fixed deadline.
- Or add `jit=off` to the `DATABASE_URL` query: pgx passes unknown keys through as startup
  parameters. The chart ships no PgBouncer; a transaction-mode PgBouncer rejects a startup
  parameter it does not track, failing the connection, unless it is listed in
  `ignore_startup_parameters`, which drops it silently (see
  [ADR-1620](../adr/1620-custom-plan-cache-mode.md)).
- Or `ALTER DATABASE ... SET jit = off`, or a server-wide setting; that is the database
  owner's call.

Identify which statements JIT first (`pg_stat_statements` `jit_functions > 0`, or `EXPLAIN`)
before tuning any cost threshold; no `jit_above_cost` value is recommended here.

**Sizing estimate.** Peak backend memory across the pools is roughly
**api replicas × per-api DB_MAX_CONNS × per-backend memory**, where api replicas is the
number of api pools connected to the same primary (CNPG standby instances are not part of the
multiplier). This is an estimate, not a hard bound.

Choose per-backend input from representative measurements of your own workload, including connection age, cold/reprepare and concurrent query peaks. The synthetic fixture below illustrates the arithmetic only; its 60/75 MiB values are not production sizing recommendations and do not supersede the reported incident measurements.

Synthetic illustration (arithmetic only): the harness measured about 60 MiB per backend with
JIT off and about 75 MiB with JIT on, at a 128-statement cache candidate (not the api's 512
default). One replica × 20
connections would then be about 1.2 GiB (JIT off) or 1.5 GiB (JIT on). Add:

- what is counted once: `shared_buffers`, the shared LLVM library page cache, and the
  PostgreSQL background processes;
- headroom for non-api connections (one-off `/server setup` runs, admin `psql` sessions, migrations, CNPG's own connections);
- concurrent query memory: up to `work_mem` per sort node and `work_mem × hash_mem_multiplier`
  per hash node (`hash_mem_multiplier` defaults to 2.0 since PostgreSQL 15; see the
  [PostgreSQL 17 resource settings](https://www.postgresql.org/docs/17/runtime-config-resource.html)).
  These multiply by the number of such nodes in a plan and by the number of concurrent
  queries, so leave headroom. Each parallel worker of a parallel query gets its own
  allowance;
- other PostgreSQL and container overhead.

The estimate assumes every pool connection has been opened and used. With pgx's default pool
settings (none of the `pool_*` timing or `pool_min_conns` parameters set in `DATABASE_URL`, which
can change the ages, the check cadence, and the floor expiry respects): any idle
connection, warm ones included, becomes eligible to close after about 30 minutes idle or about
an hour of lifetime. An idle one is closed at a periodic health check (about once a minute)
rather than at an exact deadline; a busy one past its lifetime is closed when it is next released. Replenishment, separately: the pool reopens connections toward
`DB_MIN_IDLE_CONNS` (default `2`) at those checks and opens the rest on demand, so it can briefly
sit below the target. The warm baseline is about api replicas × the effective target, but it is
not an idle ceiling: connections opened during a burst stay until they expire, so an idle api can
still hold up to the effective `DB_MAX_CONNS`. The pooled budget stays api replicas ×
`DB_MAX_CONNS`. The chart's api Deployment uses `Recreate`, so
a rollout adds no overlapping pool. Figures come from PostgreSQL 17.12 with a small synthetic
fixture and 100 ms sampling; CNPG may run a different major version.

### Sessions outside the pool (`DB_MAX_CONNS`)

`DB_MAX_CONNS` caps the connections the pgx pool counts. A few jobs need a session of their
own, because they hold session-level settings or a session advisory lock for their whole run.
They take a connection from the pool and then *hijack* it (`pgxpool` `Hijack()`). A hijacked
connection leaves the pool's accounting at the moment of the hijack, not when PostgreSQL
retires the backend, so the pool slot is free again while the backend still exists. Each
backend detached at the same time is therefore one PostgreSQL connection **beyond**
`DB_MAX_CONNS`, per api replica.
The pool's idle top-up can reopen a slot a hijacked session freed, which the per-holder headroom below already covers.

The detached-session holders (the non-test `Hijack()` call sites):

- **Analytics snapshot build** (`api/internal/store/analytics_precomputed.go`, started by the
  scheduler in `api/internal/analyticsprecompute`). Only runs when
  `UZI_ANALYTICS_SNAPSHOT_INTERVAL` (see [All-time view for all users](usage-analytics.md#all-time-view-for-all-users-snapshot)) is not `0`. At most one per api
  process (a pass is single-flight and works its sections one after another), held for one
  section's build, all sections bounded by one shared 10 minute pass budget; its cleanup runs under its own close timeout. A section that loses the try-lock closes
  its session immediately.
- **History retention pass** (`api/internal/store/history_retention.go`).
- **Worker capacity sample pass** (`api/internal/store/worker_capacity_sample_lock.go`).
  These two run as sweeper passes (`api/cmd/server/main.go`), and the sweeper runs its passes
  one after another, so at most one of them is open per process. Either can overlap a
  snapshot build.
- **Checkpoint retention** (`api/internal/workersvc/checkpoint_retention.go`) is the odd one
  out. It holds a normal, counted pool lease for its locked section and returns it to the
  pool after a false try-lock or a proven unlock. It hijacks and closes the connection only
  when the lock state is uncertain (a failed try-lock, or an unlock that errors or reports the
  lock was not held), so its backend leaves the accounting only during that teardown. Concurrent retention operations are bounded in the
  application by a per-service semaphore of 2 (`retentionSem` in
  `api/internal/workersvc/service.go`), held through cleanup.

Three limits are different things and should not be read as one:

- *Application-side concurrency*: how many of the sessions above can be open at once (the
  bounds listed per holder).
- *Cleanup deadlines*: how long the api waits when it closes a session (the close timeouts).
- *Server-side backend lifetime*: a `Close` that returns does not prove PostgreSQL has retired
  the backend. It ends when the server observes the disconnect, so a backend can briefly
  outlive the api's own bookkeeping.

Budget against PostgreSQL `max_connections` starting from api replicas × `DB_MAX_CONNS`, then
add, per api replica, headroom for each backend that can be detached at the same time, using
the per-holder bounds above: at most one snapshot build (only while
`UZI_ANALYTICS_SNAPSHOT_INTERVAL` is not 0), at most one of the two sweeper passes, and up to
two checkpoint-retention teardowns. Also leave a margin for backends PostgreSQL has not yet
retired after the api closed them (see server-side backend lifetime above).

Isolation: session settings and session advisory locks never return to the pool. The three
detach-first holders (snapshot build, history retention, worker capacity sample) close their
connection on every close and failed-open path, and checkpoint retention returns a lease to
the pool only after a false try-lock or a proven unlock.

## Current Codex worker baseline

The current Codex worker uses runtime 0.177.3 and defaults to `gpt-6.2-sol`
when no worker-model override is set. Explicit model preferences remain
unchanged. Both harnesses inherit medium reasoning effort; Claude and Codex
keep separate overrides, and each can instead be set to **Runtime default**,
which sends no effort level. See [Reasoning effort](worker-effort.md).

Every Codex-indicating claim (harness `codex`, a material revision, or a secret
binding) requires `codex_harness_v1`, `codex_runtime_v2`, `codex_runtime_v3` and `codex_runtime_v4`.
This gate is independent of `required_capabilities`, the capability-aware
switch and `fn_worker_can_claim`; clearing optional requirements cannot bypass it.
Codex runs wait for a compatible worker on hosted workers and compose alike.

With an API-first rollout, old workers leave Codex runs waiting until the worker
roll. Worker-first retains v1, v2 and v3 compatibility with the older API. Rolling back
the v4 migration with Down reopens the weaker baseline; operators must account
for that admission change. This is not a zero-downtime guarantee.
See [ADR-1106](../adr/1106-codex-harness.md) for the runtime audit.
