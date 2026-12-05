# ADR-1906: Web research runs in a no-internet lane and reads the web only through a fetcher

**Status**: Accepted (PRD #1906 M1-M8 implemented; M8, job integration, shipped as [PRD #1976](../prds/done/1976-site-list-jobs.md). M9, live k8s acceptance, is not done: no lane measurement has been taken on a real cluster, tracked in [#3346](https://github.com/vtmocanu/uzi/issues/3346)). Amended 2026-12-05 by [PRD #4322](../prds/4322-custom-providers-server-lanes.md) M3: the lane's model destinations are the model host plus operator-listed provider gateway hosts, see [the invariants](#invariants-a-future-change-must-not-break) and the residuals. Live acceptance of that change (a real gateway, Antrea and OVN reach, a private CA, shared and organization-funded keys, a mixed fleet) is pending in #4473 and is not verified here.
**Date**: 2026-09-29 (amended 2026-12-05)
**Issue**: [vtmocanu/uzi#1906](https://github.com/vtmocanu/uzi/issues/1906)
**PRD**: [prds/done/1906-official-sources-web-research.md](../prds/done/1906-official-sources-web-research.md)
**Related**: [ADR-0285](0285-worker-egress-tier-trust-model.md) (the two-tier egress model this lane sits beside), [#1651](https://github.com/vtmocanu/uzi/issues/1651) (the allowlist is IP-level, not host-level), [ADR-4320](4320-custom-model-providers.md) (the providers whose gateways the lane's listed hosts serve), [PRD #50](../prds/50-llm-egress-proxy.md) (the proxy that would remove direct model egress)

## Decision (summary)

A research run that must read **official sources only** runs in a third worker
lane with no internet, and reads web content only through `uzi-fetcher`, a
separate service that checks every URL against the run's admin-managed site list
and returns content only for an attempt whose log write the api has confirmed.

- **A separate no-internet lane.** A third hosted-worker namespace
  (`workers.isolatedLane.namespace`, default `uzi-workers-isolated`) at Pod
  Security `restricted`. Its default-deny `NetworkPolicy` admits DNS, the api's
  worker port, `uzi-fetcher`, and its model destinations by exact name on TCP
  443: the model host and any provider gateway hosts the operator lists in
  `workers.isolatedLane.providerHosts` (empty by default; PRD #4322 M3). It
  honours neither `workers.networkPolicy.allowWebService` nor
  `workers.networkPolicy.extraEgress`, and is not gated on
  `workers.networkPolicy.enabled`.
- **The fetcher is the only web path.** `uzi-fetcher` is its own Deployment
  (`api/cmd/fetcher`, built into the api image, no new image), so untrusted
  content is never parsed in the process that holds the api's secrets. It
  fetches per URL, not per address: https on 443 only, no userinfo, host on the
  run's site list at every redirect hop, every resolved address public (checked
  again on the exact address dialed), no proxy, `Accept-Encoding: identity`,
  bytes counted after decoding. Its own `NetworkPolicy` excludes the cluster's
  pod, service and node ranges and the private ranges, so an internal
  destination is refused twice.
- **A per-run credential and a fail-closed source log.** The api mints a
  per-run fetch credential at claim (only its sha256 is stored), revokes it when
  the run leaves the running state, and snapshots the site list onto the run at
  claim. The fetcher forwards the credential, and the api takes the run from it,
  never from a run id the fetcher supplies. The api reserves bytes, a file slot
  and a concurrency slot atomically before each fetch and writes at most one
  `run_fetches` row per admitted attempt; the fetcher returns content only
  after the log write is acknowledged.
- **A fixed tool set.** A lane run gets `Read`, `Write`, `Edit`, `Grep`, `Glob`
  and one in-process fetch tool, and nothing else (no `Bash`, `WebFetch`,
  `WebSearch`, subagents, forge or memory tools). The agent compares the SDK's
  effective tool list to that set at start and fails the run if it differs.
- **Lane-only claim routing.** A profile-bound run can be claimed only by a
  worker the api provisioned into the lane, and a lane worker claims only
  profile-bound runs. The clause sits in `ClaimRun`, outside
  `fn_worker_can_claim`, `required_capabilities`, the clear-requirements action
  and the capability-aware kill-switch, keyed on a server-set
  `workers.isolated_lane` column plus the `isolated_fetch_v1` protocol
  capability. A lane worker reaches only an allowlist of `/api/worker` routes.
- **Model destinations by exact name only.** The lane admits `modelHost`
  (`api.anthropic.com` by default) and the operator-listed `providerHosts` by
  exact name, never a wildcard. uzi renders no OpenAI host by default and the
  lane runs Claude only (the api admits only Claude provider site-list jobs);
  the operator decides what `providerHosts` lists.

## Context

External products need vetted web research, and the requirement is hard: only
official sources. uzi could not enforce that:

1. Worker egress is IP-level (ADR-0285, #1651). Official documentation often
   sits on shared hosting (CDNs, edge networks), so allowing its addresses opens
   TCP 443 to every other site on them.
2. The docker tier is open by design, and the standard tier's list is
   namespace-wide, so no per-run list is expressible.
3. Claude's built-in `WebSearch` runs server-side; no worker network rule can
   restrict or log it.
4. `Bash` is a general network client, so restricting only the named web tools is
   not a boundary.

Name-level egress control is not available from the CNIs uzi runs on (OVN-Kubernetes
`EgressFirewall` `dnsName` is IP-level; Cilium would replace the CNI; a service
mesh brings a whole mesh and handles per-run lists poorly). A fetch service is
the only design that gives a per-URL check and an exact log.

## The decisions

### Remove the general client, then put a check in front of the one path left
The network lane is a backstop, not the whole boundary. DNS recursion and the
model API stay reachable from it, and both need code execution in the pod to
abuse. The real boundary is the tool set: the lane removes the general network
client, and the fixed tool set keeps the agent from getting one back. The two
are load-bearing together.

### The fetcher is a separate Deployment from the same image
It parses untrusted internet content, and the api holds `UZI_SECRET_KEY`, forge
PATs and model tokens. Same repo, chart and release, so no new image and no
release workflow change; a different `command`. Worker to fetcher and fetcher to
api are both TLS with no plain-HTTP mode, because both hops carry credentials.

### Per-run state lives in the api, not the fetcher
Per-replica counters do not add up across fetcher replicas, so totals, file
counts and concurrency are enforced by an atomic reservation in the api. The
fetcher holds only its own service token; the api stores only its sha256.

### Placement is exclusive and server-owned
Reusing capability matching would leave the escape hatches that exist for good
reasons (the kill-switch, clearing a requirement, self-reported capabilities).
The lane clause follows the precedent of the Codex and completion-interlock
clauses instead. The lane marker is written by one statement, from the
provisioner's own decision; no registration, heartbeat or worker input reaches
it. A worker-side purpose check (`laneMismatch`) and the orphan reaper's lane
arms are defence in depth behind the claim clause.

### Only exact model destinations
`modelHost` (`api.anthropic.com` by default) and the operator-listed
`providerHosts` (PRD #4322 M3, empty by default), each by exact name on TCP 443,
through the same Antrea or OVN provider as the standard tier. Antrea renders
one FQDN Allow per name, each after every Drop; OVN renders one `dnsName` Allow
per name before the final Deny. `modelHost` is not a provider host: a gateway
that runs on that name is listed explicitly, and the policy still renders one
rule for it. On 2026-09-29 `api.anthropic.com`'s addresses were registered to
Anthropic, PBC, not a shared CDN. That is a point-in-time observation, and uzi
makes none for a listed gateway: the operator checks the hosting of each name
they list. The FQDN rule is enforced per resolved address, so if a host later
moves to (or already sits on) shared hosting, other hosts on those addresses
become reachable at the network layer. That opens no content path by itself,
since the agent has no client to use it. When PRD #50 lands, the lane is meant
to drop direct model egress, and the `providerHosts` Allows with it.

## Consequences

- A run is placed in the lane only by job creation: a job that names a site
  list is bound to it (M8, shipped as PRD #1976), and nothing else sets a run's
  site list. Turning the lane on renders the namespace, the fetcher and the
  policies and nothing else changes, so with no such job the lane is idle.
  Live acceptance (M9) is maintainer-owned and not done (#3346); the network
  guarantees are what the chart and code are built to enforce, not yet a
  measurement (record the tier and cluster type with every measurement,
  ADR-0285).
- **Residuals, recorded and not closed:**
  - DNS is a channel (a lane pod must resolve names).
  - The model API is a channel (the same class the standard tier accepts for
    `*.anthropic.com`), and so is every listed provider gateway host. A gateway
    is also a content channel, below.
  - The model-host ownership check is point-in-time and must be re-checked. For
    a listed provider host there is no uzi check at all: it is the operator's.
  - A multi-publisher host admitted by an explicit override admits every
    publisher on it; the fetcher checks the host, not the path.
  - Content from an approved host is not vetted; the lane restricts where it
    comes from.
  - Enforcement depends on the CNI; a CNI that enforces no `NetworkPolicy` (KinD's
    default) enforces no lane.
  - **A listed gateway is an operator-trusted content channel** (PRD #4322 D5).
    It holds the run's provider key, authors the model's responses and receives
    everything the run sends the model: the job's inputs, the pages the fetch
    tool saved and the agent read, and the agent's output. The official-sources
    guarantee (a run reads web content only from its site list) holds for
    model-side content only when the listed gateway neither searches nor proxies
    arbitrary web content. That is operator advice, not enforced: uzi cannot
    tell what a gateway does behind its URL, so the operator should not list
    one that does. Agent-initiated URL retrieval is unchanged: it goes through
    the fetcher and its source log.
  - **The fetch tool's key screen is byte-exact.** A provider lane run's fetch
    tool refuses a request whose URL, or whose exact JSON request body, contains
    a form of the run's provider key (`provider_key_in_url`), before any
    connection. A key the agent only partly percent-encodes into a URL is not
    caught and reaches the upstream site and the fetcher's source log: the
    encoded-key residual of PRD #4322 D19, applied to the fetch sinks. It is
    accidental-publication protection only, not a defence against a key the
    agent has deliberately transformed.
  - **Redirects.** The pinned Claude CLI follows gateway redirects (an accepted
    risk, see [ADR-4320](4320-custom-model-providers.md#known-accepted-limit-the-cli-follows-redirects-activated-without-the-relay)).
    Under either auth style a request body can reach a redirect destination,
    and the key can reach another path on the same host, or another host under
    `x_api_key`; Bearer is recommended. A redirect can only use the network
    reach the lane policy already grants, with ADR-0285's known IP and FQDN
    limits. This is not cryptographic confinement to host labels.
  - **The reach is namespace-wide** (D41). Every lane pod, vendor (Anthropic)
    runs included, can reach every listed host at the network layer, with no
    per-run reach. What a run may send to a gateway is the api's per-run
    credential binding, checked at create and at every claim, not the list.
  - **A CDN-fronted gateway shares its addresses.** The rule is per resolved
    address, so every other site on a listed gateway's addresses is reachable
    too. Check the hosting of each listed host.
  - **Rollout and removal are not instant revocation.** The api is a single
    replica with `strategy: Recreate`, so a `providerHosts` change restarts it,
    and claims after the restart use the new list. The CNI converges on its own
    schedule. When a host is added, every lane pod may reach it before the new
    api admits a binding to it. When a host is removed, the api refuses a claim
    to it only once it runs with the updated configuration, after its restart
    (`providerHosts` reaches the api only through its environment). A claim
    already delivered keeps its credential. Its network reach is separate: it
    ends only after the CNI converges and only if nothing else still admits the
    host's addresses. The model host has its own Allow, independent of
    `providerHosts`, and another allowed name on a shared resolved address
    admits the same traffic, because Allows are enforced per resolved address.
    Revocation needs every admission path removed. Cancelling a running job asks its
    worker to stop; the stop takes effect when the worker applies the cancel. An image-only rollback of the api to a
    release from before M3 fails closed: a queued provider site-list job fails
    terminally at its next claim (`credential unavailable:
    provider_lane_unsupported`), and a create gets 409 `provider_lane_unsupported`.
  - **Internal and in-cluster gateways are unsupported.** Names ending in
    `.localhost`, `.local`, `.internal`, `.arpa`, `.svc` or `.cluster.local` are
    refused, and the Drop belts keep the cluster's own ranges and the non-public
    ranges they list unreachable even if a public-looking name resolves into
    one. Reach to a private gateway is not promised.
  - **A private CA is delivered, not bypassed.** `workers.extraCA` reaches a
    lane worker's Claude CLI: the controller sets `UZI_CLI_CA_FILE` on a lane pod
    when an extra CA exists, whatever `workers.uidSplit` says, because the lane
    never takes the uid split (`agent/src/isolated-runner.ts` refuses a claim
    under it, and the controller renders a lane pod without it), and
    `buildSdkEnv` points the CLI's `NODE_EXTRA_CA_CERTS` at it. TLS verification
    stays on. The uid-split caveat in
    [docs/providers.md](../docs/providers.md#gateways-behind-a-private-ca)
    therefore does not arise on the lane. Not live-verified.
- Operationally: a rotated fetcher CA reaches only lane workers created after a
  controller restart; a fetcher URL change is a pod-spec change that rolls lane
  pods; turning the lane off leaves existing lane objects in place for the
  operator to remove; the `generated` fetcher token churns under Argo CD, which
  renders with `helm template` (use `existing`). See
  [docs/isolated-research-lane.md](../docs/isolated-research-lane.md).
- The chart adds a required-value surface (`clusterCIDRs`, an FQDN provider,
  api TLS, workers enabled) that fails the render when missing, so a half-enabled
  lane cannot ship.

### Invariants a future change must not break

1. **No path from a lane pod to web content except `uzi-fetcher`.** The lane
   policy must not gain `allowWebService`, `extraEgress`, an `ipBlock`, a
   wildcard model host, or a fourth in-cluster peer. `scripts/assert-chart-render.sh`
   guards the shape; keep it failing when the policy grows.
2. **The tool set is fixed and checked against what the SDK reports**, not what
   was requested. A new SDK tool that `tools` does not govern must fail the run.
3. **The fetch credential never enters the SDK child's environment** and never
   outlives the claim it was minted for.
4. **The api takes the run from the credential**, never from a run id the fetcher
   supplies, and a fetch whose log write fails returns no content.
5. **Placement is two-way and outside the capability switches.** A profile-bound
   run is claimed only by a server-marked lane worker advertising
   `isolated_fetch_v1`, and a lane worker claims nothing else. The marker is
   never set from a worker's own input.
6. **Every lane-worker route is denied unless listed.** A new `/api/worker` route
   is unavailable to a lane worker until it is added to the allowlist on purpose,
   and none that return third-party content (memory, forge, other runs' traces)
   is added.
7. **The site list is a claim-time snapshot.** An admin edit changes runs not yet
   claimed, and a short introspection cache may delay revocation but never widen
   a list.
8. **Every resolved address must be public, and the dialed address is re-checked.**
   The fetcher's address check and its `NetworkPolicy` are two layers; do not
   remove one because the other exists.
9. **No lane object is rendered when the lane is off**, and existing tiers'
   egress is unchanged by turning it on.
10. **Model destinations are exactly `modelHost` plus the operator-listed
    `providerHosts`, each by exact name on TCP 443** (PRD #4322 M3). Invariant 1
    stands as written: a listed host is a model destination, not a path to web
    content. The policy gains no wildcard, CIDR, other port or in-cluster peer
    for it; Antrea renders each name as an FQDN Allow after every Drop and OVN as
    a `dnsName` Allow before the final Deny. The names are enforced per resolved
    address, with ADR-0285's limits, and not per request hostname. The api admits
    a provider-bound site-list job only for an exact list entry on port 443, at
    create and again at every claim; `modelHost` is not admitted implicitly. One
    chart value renders both the policy and the api's
    `UZI_ISOLATED_PROVIDER_HOSTS` (the chart refuses the variable in
    `api.config` and `api.secretEnv`), and the list never reaches a worker pod
    spec.
    `scripts/assert-chart-render.sh` and `scripts/assert-openshift-render.sh`
    guard the shape; keep them failing when an Allow precedes a Drop, an
    unlisted destination or another port is admitted, or a list entry is
    malformed.
