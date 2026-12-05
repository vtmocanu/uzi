---
title: Isolated research lane
order: 66
audience: operator
---

# Isolated research lane

The isolated research lane is a worker namespace with no internet, plus
`uzi-fetcher`, the one service through which a run in that lane reads web
content. It exists so an official-sources research run ([PRD
#1906](../prds/done/1906-official-sources-web-research.md)) can read a vendor's
documentation and datasheets from hosts on an admin-approved [site
list](egress-profiles.md) and nowhere else; the agent's own web reads return content only for
fetches in the source log (a listed provider gateway is a separate, operator-trusted channel: see
[Provider gateways on the lane](#provider-gateways-on-the-lane)). The
design rationale is in [ADR-1906](../adr/1906-isolated-fetch-lane.md).

**What uses the lane.** A run is placed in the lane only when it is bound to a
site list. A [job](jobs.md#site-lists) binds itself by naming a site list in
`egress_profile` on create ([PRD #1976](../prds/done/1976-site-list-jobs.md)); see
[Jobs on the lane](#jobs-on-the-lane). Turning the lane on renders the
namespace, the fetcher and the policies. The api provisions lane workers only
for bound runs, so without bound runs the lane is idle. Lane workers are
provisioned only when the lane is enabled in the chart
(`workers.isolatedLane.enabled`) and ephemeral workers are on. The api detects
the lane from `UZI_FETCHER_TOKEN_SHA256`, which the chart renders into the api
only when the lane and `workers.enabled` are on; a lane that is on while the
fetcher token Secret lacks that key reads as off (fail closed, and the fetcher
control routes are unmounted too). With the lane off, creating a job that names
a site list is refused with 503 `isolated_lane_unavailable` and no job is
created. A run already bound (for example, created before the lane was turned
off) with no lane worker provisioned for it stays queued, and its queued reason
says an admin must enable the isolated research lane in the deployment; a lane
worker already provisioned or registered is not recalled (see
[Jobs on the lane](#jobs-on-the-lane)).
Live acceptance on a real cluster (this PRD's
milestone M9) has not been done: the network guarantees below are what the
chart and code are built to enforce, not something a maintainer has yet
measured on a running cluster. That includes the provider gateways a lane job
can use ([Provider gateways on the lane](#provider-gateways-on-the-lane)): real
gateway, Antrea and OVN reach, private CA, shared and organization-funded keys
and a mixed fleet are pending hosted acceptance (#4473) and are not verified
here.

## What the lane is

- **A third worker namespace** (default `uzi-workers-isolated`) beside the
  standard and docker tiers, at Pod Security `restricted`. Its NetworkPolicy is
  default-deny in both directions. A lane pod may reach exactly cluster DNS, the
  api's worker port, `uzi-fetcher`, and its model destinations by exact name on
  TCP 443: the model host (`api.anthropic.com` by default) and any provider
  gateway hosts you list in `workers.isolatedLane.providerHosts` (empty by
  default, see [Provider gateways on the lane](#provider-gateways-on-the-lane)).
  It does not inherit `workers.networkPolicy.allowWebService` or
  `workers.networkPolicy.extraEgress`.
- **`uzi-fetcher`**, a Deployment in the release namespace that runs `/fetcher`
  from the api image (no new image). It checks each URL against the run's site
  list, fetches it, reports every attempt it admits to the api for the source log,
  and returns content only once that log write is confirmed. It is a
  separate Deployment because it parses untrusted internet content and the api
  holds every secret.
- **A per-run fetch credential** (prefix `uzf_`). The api mints it when a bound
  run is claimed, stores only its sha256, and revokes it when the run leaves the
  running state. It stays in the worker's node process; the model's child
  process never sees it.
- **A fixed tool set.** A lane run gets `Read`, `Write`, `Edit`, `Grep`, `Glob`
  and one in-process fetch tool (`fetch_url`), and nothing else: no `Bash`, no
  `WebFetch` or `WebSearch`, no subagents, no forge or memory tools. The agent
  checks the effective tool list the SDK reports at start and fails the run if
  it differs. The tool saves each download under `sources/<sha256>` in the run
  workspace and returns its path, final URL, content type, size and hash. A
  lane worker running a job also gets the job's result tool, and a research
  product's skills (see [Jobs on the lane](#jobs-on-the-lane)).
- **Exclusive placement.** Only a lane worker can claim a bound run, and a lane
  worker claims only bound runs. The api provisions lane workers itself, one per
  bound run (they are run-bound and removed with the run), and marks them in the
  database; a worker cannot mark itself. This holds whatever the capability
  scheduling switches or a cleared requirement say.
- **A narrowed worker API.** A lane worker may call only the worker routes its
  agent needs (register, heartbeat, claim, state and message reports, the
  message-gap read, and the steering inputs). Every other worker route, agent
  memory and the forge routes included, answers `403` for it. The claim carries
  no forge credential, and the lane runs Claude only.

## Jobs on the lane

A job that names a site list ([Jobs](jobs.md#site-lists)) runs here with its
inputs, uploaded files, output files and result, under the same isolation as any
lane run. What differs from a job on a standard worker:

- **Only a lane worker that advertises `isolated_job_v1` claims it.** A lane
  worker running an older image never claims a bound job. The job is then
  failed by the ephemeral-worker sweeper (`no_job_capable_worker`) rather than
  waiting. **Rollout:** run the lane workers on a worker image that advertises
  `isolated_job_v1` (the chart's `workers.image.tag`) before, or together with,
  allowing products to name site lists. Until the fleet has rolled, a bound job
  that gets a lane worker fails instead of running.
- **Once a lane worker is provisioned for a bound job, a worker that cannot
  serve it fails the job rather than leaving it waiting.** A lane worker that
  never registers fails it (`ephemeral_worker_never_registered`) after the
  provision deadline. If no lane worker is provisioned at all (ephemeral worker
  provisioning off, or the user at the ephemeral worker limit), the bound job
  stays queued, exactly like a bound research run. With the lane itself off, a
  job naming a site list is refused at create (503 `isolated_lane_unavailable`);
  a bound job with no lane worker provisioned for it when the lane was turned
  off stays queued. One whose lane worker was already provisioned is not
  recalled: that worker still fails it at the provision deadline if it never
  registers, and a lane worker that already registered (its objects are left in
  place when the lane goes off) may still claim and run it.
- **The fetch credential is redacted** from messages, failure reasons, logs and
  the posted result. Output-file contents are outside that redaction coverage:
  keeping the credential out of the model's prompt and environment does not
  prove a credential the job echoes can never reach a file, so treat output
  files as untrusted.
- **Product skills are kept** on a bound job (they exist for this research use);
  every other skill source stays stripped.
- **A job can run on the owner's model provider** instead of an Anthropic token,
  but only through a gateway host you listed in
  `workers.isolatedLane.providerHosts`. The tool set and the fetch path do not
  change. See [Provider gateways on the lane](#provider-gateways-on-the-lane).

## Enabling the lane

The lane is off by default and off renders nothing: no namespace, no fetcher, no
policy, no controller setting, and no api setting that detects the lane (the api
then refuses jobs bound to a site list with 503 `isolated_lane_unavailable`). Set `workers.isolatedLane.enabled:
true` in the Helm values. Every knob is documented in the comments of
`deploy/chart/values.yaml` under `workers.isolatedLane`.

The chart refuses to render (`helm template` fails) unless:

| Prerequisite | Why |
|---|---|
| `workers.enabled: true` | The lane is a hosted-worker namespace and needs the [worker controller](hosted-workers.md). |
| `workers.fqdnEgress.enabled: true` | The model host and any listed provider hosts are admitted through the same FQDN provider the standard tier uses (`workers.fqdnEgress.provider`: Antrea or OVN-Kubernetes). Without it a lane pod cannot reach its model. |
| `api.tls.enabled: true` | The fetcher dials the api over https only; its service token and every run credential cross that hop. `workers.allowPlaintextAPI` does not apply to it. |
| `workers.isolatedLane.clusterCIDRs.pod`, `.service` and `.node`, each non-empty | The fetcher's NetworkPolicy allows the internet minus these ranges and the fetcher refuses them itself, so an internal address is blocked twice. IPv4 and IPv6 ranges both go here. |
| Under `workers.fqdnEgress.provider: ovn`, a non-empty `workers.fqdnEgress.ovn.exceptCIDRs` | The lane's external-egress policy is `0.0.0.0/0` minus these ranges; an empty list would admit in-cluster addresses. |
| A namespace distinct from `workers.namespace`, `workers.docker.namespace` and the release namespace | The lane's default-deny policy selects every pod in it. |

Also needed. The chart checks the model host, `providerHosts` and the token
source (a bad value fails the render); the rest it does not check:

- **Ephemeral (run-bound) workers must be enabled** on the instance (the
  `ephemeral_workers_enabled` admin setting; see [Hosted
  workers](hosted-workers.md)). Lane workers are provisioned by the same
  provisioner. The lane trigger skips a user's opt-in, but not this switch, the
  per-user ephemeral cap, or the requirement that the lane is enabled.
- **`workers.isolatedLane.modelHost`** is one exact host name, `api.anthropic.com`
  by default; a `*` fails the render. Change it only from a real failure. It is
  not a provider host: a custom gateway on that name must be listed in
  `providerHosts` too (see [Provider gateways on the
  lane](#provider-gateways-on-the-lane)). uzi renders no OpenAI host by default
  and the lane runs Claude only (the api admits only Claude provider site-list
  jobs); the operator decides what `providerHosts` lists.
- **`workers.isolatedLane.providerHosts`** is empty by default, so the api
  admits no provider gateway. The network still allows `modelHost` and anything
  that shares a resolved address with an allowed name. Set it only if site-list jobs should run on a
  [custom model provider](providers.md); see [Listing gateway
  hosts](#listing-gateway-hosts).
- **Under `provider: ovn`** the lane's model-egress pair (a NetworkPolicy plus an
  `EgressFirewall`) renders only where the cluster serves `k8s.ovn.org/v1`
  `EgressFirewall`. Elsewhere it is omitted, and the lane cannot reach its model:
  it fails closed, not open.
- **The fetcher's TLS certificate** defaults to `<fullname>-fetcher-tls`, issued
  by the same issuer as the api's. With `api.tls.certManager.enabled: false`, name a
  pre-created Secret in `workers.isolatedLane.fetcher.tls.secretName` holding
  `tls.crt`, `tls.key` and `ca.crt`. Its `ca.crt` is the one trust anchor lane
  workers get for the fetcher.
- **The fetcher's service token** (`workers.isolatedLane.fetcher.token.source`):
  `generated` (default) has the chart create a random token and store its hash
  for the api. `existing` reads the token and its sha256 from the two keys named
  in `tokenSecretKey` and `tokenHashSecretKey` of the
  `infisical.app.managedSecretName` Secret. Use `existing` for a GitOps install;
  see [Operations](#operations). The api's hash of this token must differ from
  the controller's.
- **Fetcher sizing.** `workers.isolatedLane.fetcher.resources` defaults to a 1Gi
  memory limit, sized for the default `maxInflight` of 16 and 25 MiB per file
  (worst case about `maxInflight x 2 x maxFileBytes` in buffered bodies). The
  chart sets `GOMEMLIMIT` to 90% of the memory limit, so size the limit so that
  `0.9 x limit >= maxInflight x 2 x maxFileBytes + ~100 MiB`. If you
  raise `maxInflight` or `maxFileBytes`, raise the limit with them. The chart
  leaves both empty by default, meaning the fetcher's own defaults (25 MiB per
  file, 60 s per fetch, 16 concurrent fetches).

The chart passes the controller its three lane settings together
(`UZI_WORKER_ISOLATED_NAMESPACE`, `UZI_WORKER_ISOLATED_FETCHER_URL`,
`UZI_WORKER_ISOLATED_FETCHER_CA_FILE`). They are all or none. The controller
refuses to start if only some are set, if the lane namespace equals the standard
or docker namespace, or if it equals the controller's own namespace or that
cannot be read. With the lane unset, a lane worker in the desired list is
skipped, never rendered elsewhere.

## Provider gateways on the lane

A site-list job whose owner's Claude source is a [custom model
provider](providers.md#use-a-provider-as-your-claude-source) (their own, an
admin-shared definition with their key, or an organization-funded one they are
granted) runs on that provider's gateway instead of an Anthropic token. The lane
has no internet, and the api admits a gateway for a lane job only if you listed
its exact host name. (The network allows by name and resolved address, so
reach can be wider than admission.) Everything else about the lane is unchanged: the fixed tool set (no
shell, no HTTP tool), the fetcher as the only way to read web content, and the
site-list checks. The provider changes where the model's traffic goes, not what
the agent can do. Design and the invariant it adds:
[ADR-1906](../adr/1906-isolated-fetch-lane.md).

### Listing gateway hosts

`workers.isolatedLane.providerHosts` is a list of exact host names, empty by
default: the api then admits no provider gateway (the network still allows
`modelHost` and anything sharing an allowed address):

```yaml
workers:
  isolatedLane:
    enabled: true
    providerHosts:
      - gateway.example.com
```

- **Entry grammar.** An exact lowercase host name: ASCII letters, digits, hyphens
  and dots, at most 253 bytes, at least two labels of 1 to 63 bytes with no empty
  label and no leading or trailing hyphen, and a last label that starts with a
  letter. No wildcard, scheme, port, path, IP address or trailing dot. Names
  ending in `.localhost`, `.local`, `.internal`, `.arpa`, `.svc` or
  `.cluster.local` are refused. With the lane on, a bad entry (or a value that
  is not a list) fails the render, naming `workers.isolatedLane.providerHosts`
  and the entry's position, never its text. The api parses the same grammar from
  `UZI_ISOLATED_PROVIDER_HOSTS` and refuses to boot on a bad entry, naming
  `UZI_ISOLATED_PROVIDER_HOSTS entry <n>`.
- **What it renders.** Both sides are configured from the same list, and the
  network also always admits `modelHost`; during a change they converge
  separately ([Rolling out and removing a host](#rolling-out-and-removing-a-host)).
  The api gets `UZI_ISOLATED_PROVIDER_HOSTS`
  (comma-joined, rendered only when the lane is on and the list is non-empty;
  setting it through `api.config` or `api.secretEnv` fails the render). The
  lane's policy gets one exact-name Allow per host, TCP 443 only: under Antrea
  an `fqdn` rule placed after every Drop, under OVN-Kubernetes an `EgressFirewall`
  `dnsName` Allow before the final Deny (and, as for the model host, only where
  the cluster serves `EgressFirewall`). The list never reaches a worker pod spec.
- **`modelHost` is not implied.** `api.anthropic.com` is admitted for a provider
  job only if you list it. A gateway that runs on the model host's name is listed
  like any other; the policy still renders one rule for that name.
- **The provider allowlist still applies.** The host list says which hosts the
  lane may reach and which hosts the api admits for a lane job; the provider's
  exact base URL must also be on the operator's provider allowlist
  (`providers.allowedBaseURLs`, see [Configuration](configuration.md#custom-model-providers-prd-4320)).
- **TCP 443 only.** A base URL with an explicit port other than 443 is not
  admitted, whatever the list says.
- **Do not list a gateway that searches or proxies arbitrary web content.** This
  is advice, not something uzi enforces or can check. The lane's official-sources
  guarantee holds for the model's side only when the gateway does neither (see
  [What the gateway sees](#what-the-gateway-sees)).
- **Check each host's hosting.** The Allow is enforced per resolved address, not
  per name, so listing a gateway fronted by a CDN or on shared hosting also admits
  every other site on those addresses at the network layer
  ([ADR-0285](../adr/0285-worker-egress-tier-trust-model.md)).
- **In-cluster and private gateways are not supported.** The lane's Drop rules
  keep the cluster's own ranges and the non-public ranges they list unreachable,
  so a gateway whose name resolves there stays unreachable; do not expect
  private reach.
- **A private CA works through `workers.extraCA`.** The controller relays that
  bundle into each lane worker's own token Secret and sets `UZI_CLI_CA_FILE` on a
  lane pod whenever an extra CA exists, even under `workers.uidSplit`, because the
  lane never runs uid-split. The agent points the Claude CLI's
  `NODE_EXTRA_CA_CERTS` at it, so a gateway behind your CA verifies with
  TLS verification on; there is no bypass. The uid-split caveat in [Model
  providers](providers.md#gateways-behind-a-private-ca) therefore does not apply
  to lane jobs. A rotated or newly added bundle reaches only lane workers created
  after the controller has read it (it reads it at boot). Not yet verified on a
  live cluster.
- **When PRD #50 lands** (an LLM egress proxy, still a draft), the lane is meant
  to drop direct model egress, and the `providerHosts` Allows go with it.

### What the api checks

At create, a job that names a site list under a selected provider is checked in
this order, and the first refusal wins with nothing created:

1. the lane is on (503 `isolated_lane_unavailable`);
2. the provider can serve a job (409 `provider_source_unusable`), then the site
   list's existence and allowance (404, 403);
3. the provider's host (409 `provider_host_not_admitted_isolated`, "the
   provider's host is not an operator-listed isolated provider host on port
   443"): the base URL must be `https` with no userinfo and no loopback host, its
   effective port must be 443 (no port and `:443` are the same), and its host
   must be an exact list entry;
4. the active-job cap (429 `over_cap`), then the job's model against the
   provider's model map (409 `provider_model_unmapped`).

The host is checked again at every claim, for your own, an admin-shared and an
organization-funded key alike, after the binding, identity and grant checks and
the provider allowlist check (`provider_destination_not_allowed`). At assembly a
refusal reads and decrypts no sealed key; at the final locked recheck a refusal
delivers nothing to the worker. Either way the job fails terminally
(`credential_unavailable`, a `failure_reason` reading `credential unavailable:
provider_host_not_admitted_isolated`); it never parks and never falls back to a
vendor credential. A host you removed from the list while a job was queued is
refused at that job's next claim.

### Worker requirement

A provider site-list job needs a lane worker that advertises
`claude_provider_isolated_v1`, in addition to `claude_provider_v1`,
`claude_provider_job_v1`, `isolated_fetch_v1` and `isolated_job_v1`. A lane worker
advertises it together with `isolated_fetch_v1` and `isolated_job_v1`, only when
it has the lane's fetcher settings and is not uid-split. An older lane worker
never claims such a job, and once a lane worker is bound to it the ephemeral
worker sweeper fails it as `no_job_capable_worker` with the reason "the worker
provisioned for this job lacks the job_runner_v1 capability (or, for a job
created with files support, job_files_v1, for a site-list job, isolated_job_v1,
for a provider job, claude_provider_v1 and claude_provider_job_v1, or for a
provider site-list job, claude_provider_isolated_v1); update the worker image".
Roll the lane's worker image (the chart's `workers.image.tag`) before, or
together with, the api. There is no new health string and no migration.

### What the gateway sees

The gateway sees what the model sees: the job's prompt and inputs, the files it
reads, **the pages the fetch tool saved and the agent read**, and the agent's
output. The fetched pages are the research material, so a site-list job on a
provider sends them to your gateway, and through any redirect the gateway issues:
the pinned Claude CLI follows gateway redirects, so under either auth style a
request body can reach a redirect destination, and the key can reach another
path on the same host (another host too under `x_api_key`). Bearer auth is
recommended. See the redirect warning in [Model providers](providers.md). A
redirect can use only the network reach the lane's policy already grants, with
the shared-address limits above.

A listed gateway is therefore an operator-trusted content channel: it holds the
run's key and writes the model's responses. A gateway that itself searches or
proxies the web can put content into a run that is not on the site list, which
the fetcher and its source log never see. Agent-initiated URL retrieval is still
only through the fetcher, which returns content only for a fetch that is in the
source log.

### The fetch tool and the key

A provider-bound lane job screens its own fetch requests for the provider key.
The fetch tool refuses, before opening any connection, a request whose URL or
exact JSON request body contains a form of the key (the same raw, escaped and
percent-encoded forms the job scrubber matches, see [Jobs on a model
provider](jobs.md#jobs-on-a-model-provider)). The model gets the code
`provider_key_in_url` and the fixed text "the URL carries run credential
material and was not sent". The request never reaches the fetcher, so it is not
in the source log either (logging it would publish the key). The screen is byte-exact: a key the agent only
partly percent-encodes into a URL is not caught, and would reach the upstream
site and the fetcher's source log. It protects against accidental publication,
not against a key the agent has deliberately transformed. A lane session the
init check refuses publishes only a fixed code in the failure reason, never the
frame's own wording.

A provider job's cost reads as unknown. A gateway 429 or overloaded answer fails
the job (`provider_gateway_limit`): no account cooldown, no `limit_wait` and no
vendor fallback.

### Rolling out and removing a host

- **A host-list change restarts the api.** The api is a single replica with
  `strategy: Recreate`, so a `helm upgrade` that changes `providerHosts` restarts
  it, and claims after the restart use the new list.
- **The network converges on its own.** When you **add** a host, every lane pod
  (vendor Anthropic runs included, since the policy is namespace-wide) may reach
  it as soon as the CNI applies the rule, which can be before the new api admits
  any job to it. When you **remove** a host, the api refuses new claims to it only
  once it runs with the updated list, after its restart (`providerHosts`
  reaches the api only through its environment). A claim already delivered keeps
  its credential. Its network reach is separate: it ends only after the CNI
  converges, and only if nothing else still admits the host's addresses. The
  model host has its own Allow, independent of `providerHosts`, and another
  allowed name on a shared resolved address admits the same traffic (see
  "Check each host's hosting"). Revocation needs every admission path removed,
  so removal is not instant revocation. Cancelling a running job asks its live
  worker to stop; the stop takes effect only when the worker applies the cancel,
  so a worker that cannot reach the API may continue running until it receives
  and applies the cancel.
- **Rolling the api back to a release from before this change fails closed.** A
  queued provider site-list job fails terminally at its next claim
  (`credential unavailable: provider_lane_unsupported`), and a create gets 409
  `provider_lane_unsupported`. Cancel or drain queued
  provider site-list jobs before an image-only rollback.

## Site lists

The hosts a lane run may read come from its site list. Site lists are managed on
**Admin → Site lists** (the only place to write them) and read with `uzi admin
egress-profile list|show`; see [Egress profiles](egress-profiles.md) for entry
rules, wildcard and public-suffix checks, and the multi-publisher override. A
run takes a snapshot of its list when it is claimed, so editing a list changes
only runs that have not been claimed yet.

Official files often live on a different host than the main site (a CDN or a
downloads host), so a list usually needs tuning. The source log's off-list refusals
(`off_list`, `redirect_off_list`) name the hosts a list is missing.

## What the fetcher guarantees

On every request, and on every redirect hop:

- **Request shape is fixed.** The agent supplies a URL and nothing else. The
  fetcher performs a `GET`; there is no way to set a method, header or body.
- **HTTPS on port 443 only.** No other scheme or port, no user information in
  the URL, no IP-address host, and a URL over 2048 bytes is refused. At most 5
  redirects are followed, each re-checked as a fresh request.
- **The host must be on the run's site list.** The host is normalized the way
  list entries are, and the normalized name is what is resolved, sent as SNI and
  `Host`, and verified on the certificate. A redirect to an off-list host is
  refused as `redirect_off_list`.
- **Every resolved address must be public.** All answers must pass; private,
  loopback, link-local (the metadata address included), CGNAT, multicast,
  documentation, NAT64, 6to4 and Teredo ranges and the cluster's pod, service
  and node ranges are refused, and IPv6 is admitted only inside `2000::/3`. The
  connection is made to the checked address itself, so a DNS answer that changes
  between check and connect cannot swap it.
- **Bytes are counted after any decoding.** The fetcher asks for
  `Accept-Encoding: identity`, refuses any other `Content-Encoding`, ignores
  proxy environment variables, and reads through a cap of the per-file limit
  plus one byte.
- **Per-run caps are the api's.** Admission is an atomic reservation against the
  run's totals, so parallel fetches cannot overshoot a total. The limits are the
  [research fetch caps](admin-settings.md#research-fetch-caps): 25 MiB per file,
  200 MiB and 100 files per run, 4 concurrent fetches, and 500 requests
  (`fetch_max_run_attempts`), which count cap refusals too. The per-file limit is
  the smallest of `fetch_max_file_bytes`, `fetch_max_run_bytes` and the fetcher's
  own ceiling (25 MiB unless `workers.isolatedLane.fetcher.maxFileBytes` sets
  another value), so raising the setting alone has no effect above either of the
  other two. A refused admission
  returns `admission_refused` with the reason (`run_bytes`, `run_files`,
  `concurrency` or `attempts`).
- **Every admitted attempt is logged, or it returns no content.** The fetcher reports
  each admitted attempt, allowed or refused, and returns content only after the
  api acknowledged the log write. If the api cannot be reached, the fetch is
  refused (`control_unavailable` or `log_failed`). An admission refused by a
  cap counts toward the attempts cap but writes no source-log row; a request
  refused before admission neither counts nor writes a row. A `log_failed`
  attempt was counted but its row is unconfirmed. So the cap can be used up with
  fewer rows than requests.
- **The credential dies with the claim.** It is revoked when the run leaves the
  running state (any park, requeue or terminal status), and a re-claim issues a
  new one, so a token from an earlier claim no longer works. The run is always
  taken from the credential, never from anything the fetcher sends.

### Reading the source log

A run's owner reads its source log with `uzi run fetches <run-id>` (see the
[CLI reference](cli.md)) or `GET /api/runs/{id}/fetches`: one row per logged attempt,
oldest first, with the verdict (`allowed` or `refused`), the reason code, the
HTTP status, bytes, content type, the requested URL, the final URL after
redirects, and (in `--json`) the file's sha256. Only the owner can read it;
another user's run reads as not found. The URLs, content type and reason are
site- or agent-controlled text: the api stores them escaped and the CLI strips
control characters when it renders them, but treat them as untrusted.

The reason codes a refused row carries include `off_list`, `redirect_off_list`,
`private_address`, `not_https`, `userinfo`, `ip_literal`, `port`, `invalid_url`,
`url_too_long` (a redirect hop or the escaped URL), `too_many_redirects`, `content_encoding`, `too_large`,
`upstream_status` (the site answered a non-2xx status), `dns_failed`,
`connect_failed`, `tls` and `timeout`. The fetch tool may also answer
`bad_request`, `url_too_long` (the requested URL itself is too long),
`admission_refused`, `credential_invalid`, `control_unavailable` or `busy`;
those refusals happen before a row is written, so they never appear in the log.
On a provider-bound job the worker's key screen answers `provider_key_in_url` before
the request leaves the worker, so that refusal is not in the log either.
`log_failed` means the fetcher could not confirm the log write: the row may or
may not exist.

## What is not guaranteed

These are the residual risks. None is closed by the lane, and none is measured
on a live cluster yet.

- **DNS is a channel.** A lane pod must resolve names to reach the api, the
  fetcher and its model, so cluster DNS stays reachable, and DNS queries can
  carry data out. Abusing it needs code execution in the pod. The fixed tool set
  is what prevents that: the lane removes the general network client, and the
  tool set keeps the agent from getting one back. The network policy alone is not
  the boundary.
- **The model API is a channel.** The lane must reach its model destinations
  (the model host, and any provider gateway hosts you listed), and an agent's own
  requests to them can carry data. This is the same class of exposure the
  standard tier accepts for `*.anthropic.com` ([ADR-0285](../adr/0285-worker-egress-tier-trust-model.md)).
  When PRD #50 (an LLM egress proxy, still a draft) lands, the lane is meant to
  drop direct model egress and go through the api, and the `providerHosts`
  Allows go with it.
- **The model host check is point-in-time.** On 2026-09-29 the addresses of
  `api.anthropic.com` were registered to Anthropic, PBC, not a shared CDN. That
  can change. The FQDN rule is enforced per resolved address, not per host name,
  so if the host moves onto shared hosting, every other site on those addresses
  becomes reachable at the network layer. That opens no content path by itself,
  because the agent has no client to use it, but re-check the hosting when you
  enable the lane and periodically. Add exact names to the lane only from a real
  failure, never a wildcard. The same holds for every host you list in
  `providerHosts`, and uzi makes no hosting check of its own for those: a
  CDN-fronted gateway admits the other sites on its addresses.
- **A listed gateway is a content channel you trust.** It holds the run's key,
  writes the model's responses and receives the pages the fetch tool saved. The
  lane's official-sources guarantee holds for model-side content only if the
  gateway neither searches nor proxies arbitrary web content. Not listing such a
  gateway is operator advice, not enforcement. Agent-initiated retrieval still
  goes only through the fetcher and its source log.
- **Redirects.** A gateway can redirect the Claude CLI, so request bodies (the
  fetched pages among them) can reach a redirect destination, and the key can
  reach another path on the same host, or another host under `x_api_key`. A
  redirect can use only the network reach the lane already grants, with the
  shared-address limits above: do not read the policy as cryptographic
  confinement to host names.
- **Provider reach is namespace-wide.** Every lane pod, vendor (Anthropic) runs
  included, can reach every listed host at the network layer, with no per-run
  reach. What one run may send to a gateway is the api's per-run credential
  binding, checked at create and at every claim, not the list.
- **The fetch tool's key screen is byte-exact.** It refuses a request carrying a
  form of the provider key, but a key the agent only partly percent-encodes into
  a URL is not caught and reaches the upstream site and the fetcher's source log.
- **Host changes are not instant.** The api restart and the CNI converge
  separately, and a claim already delivered keeps its credential and reach after
  you remove a host ([Rolling out and removing a host](#rolling-out-and-removing-a-host)).
- **Internal and in-cluster gateways are not supported,** and private reach is
  not promised.
- **Multi-publisher hosts.** The fetcher checks the host, not the path. Allowing
  a host that many publishers share (a code host, an object-storage host, a
  documentation platform, a forum) allows every publisher on it. The site-list
  editor refuses such an entry unless an admin ticks the explicit override, and
  the override is a decision to admit all of them. The built-in list of these
  hosts cannot be complete; review a vendor's community and download hosts
  yourself.
- **Content is not vetted.** The fetcher restricts where content comes from, not
  what it says. A page on an approved host can still hold text that tries to
  steer the model. Treat the analysis a run produces as untrusted input to
  whatever consumes it.
- **Enforcement depends on the CNI.** The lane's policy is only as strong as the
  cluster's enforcement of it; KinD's default CNI enforces no NetworkPolicy at
  all. The fetcher's own address checks are a second layer for the internal
  ranges, but the lane pods' default-deny needs a CNI that enforces it.

## Operations

- **Rotating the fetcher's CA.** The controller reads the CA file once at boot
  and copies it into each lane worker's own token Secret when the worker is
  created. A rotated CA reaches only lane workers created after the controller is
  restarted; a lane worker already running keeps the CA it was created with.
  Restart the controller after a rotation.
- **Changing `providerHosts`.** It changes the api's env and the lane's network
  policies, never a worker pod spec, so no lane worker rolls. The api restarts;
  see [Rolling out and removing a host](#rolling-out-and-removing-a-host).
- **Changing the fetcher URL.** The URL is part of a lane worker's pod
  environment, so changing it changes the pod spec and the controller rolls lane
  pods like any other drift (a busy worker is drained first).
- **Turning the lane off.** With the lane unset the controller stops managing the
  lane namespace: existing lane workers, Secrets and PVCs are left untouched, not
  torn down. Clean them up by hand (delete the leftover `uzi-hw-*` objects in the
  lane namespace), and the chart no longer renders the namespace, policies or
  fetcher. The api provisions no new lane workers, and a job naming a site list
  is refused at create (503 `isolated_lane_unavailable`). Runs already bound to
  a list stay bound and cannot be claimed by any other kind of worker. One with
  no lane worker provisioned stays queued, with a reason telling an admin to
  enable the lane; one whose lane worker was already provisioned or registered is
  not recalled, so that worker may still run it, or fail it at the provision
  deadline if it never registers.
- **Generated fetcher token under Argo CD.** The `generated` source keeps the
  same token across `helm upgrade` by looking up the existing Secret. Argo CD
  renders with `helm template`, where that lookup returns nothing, so every sync
  would generate a new token and hash. For a
  GitOps install set `token.source: existing` and put the token and its hash in
  the managed Secret, for example:

  ```sh
  TOKEN=$(openssl rand -base64 32)
  printf '%s' "$TOKEN" | shasum -a 256
  ```

  Store `$TOKEN` under `UZI_FETCHER_TOKEN` and the printed hex digest under
  `UZI_FETCHER_TOKEN_SHA256` (or the key names you set in the values).
- **Resizing the fetcher.** Raise the memory limit together with `maxInflight`
  or `maxFileBytes` (see the sizing note above), or the kernel can kill the
  fetcher under load.

## See also

- [Egress profiles](egress-profiles.md): site lists, entry rules and the
  multi-publisher override.
- [Admin settings](admin-settings.md#research-fetch-caps): the fetch caps.
- [Hosted workers](hosted-workers.md): the worker controller and run-bound
  workers.
- [ADR-1906](../adr/1906-isolated-fetch-lane.md): why the lane is built this way
  and what a future change must not break.
