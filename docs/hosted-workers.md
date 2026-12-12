---
title: Hosted workers
order: 62
audience: user
---

# Hosted workers

A **hosted worker** is a worker whose container the cluster runs for you —
same [worker](./worker-setup.md) in every other respect (it claims your runs,
shows up in **Settings → Workers**, reports online/offline/busy), except
there's no join token to copy and no container to start yourself. It's only
available if your admin has turned hosting on for this instance.

## Provision one

1. Open **Settings → Workers**, then the **Add a worker** tab. If hosting is
   available, the **Hosted workers** card is the first card there, above
   **Register your own worker**.
2. Pick a **type** and a **size** (below), optionally tick **Docker-capable**
   (see [Docker inside a worker](./worker-docker.md) — needs an instance
   whose admin has turned the docker tier on), then **Provision**.

   A Docker-capable worker claims repo-bearing runs only for repos on the Docker worker repo allowlist,
   which only an admin edits at **Admin → Workers → Docker worker repo allowlist**. A run on any other
   repo stays queued unless another eligible (for example non-Docker) worker can claim it; repo-less
   judge runs are not affected. See [Run health](./run-health.md#what-the-flags-mean).

3. The new worker appears under **Your workers** right away and comes online
   on its own, usually within a few seconds — nothing to run, nothing to copy.

A freshly provisioned hosted worker derives which [Anthropic
token](./anthropic-token.md) it spends the same way any other new worker
does: **Auto-select from the pool** if you have at least one pooled token,
else your default token. There's no pin option on this form — bind it to a
particular token afterwards from **Settings → Workers** if you want one.

## Type and size

**Type** picks the worker image — the same choice as
[Worker templates](./worker-setup.md#worker-templates) for a self-run worker:
`base` (Node + git, most repos) or `jvm` (`base` plus a JDK).

**Size** picks how much CPU, memory, and disk the worker gets: **S**, **M**,
**L** (the default), or **L-HIGHMEM**, with larger presets providing more capacity. The provision
form shows the exact numbers next to each option when you pick — they live
there, not here, so they can't say something different from what you'll
actually get. The numbers quoted on this page are the shipped defaults: an
admin can [edit them](#editing-sizes-admins) per instance. Every size also gets the same 20Gi tools cache (`/nix`),
regardless of size or type — the one number that doesn't change with your
choice.

An ephemeral (run-bound) worker, the kind uzi provisions for a single run and
removes once that run finishes and its idle lease ends (see [Ephemeral worker
lease](#ephemeral-worker-lease)), is the exception on `/data`: its `/data` is
its own setting, 40Gi by default and set by the operator, whatever size the
worker runs at. Its CPU and memory still follow its size.

New ephemeral hosted workers default to **M** (1 CPU / 8Gi memory
requested, 4 CPU / 12Gi memory limits), saving 6Gi of memory reservation per
worker compared with **L**. New persistent workers preselect **L** by default (an admin can change the preselected
size with `hosted_default_size`; see [Admin settings](./admin-settings.md#hosted-worker-quota))
(1 CPU / 14Gi requested, 4 CPU / 20Gi limits) for more memory headroom.
**L-HIGHMEM** (1 CPU / 24Gi memory requested, 4 CPU / 32Gi limits) is for
memory-heavy builds and test suites that outgrow **L**. It is a capacity choice,
not a guarantee against out-of-memory kills, and it reserves 10Gi more node memory
than **L**, so pick it only when a workload needs it. A pod only fits on a node with
at least 24Gi allocatable plus its sidecars, and a fleet of them can hit the
worker namespace's shared quota, which shows as a failed replica on the worker's
Deployment. New persistent **M** workers allocate 25Gi of `/data`, and **L** and
**L-HIGHMEM** workers allocate 50Gi. These are the shipped defaults; an admin can
[edit them](#editing-sizes-admins). Ephemeral data uses its independent 40Gi default. Existing data volumes
are converged **upward** to these sizes by the controller when the claim's StorageClass allows volume
expansion; it never shrinks, deletes or recreates a volume. An accepted
expansion grows the claim's request first. The filesystem can stay pending until the
driver finishes the resize online; otherwise it stays pending until the next independently authorized idle roll (for example an image or spec change rolled while idle, or an operator-initiated idle restart per [the supported procedure](https://github.com/vtmocanu/uzi/blob/main/deploy/README.md#remounting-a-pending-expansion-at-an-idle-restart)) remounts the volume. Expansion itself never triggers a roll;
the controller never forces a restart, and logs `pvc-resize-pending` meanwhile. Without expansion
support or the controller's read-only StorageClass access, the volume keeps its capacity and
operators can [expand it in place](https://github.com/vtmocanu/uzi/blob/main/deploy/README.md#expanding-existing-worker-data-volumes).
Existing workers keep their stored size and are not switched to another size; existing **M** workers receive the
1-CPU request and 4-CPU limit when the controller next rolls their pod spec.
The ephemeral default size is an [admin setting](./admin-settings.md#ephemeral-workers)
(**Admin → Workers**, default `m`), changeable without a restart. An operator can pin it
instead with `workers.ephemeralDefaultSize` in the chart (`s`, `m`, `l`, or `l-highmem`;
unset by default, invalid values fail rendering), which locks the admin field; setting
`UZI_EPHEMERAL_DEFAULT_SIZE` in `api.config` or `api.secretEnv` also fails rendering
(move it to `workers.ephemeralDefaultSize`). Non-chart deployments can set
`UZI_EPHEMERAL_DEFAULT_SIZE`, which falls back to `m` when invalid.
Users can choose another size when provisioning a persistent worker.

**Every size costs you the same, 1 of your quota below**; there's
no personal cost to picking bigger. Size for your actual workload anyway,
not to save quota: **L** for large projects (a big JVM test suite, a large
`go build`), **S** for light repos. A hosted worker's CPU, memory and disk
are real capacity on a shared cluster, so an oversized pick you don't need
is capacity someone else's worker doesn't get.

### Editing sizes (admins)

The **Worker sizes** card on **Admin → Workers** edits the CPU request and limit,
memory request and limit, data disk and DinD disk of each shipped size (`s`, `m`,
`l`, `l-highmem`). **Reset** on a customized size returns it to its shipped values.
**Add size** adds a size of your own and **Remove** deletes one you added; shipped sizes
can be edited and reset but never removed.

- **Adding.** The table holds up to 16 sizes. A name is lowercase letters, digits and
  hyphens, starts with a letter and is at most 16 characters. A new size is validated
  against the same chart ceilings as an edit. If the name was added after your table
  loaded (for example by another admin), your add is refused as a name conflict rather than overwriting theirs, and the
  form keeps the values you entered. Admin-added sizes appear in the
  provision form, in the `SIZE` column of `uzi worker list` and `uzi worker get`, and
  in the TUI. They can also be chosen as the
  [ephemeral default size and the default size for new workers](./admin-settings.md#hosted-worker-quota).
- **Removing.** A size is refused while any worker uses it or either default-size
  setting (`hosted_default_size`, `ephemeral_default_size`) names it; the refusal
  says what holds it. Change those first, then remove.
- **Same gate as edits.** Adding follows the ceilings and the read-only rule below;
  removing follows the read-only rule.

- **What an edit reaches.** The selectors on Admin → Workers update right after a
  save; a provision form that is already open keeps its numbers until you reopen or
  reload it. Existing idle workers pick up CPU and memory changes through the
  controller's paced roll; a busy worker rolls once it is idle. A disk-only edit
  rolls nothing: claims grow in place where the StorageClass allows expansion.
  Lowering a disk only affects new workers, because claims never shrink (the editor
  warns before saving an edit or reset that lowers a disk).
- **Chart ceilings.** A value above the namespace LimitRange ceilings is refused
  with a message naming the chart value to raise. The binding ceiling is the minimum
  over the enabled tiers: `workers.limitRange.max.cpu`, `.max.memory` and
  `.maxPVCStorage`; `workers.docker.limitRange.*`;
  `workers.isolatedLane.limitRange.max.*`. The DinD disk is checked against
  `workers.docker.limitRange.maxPVCStorage` only when the docker tier is enabled
  (`workers.docker.enabled`), and not when `workers.docker.dindDataSize`
  overrides it. ResourceQuota is advisory only: an edit that does not fit shows a
  warning but saves, a quota of zero is accepted, and quota values the api cannot
  read show as "quota check unavailable", never as unlimited or as fitting.
  The docker tier's check counts only the worker container's requests, not the
  DinD sidecars', so it always also shows "quota check unavailable"
  (incomplete): no exceeded warning there does not mean the pod fits.
- **Read-only until supported.** The editor stays read-only, and saves are refused
  with `409`, until the controller advertises support on a fresh status report. On
  a rolling upgrade the api rolls first, so the card unlocks once the new controller
  reports in. Downgrading the api or the controller after a customization is
  unsupported.
- **Refusals.** A size the controller refuses (above its own ceilings) or a PVC the
  cluster rejects at create shows on the worker as provisioning or upgrade
  failed, and in [Admin health](./admin-health.md) on the **Worker image roll** check (`fleet.roll`).
  The Worker sizes card marks each refused size **Refused** in its row, names up
  to three of its affected workers, and says how many more there are, linking to
  Admin health. Only fresh controller reports count.

`uzi worker list` and `uzi worker get` show a `SIZE` column; see
[CLI reference](./cli.md#worker-size).

## Your quota

You may hold a limited number of hosted workers at once (an admin-set quota,
shown on the provision card as "N of M used"); provisioning past it is
refused until you delete one. At quota, the card's "delete one to provision
another" text is a link back to **Your workers**, so you don't have to hunt
for the tab yourself. See [Admin settings](./admin-settings.md#hosted-worker-quota)
for how an admin sets it — including turning self-service off entirely.

## Deleting one

**Settings → Workers → Delete**, same as any worker, but a hosted delete asks
you to confirm first: unlike deleting a worker you run yourself (which only
revokes its token — the container keeps running until you stop it), deleting
a hosted worker **permanently destroys its disks**, including its tools
cache, so a replacement re-downloads everything from scratch. There's no
owner restart action in this version. Read the blocking diagnosis before deciding
whether deletion/re-provisioning is appropriate: it destroys the existing disks
and does not repair a shortage of node CPU or memory.

## Status

A hosted worker's online/offline/busy status works exactly like any other
worker's — a heartbeat, nothing pod-level. If one never comes online, that's
one of the checks an admin can now see cross-user in **Admin → Health**
(`fleet.roll`, see [Admin health](admin-health.md)) — it names the blocking
container and reason for a stuck roll, across every owner's fleet, without
anyone needing to check the pod by hand. Your own **Settings → Workers** also
shows roll failures, first-provision progress/failure, and **waiting for capacity**
when the scheduler reports a verified CPU/memory shortage. Capacity blockage
requires waiting, a smaller worker, or added capacity; Pending claims alone do
not establish storage health. See [Worker versions and upgrades](worker-upgrades.md).

## Hibernation

An admin can put an idle persistent hosted worker to sleep. **Hibernating** scales
the worker's Deployment to 0 replicas and frees its CPU and memory. The worker
row, its join-token Secret and all its volumes are kept, so waking it brings back
the same worker with its cache and data. Ephemeral, compose and local workers are
never hibernated.

Hibernation is off by default. An admin turns it on with
[`worker_hibernation_enabled`](./admin-settings.md#worker-hibernation).

Admins hibernate and wake a worker with the **Hibernate** and **Wake** buttons in
**Admin → Health**, in the **Fleet, all users** table (see
[Admin health](admin-health.md)). Both are web-only (cookie session plus CSRF);
the CLI's admin tokens are read-only, so there is no CLI verb to hibernate or
wake. Waking is never gated by the setting.

A worker passes through these states:

| State | Meaning |
|---|---|
| `hibernating` | Preparing: the controller is checking the worker is safe to scale down. |
| `hibernated` | The Deployment is at 0 replicas. |
| `waking` | A wake was requested; the Deployment is scaling back up. |

Hibernate is refused, with a reason, when the worker:

- has any assigned run that is not terminal;
- has an open recovery custody hold;
- is under a manual or controller cordon, or in a maintenance or DinD phase;
- has no registered pod identity;
- is named by the wake of a queued run that is still waiting for it (code
  `pending_wake_demand`; the wake row is kept until the run leaves the queue, so a
  run is never stranded);
- or the controller has not advertised hibernation support recently.

The controller can still refuse after the request is accepted (an open, unreadable
or retained-claim roll reservation (`roll_reservation`), a finished roll while
another worker in the namespace that is not positively attributed to a different
owner carries, or cannot be shown not to carry, roll metadata
(`roll_cohort_cleanup_pending`; a desired worker the controller cannot render
counts, and one whose placement fails counts in every namespace), a
disk-pressure recycle, DinD maintenance, a busy
worker, or a layout migration). Completed roll history from a finished roll is
retired before sleep, so it does not block hibernation by itself; with
`roll_cohort_cleanup_pending` the roll history is left in place and the hibernation
can be retried later (the automatic pass retries after its cooldown, or an admin
retries). Known limit: peer evidence is not filtered by coverage pool, so when one
owner has two or more coverage pools (different capability sets) in a namespace,
each finished roll leaves every pool's canary with a completed marker, and those
canaries keep refusing each other with `roll_cohort_cleanup_pending` until the owner's
next image roll in that namespace retires it; retries alone do not clear it.
Likewise, a non-ephemeral desired worker that cannot be rendered keeps refusing
every finished-roll canary in its namespace (in every namespace when its placement
fails) until it renders again or is removed (fix its template, size, or the Docker
or isolated namespace configuration). If
nothing was scaled down, a refusal returns the worker to normal.
Preparation that does not finish within 10 minutes is withdrawn into a wake.

A wake completes only when the new pod registers (or the original pod is still
alive). A wake not confirmed within 15 minutes records `wake_error` on the worker
("wake not confirmed within 15m"), shown as a wake error. The worker stays waking, and the error clears once
the wake settles.

A waking worker that is the pool's current canary settles its wake even while the
pool is held as `duplicate canary reservations unresolved; explicit recovery
required`. The controller binds its own op through the existing metadata-only
op-annotation write, preconditioned on the observed UID and resourceVersion, and
reports `ready` from a fresh observation on a later tick; several waking current
canaries each bind only their own op. The pool stays held until an operator or a
later roll resolves the duplicate. The wake is refused on any tick in which a pool
entry makes a roll write (confirmed or not), so a write that keeps failing keeps it
waiting, and a claim mirror on the canary's data claim, even a matching one, still
holds it. A custody-held canary is allowed.
Duplicate recovery itself is described under
[Draining and cordoned](#draining-and-cordoned).

A wake from zero replicas waits until the old pod has fully stopped, meaning every
container (init and ephemeral included) has terminated. A pod whose containers are
still running or stopping holds the wake, including a `Failed` (evicted) pod that is
still being killed and a pod that is still terminating. A `Succeeded` or `Failed` pod
kept only by a finalizer, with every container terminated, does not hold it. A container
whose end Kubernetes could not confirm (terminated with reason `ContainerStatusUnknown`,
which does not prove the process died) or that is still waiting, for example one that
never left init, counts as not stopped. Such a pod, typically eviction residue, holds
the wake: after 15 minutes the worker records `wake_error`, and the wake keeps waiting
until the pod is removed. Another stuck case is a pod on an unreachable node: it keeps its last running
container statuses, so it holds the wake, and the wake may not recover until the node
or the pod object is removed.

Force-deleting such a pod removes the API object but does not prove its containers
stopped. They may still hold the worker's ReadWriteOnce data volume, and the wake would
then start a new pod beside them. Before force-deleting, confirm the node is really down
(powered off or fenced from its storage); otherwise recover the node so kubelet can
finish the shutdown. The wake proceeds on the first controller tick after the pod is
gone.

A hibernated worker wakes when an admin presses **Wake**, when the setting is turned
off (every hibernated or still-hibernating worker, ten per sweep), or on demand. On
demand means a queued run of any kind, chat, judge and cross-check included, that no
online worker of its owner can claim but that a hibernated or still-hibernating worker of
the same owner could claim once awake. The sweeper wakes one such worker per run, the one
asleep longest, and a worker already waking is preferred, so one woken worker serves every
run it is eligible for and no sibling is woken. A still-hibernating worker with demand is
withdrawn into a wake. A queued run that only a full (saturated) online worker could take
waits as before and does not wake anything. Demand wakes work whether
`worker_hibernation_enabled` and `ephemeral_workers_enabled` are on or off, and run before
ephemeral provisioning on the same sweep, so sleeping capacity is used first. While the
wake is not older than 15 minutes (counted from the first wake of that run) no ephemeral
worker is provisioned for that run; a run the woken worker cannot serve is unaffected, and
after 15 minutes provisioning proceeds as today.

**Health.** While a run waits for a waking worker, its owner sees the reason "your
worker is waking from hibernation". The `fleet.capacity` check treats a wake younger
than 15 minutes as transient. Admins get an instance-scoped **Admin → Health** check,
`fleet.hibernation_wake`, that warns when a wake failed or is not confirmed within 15
minutes (it lists up to 10 workers); see [Admin health](admin-health.md).

Status shows in `uzi worker list` and `uzi admin workers`; see
[CLI](./cli.md#hibernated-workers). The design is in
[PRD #4205](../prds/done/4205-worker-hibernation-sleep-wake.md).

### Automatic hibernation

With `worker_hibernation_auto` on (and `worker_hibernation_enabled` on), the api
hibernates idle workers itself; see
[Admin settings](./admin-settings.md#worker-hibernation). Enable it only once the
[cache cleanup before sleep](#cache-cleanup-before-sleep) ([PRD #4206](../prds/4206-worker-hibernation-cache-cleanup.md))
is deployed, including the worker support it needs: a worker image that advertises
the `hibernation_cache_prune_v1` capability. Otherwise workers sleep without their
Docker cache pruned.

**Idle.** A worker is idle when no run of any kind is assigned to it and nothing has
finished on it for `worker_hibernation_idle_after` (default `336h`, between `1h` and
`2160h`). The idle clock starts from the latest of the worker's last finished run,
its last completed wake, and its creation. Logins and heartbeats do not count. A
user's last or only worker is included, and there is no per-user opt-out.

With [surplus mode](#surplus-warm-reserve) on, a pooled worker's long clock is owner-wide
instead: see [Owner-wide long clock](#owner-wide-long-clock).

**The pass.** The sweeper runs the pass at most once per minute and hibernates at
most 10 workers per pass, oldest idle first. Each worker goes through the same
admission checks as a manual hibernation (see the refusal list above) and the same
[cache cleanup](#cache-cleanup-before-sleep). The idleness is re-checked on the
locked worker row, so a run assigned or finished in the meantime wins. At that
point the pass also re-reads the automatic-mode switch: off ends the pass, and a
read failure prevents that candidate from being admitted.

**Refusals.** A worker the pass could not admit is recorded with a reason and moves
to the back of the queue for an hour (`HibernationAutoRefusalCooldown`; the order
puts workers refused in the last hour after the rest), so blocked workers do not
starve clean ones. When the controller refuses before scaling down, the worker is
not tried again for at least 1 hour. Admin health's `fleet.hibernation` check names
idle workers that are blocked this way and runs that have been parked past the
threshold; see [Admin health](./admin-health.md).
With surplus mode on, the check judges a pooled worker by the
[owner-wide long clock](#owner-wide-long-clock): it lists the worker only when it is
long-idle and a block was recorded at or after that anchor, so a refusal recorded by the
surplus rule alone does not raise it.

**Waking.** Every completed wake restarts the idle clock: a manual wake, a demand
wake, turning the setting off, or a withdrawn hibernation. A woken worker gets a full
threshold before it is considered again.

With surplus mode on, the long clock of a pooled worker is the exception: only completed
manual and demand wakes extend it, and warm and system wakes do not (see
[Owner-wide long clock](#owner-wide-long-clock)). The surplus clock still restarts on every
completed wake.

**Record.** Automatic hibernations write no hibernation audit event. The worker's
hibernation reason reads "automatic: no run activity for ..." (for example
"automatic: no run activity for 14d"); a surplus admission (below) reads
"automatic: surplus in pool, idle ..." (for example "automatic: surplus in pool, idle 2h").

#### Surplus warm reserve

With `worker_hibernation_surplus` on (default off; effective only while
`worker_hibernation_enabled` and `worker_hibernation_auto` are both on), the pass
also hibernates surplus workers sooner than the long idle rule. Among an owner's
interchangeable workers, one idle, ready worker stays awake and the pool's other
idle workers are hibernated once they have shown no run activity for the surplus
threshold, `worker_hibernation_surplus_idle_after` (default `2h`, between `15m` and
`336h`). The pass uses the shorter of that and `worker_hibernation_idle_after`; the
settings card shows a hint when the surplus threshold is longer. See
[Admin settings](./admin-settings.md#worker-hibernation). The long
`worker_hibernation_idle_after` rule still applies, within the same per-pass budget
and one-change-per-owner limit.

**Equivalence pool.** Workers are interchangeable when they share the same owner,
template, size, isolated lane, Docker setting, effective capabilities, protocol
capabilities, max concurrent runs and cross-check slots. Ephemeral and unregistered
workers are in no pool, so the rule never touches them.

**Ready.** A worker counts as ready when it is online with a fresh heartbeat, awake,
accepting new work (not cordoned, draining or in maintenance), has no assigned run, has
no pending-outcome overflow, its cache cleanup has settled, and its memory authority is
not lost. A worker that reported losing memory authority is not counted as ready. A
worker advertising memory authority reporting (`worker_memory_pressure_v1` and
`worker_memory_authority_claim_v1`) is counted as ready only after a recent `held`
report from its current registration, within the worker heartbeat-staleness window.
Until then its memory authority is unknown; after a loss it is lost. Neither is counted.

**Which worker stays.** The kept worker is the most recently used ready one in the
pool. A locked owner vault, the owner's custody-hold limit and an instance intake
pause do not affect which worker is kept.

**Limits.** The pass makes at most 10 state changes, and at most one per owner per pass,
oldest first. A worker the usual admission checks refuse records its blocker as it does
today (see the refusal list above and
[Diagnosing a blocked hibernation](#diagnosing-a-blocked-hibernation-or-a-stuck-roll)).
If the api runs with `UZI_ACTIVE_SNAPSHOT_DISABLED`, memory authority is unknown, so
memory-capable pools are not surplus-hibernated.

**Docker workers.** A surplus sleep goes through the same
[cache cleanup before sleep](#cache-cleanup-before-sleep) as any hibernation, so a
worker advertising `hibernation_cache_prune_v1` whose cleanup completes re-wakes with a
pruned build cache.

##### Owner-wide long clock

While `worker_hibernation_surplus` is on, the long idle clock
of a pooled worker runs from the latest of the owner's run activity, the worker's
creation, and its last completed manual or demand wake. Owner run activity is any run of
the owner, including runs on no worker; a run that is not terminal keeps the owner
active, so none of its pooled workers is long-idle. Warm and system wakes do not extend
this clock. The surplus clock above still restarts on every completed wake. An unpooled
worker keeps the per-worker clock described under Idle.

##### Warm reserve replenishment

When no ready idle worker is awake in a pool, the api
wakes one automatically hibernated member so the owner's next run finds a warm worker.
All of these must hold:

- The pool (at least two members) has no ready idle worker, no waking worker whose wake
  has not failed, and no member with a demand wake pending.
- The owner was active within the idle threshold (`worker_hibernation_idle_after`) or is
  active now.
- Instance intake is not paused. Only the instance intake pause suppresses a warm wake: a
  locked owner vault and the owner being at the custody-hold limit do not, because a
  warm worker is still useful there (cross-check and continuation claims and chat claims
  are exempt from the limit).

The wake takes a member the automatic pass hibernated (a manual hibernation is never
warm-woken); a member that is still preparing is withdrawn first, then hibernated
members, most recently used first. A member with a wake error, a manual cordon or
maintenance in effect is never chosen. The worker's reason reads "automatic: warm
reserve". It counts against the same 10 per pass and one per owner budget as a
hibernation, and it writes no hibernation audit event. When memory authority is not
persisted (`UZI_ACTIVE_SNAPSHOT_DISABLED`), memory-capable pools get no warm wake, as for
the surplus sleep.

#### Diagnosing a blocked hibernation or a stuck roll

The worker JSON carries the pass's last recorded blocker and, for a hosted
worker, the controller's retained image-roll marker. Both are evidence for an
admin to read; neither changes behavior, and the controller stays the authority
for refusing hibernation and for rolls.

```sh
uzi admin workers --json
```

Per worker, `uzi admin workers --json` (and `uzi worker list --json` / `uzi worker get --json`
for the owner's own workers) carries:

- `hibernation_blocked_reason`: the workersvc code of the last recorded blocker of the
  automatic pass (for example `controller_refused`), or null. For
  `controller_refused`, `hibernation_reason` holds the controller's refusal code.
- `hibernation_blocked_since`: when this reason started holding. It restarts only when the
  reason changes.
- `hibernation_blocked_at`: when the pass last observed it.

These are the **last recorded** blocker, not the current state: they are not cleared when
the worker returns to work, so read them with the worker's status and
`hibernation_state`.

- `roll_marker` (hosted workers only; display-only): `state`, `canary`, `completed`,
  `target_version`, `coverage_group` (an opaque 16-hex id that tells coverage groups apart
  and never carries the raw annotation or nonce), `reservation` (whether the controller sees
  a roll reservation, the fact that makes it refuse hibernation with `roll_reservation`),
  `blocked` (the controller's roll blocker) and `observed_at` (when the api received the
  report). `canary`, `completed`, `target_version` and `coverage_group` are set only when
  `state` is `present`; `reservation` and `blocked` only when the report is fresh.

`roll_marker.state` tells apart what the controller could and could not see:

| State | Meaning |
|---|---|
| `present` | a roll marker exists and was decoded |
| `unreadable` | a roll annotation exists but could not be decoded |
| `absent` | positively no marker |
| `unavailable` | the controller's cluster snapshot failed or was incomplete, so it cannot say whether a marker exists |
| `unknown` | no fresh report: an older controller, evidence older than the 60 second receipt TTL, an invalid value, or a worker not reported while preparing, hibernated or cleaning |

Read `absent` as a fact and `unavailable` and `unknown` as missing evidence: neither
shows that no roll is held. `roll_pacing` is unchanged; completed history now shows
through `roll_marker`.

`uzi worker list`, `uzi worker get` and `uzi admin workers` print the same facts after
the table as `Hibernation blocker (last recorded)` and `Roll marker` lines, see
[CLI](./cli.md#hibernated-workers). The web **Admin → Health** Fleet card shows a
"Hibernation blocker (last recorded)" line and a "Roll marker:" line per worker. The
`fleet.hibernation` evidence names the same refusal; see
[Admin health](./admin-health.md).

### Cache cleanup before sleep

A [Docker-capable](worker-docker.md) worker runs one cache prune while it is
`hibernating`, before the Deployment scales to 0. It removes only what the daemon
can rebuild: `docker image prune -f` (dangling images) and `docker builder prune -f`
(build cache). It never removes containers, volumes, `/data` content or run
directories, and it has no disk-pressure precondition. It is separate from the
[pressure prune and DinD maintenance](worker-docker.md#hibernation-cache-prune).

The cleanup needs a worker that advertises the `hibernation_cache_prune_v1`
capability. A worker without it (an older image, or `workers.diskRecycleEnabled:
false`, which also turns off the pressure prune) is not pruned and shows
"cleanup skipped: this worker cannot prune its Docker cache"; it still hibernates. Workers that are not
Docker-capable have no cleanup and show nothing.

**Start fence.** The worker runs a command only after the api confirms the attempt
has started. The api confirms only while the worker is `hibernating`, no
cancellation is pending, and both the api (no non-terminal run, no open custody
hold, no pending wake demand) and the worker's own fresh report (no local claims or
executions, custody clear, the claim gate held exclusively) show it idle. Claims stay
fenced until the attempt settles, however the hibernation ends.

**Outcomes.** The Workers row shows a short phrase; the raw reason code is in
`uzi worker list --json` and `uzi admin workers --json` as
`hibernation_cleanup.reason`.

| Shows | Meaning |
|---|---|
| `cleaning up` | The attempt is requested or running. |
| `cache pruned` | At least one of the two prune commands exited 0 and none ended in an unknown state. A cancel between the two commands still reads `cache pruned`. |
| `cleanup skipped: <reason>` | The prune did not run (or no command ran). The reason is one of: "this worker cannot prune its Docker cache", "Docker was not reachable", "work custody could not be confirmed", "the worker had active work", "a run was being claimed", "the worker was not idle", "hibernation was cancelled", "the worker restarted", "the worker was interrupted", "the worker holds unpublished work", "a queued run needed the worker", "Docker maintenance was running". An unrecognised code from a newer api shows as its own text. |
| `cleanup interrupted` | The controller observed that the attempt's pod stopped before a result arrived. |
| `cleanup settlement unknown` | A command may have run, and nothing yet shows how it ended. |

A refusal for any of seven safety reasons (custody could not be confirmed, active
work, a run being claimed, a claim gate that was not exclusive, an open custody
hold, pending wake demand, or Docker maintenance running), or a failed re-check of
those at settlement, withdraws the hibernation into a wake, with the reason
recorded. A refusal because the Docker daemon was unreachable, or a
cancelled attempt, does not: the worker hibernates and shows the reason. An admin
wake, demand for the worker, or the preparing deadline only requests cancellation of
an unsettled attempt; they never reopen claims. A cancelled attempt that never
started settles at once as skipped; a started one stops before its next command.

**Unknown settlement.** An attempt becomes unknown when its result is not reported
within 10 minutes of starting, a command's end could not be confirmed, or the worker
re-registers while the attempt was started. The worker stays fenced (`hibernating`,
or `waking` after an admin wake, a demand wake or the setting being turned off) and an admin sees the
`fleet.hibernation_cleanup` check in [Admin health](admin-health.md). The api asks
for reconciliation at most every 5 minutes. Only two things clear it:

- a late result from the same worker process that was told to start (the same
  attempt id and registration);
- the controller observing the attempt's own pod still present and fully stopped
  (the Workers row then shows `cleanup interrupted`).

A pod that has disappeared, a new pod or registration, a later prune, or a
daemon error response is not evidence. **Accepted residual:** if neither arrives,
the fence and the blocker stay. There is no acknowledge or override route, and the
worker cannot be deleted (409) while an attempt is unsettled.

If a cleaning worker's pod disappears before the controller observed it terminated,
the fence holds indefinitely: pod absence is never evidence (the same residual as a
`ContainerStatusUnknown` pod). A deleted Deployment alone does not: while the stopped
pod is still listed, the controller reports it and the attempt settles.

**Preparing deadline.** The 10 minutes are counted from when the cleanup settles
(or from the request, if later), and do not run while an attempt is started or
unknown; a worker whose attempt is only requested is still withdrawn at the
deadline.

The Codex command cache (`/var/cache/uzi-codex-cmd`) is an `emptyDir`, so it is
freed when the pod stops and needs no cleanup step.

The design is in [PRD #4206](../prds/4206-worker-hibernation-cache-cleanup.md).

### Volume retirement dry run (M1)

A hibernated worker keeps its volumes. [PRD #4208](../prds/4208-worker-hibernation-volume-retirement.md)
will let uzi delete the volumes of a worker that has been hibernated for 21 days
(504 hours) when it can prove they hold nothing protected. This release ships only the
first step, a **dry run**: **no volume is deleted**, and no setting turns deletion on.

- **Inventory at hibernation.** Cache cleanup settles before inventory starts, so
  cleanup cannot change the inventoried state or compete for its writer exclusion.
  On the Docker lane, while a worker prepares to
  hibernate, the controller reports the identity of the pod and its volumes, and
  the worker reports what its volumes hold: attempt trees, clones, journals and
  tracking refs with their classification, plus any Docker container (stopped
  included), volume (named or anonymous) or other state. The api stores the
  inventory only when it matches that identity and the worker's current
  registration, and the worker must keep writers excluded until the pod is gone.
  Workers hibernated before this release, workers without the capability, and
  the plain and isolated lanes have no usable inventory, so they are blocked
  once past the retirement period (until then they are not yet eligible), and
  their volumes are retained.
- **Heartbeat failures.** A transient inventory-heartbeat error keeps the worker's
  writer exclusion in place. Reports that exclusion was lost are retried until
  acknowledged; compatibility retries that omit the report do not acknowledge it.
- **What blocks.** An incomplete, invalid or unproven inventory; a protected,
  unknown or unrecoverable source; a source that needs a receipt (for example a
  failed run's tracking ref) without a valid, unexpired capture of its latest
  bytes; unproven working-tree bytes; any Docker container or volume; and the
  worker-level refusals (non-terminal runs, an open custody hold, a recovery
  capture replicated on the worker, an active publication-resume custodian, a
  manual cordon, draining, maintenance). A terminal run or a released hold is
  not a receipt.
- **Pressure-only builder leg.** When this leg is configured, the inventory reports
  the uncovered writer `dind_builder` and is incomplete. This includes the default
  Docker prune configuration. Its client can close before the daemon has finished
  pruning, so local child settlement cannot prove writer exclusion. Pressure
  cleanup continues with its existing behavior; the volumes remain protected.
- **Idle cache prune.** Every Docker worker's inventory also reports the uncovered
  writer `dind_prune` (the idle cache prune) and is incomplete, whether or not the
  prune is enabled. A Docker worker whose daemon socket never came up, or whose
  pod-epoch lock mode is unsupported, answers `unsupported` naming it. The prune
  client can close before the daemon finishes, so retirement stays blocked.
- **Conditional only.** A worker that nothing blocks is reported as "would retire
  only after M2 verifies": the volumes' actual PV reclaim policy, and that no
  other pod mounted them between the controller's observations (only sampled in
  M1). The StorageClass reclaim policy is shown as a proxy on every row that is not
  cancelled, when the inventory recorded the claims (blocked and not-yet-eligible rows say "actual PV unverified"), and
  `Retain` is flagged, because deleting a claim whose PV is `Retain` frees nothing. M2 must
  verify both before it may delete anything.
- **Where it shows.** The instance-scoped `fleet.hibernation_retirement` check in
  **Admin → Health** lists at most 10 workers and evaluates at most 50 per
  refresh, oldest first; see [Admin health](admin-health.md). A wake after the
  inventory was taken cancels it ("cancelled: wake requested").

### Downgrading

Operators rolling back past this feature, in order:

1. Turn `worker_hibernation_enabled` off.
2. Wait until no worker is `hibernating`, `hibernated` or `waking`. The sweeper
   wakes at most 10 workers per pass.
3. Stop the api. Rolling back 00441 is a no-op and 00440 drops `fn_placement_admitting_workers`, which
   this api's ephemeral provisioning and demand-wake queries call, so this api
   cannot keep serving once 00440 is down. Expect a brief outage window.
4. Roll back migrations 00441, then 00440, then 00439, then 00438. Down of 00438 refuses
   while any worker is not awake; Down of 00439 drops the wake records, which
   are transient demand memory, without refusing. The rollbacks
   briefly take exclusive locks (00438 on the workers table; 00439 on the runs
   and workers tables), so do them in a quiet window.
5. Start the older api. An older api cannot claim runs on the new schema, so it
   only runs once all four migrations are rolled back.

If the controller is rolled back mid-operation, affected workers stay fenced in
`waking` until a hibernation-capable controller returns.

The [cache cleanup](#cache-cleanup-before-sleep) adds a further ordering. The api is a
hard singleton (`Recreate`), so there is no old and new api side by side. To roll
back past the hibernation cache-cleanup migrations (the cache-cleanup migration and
the validate migration that follows it):

1. Turn `worker_hibernation_enabled` off.
2. Wait for every cleanup attempt to settle, not only for the workers to wake: an
   unknown attempt keeps its worker fenced and blocks this step until it clears.
3. Stop the api. It must stay up until step 2 completes, because it receives the
   settlement reports, but it queries the columns the cache-cleanup migration's Down
   drops, so it cannot keep serving during the rollback.
4. Run goose down past both migrations. The validate migration's Down is a no-op;
   the cache-cleanup migration's Down refuses while any attempt is unsettled.
5. Start the older image.

Starting an older image outside this procedure is unsupported: it does not know the
attempt, and could scale a worker down in the middle of a prune. CHECK constraints
on the worker row refuse an old-code write that would reopen claims during an
unsettled attempt, so such a write fails instead of silently dropping the fence.

## Moving workers to a new node pool

Changing `workers.nodeSelector` or `workers.tolerations` rolls every worker with its
old volumes. When the new nodes are a dedicated, tainted pool, possibly in a different
storage topology zone, those volumes may not attach there. The opt-in
`workers.newPlacement` chart value lets you move workers one at a time instead, by
recreating each worker's volumes where the new placement applies.

How the stamp works:

- While `workers.newPlacement` is set, the controller stamps a worker volume it
  creates with the annotation `uzi.dev/placement: new`, unless that worker still has
  an unstamped volume (then the new volume is created unstamped, per the rules below).
  It never adds, removes or rewrites the stamp on an existing volume, and it deletes
  nothing.
- Per worker on each reconcile pass: if any of its volumes is Terminating, it creates
  none; if none exist, it creates all of them stamped; if all existing ones are stamped,
  it creates the missing ones stamped; if any existing one is unstamped, it creates the
  missing ones unstamped.
- A worker is stamped when `newPlacement` is set and every one of its volumes is
  stamped (a worker with no volumes counts as stamped). Stamped workers render
  `newPlacement`; all others render the global `workers.nodeSelector` and
  `workers.tolerations`.
- For a stamped worker both `newPlacement` fields replace the global ones, they do not
  merge. A tolerations-only `newPlacement` therefore renders no node selector at all:
  keep `kubernetes.io/arch: amd64` in `newPlacement.nodeSelector` and repeat any global
  toleration the worker still needs.
- Setting `newPlacement` rolls no worker that is still on the global placement: those
  workers' pod templates are unchanged. Clearing it sends stamped workers back to the
  global placement; the stamps are kept, so setting it again resumes. Changing it, or
  setting it again with values different from before, changes stamped workers' pod
  templates, and they roll through normal roll admission. A roll does not move their
  volumes. Before retargeting `newPlacement`, confirm the new nodes can attach every
  stamped worker's existing volumes. If they cannot, do not apply the retarget, or those
  pods stay Pending: every stamped worker's placement changes at once, so the per-worker
  procedure below cannot move them gradually. Plan a separate storage or cohort
  migration instead.
- Which volumes are recreated decides which workers move. A recycle for data plus Nix
  pressure on a plain worker moves it. A Nix-only size recycle stays on the old
  placement, and so does a Docker pressure recycle, which keeps `/data`. Run-bound
  (ephemeral) workers get fresh volumes, so they move. Hibernation is unchanged.

Before you start, check the worker StorageClass (`workers.storageClass`, or the cluster
default when it is empty). It must use `volumeBindingMode: WaitForFirstConsumer`, or
otherwise provision in the new pool's zone. With `Immediate` binding a recreated volume
is provisioned before any pod asks for it and can land in the old zone, after step 2.6
has already deleted the worker's data; the worker then stays Pending on the new pool.
Delayed binding alone is not enough: the provisioner must also be able to create
volumes in the new pool's topology (no `allowedTopologies` or storage policy limited to
the old zone). Prove it first, for example with a throwaway claim and pod pinned to a new
node, before deleting any worker's volumes.

Also test whether an existing worker volume can attach on a new node: pin a throwaway pod
to a new node that mounts a disposable or retired volume still on the old backing
datastore, topology and storage policy, and not mounted elsewhere. A fresh copy
provisioned for the test proves only new-volume creation. If the old volume cannot
attach, step 3 is safe only after every worker has moved: a worker still on its old
volumes would stay Pending under the new global placement.

Procedure (it moves unstamped workers that are on the global placement):

Do not manually delete or replace worker claims while the controller is running.
Concurrent partial recreation can leave the worker on global placement rather than
move it; follow the stop-and-confirm sequence below.

1. Set `workers.newPlacement` (`nodeSelector` and `tolerations`) in your values and
   apply it (`helm upgrade`, or let the GitOps sync finish). Editing the values file alone
   changes nothing. Confirm the running controller has it before step 2: its Deployment
   carries `UZI_WORKER_NEW_PLACEMENT_NODE_SELECTOR` and/or
   `UZI_WORKER_NEW_PLACEMENT_TOLERATIONS` with the expected values, and its pod has
   restarted onto that spec. A controller still on the old configuration would recreate
   the deleted volumes unstamped. No worker on the global placement rolls.
2. For each worker that is not hibernated (wake a hibernated worker first, or leave it
   for later), one worker at a time. Two workers of the same owner and lane that are each
   other's only usable coverage cannot both be moved at once: each restore waits on the
   other, so neither comes back. A hibernated or cordoned worker gives no coverage, so
   wake an owner's other worker first when it is the only cover.
   1. Cordon the worker and wait until it holds no assigned run and no recovery custody
      hold. Back up anything you need from `/data`.
      - The cordon is the intake fence; idle checks do not replace it, since a run can be
        claimed between two checks and step 2.4 would then kill it. The CLI cordons only
        your own workers: have the owner cordon theirs, or defer the move.
      - Completion alone does not clear an open custody hold, including on task and
        prompt runs. Preserve or recover its output first (verified forge output or a
        usable recovery export); only the run's owner can explicitly discard the hold.
        Do not reach step 2.6 while a hold is open: deleting the volumes destroys the
        local copy without settling the hold, which stays listed until the owner
        discards it.
   2. Confirm that the restore in step 2.7 can be admitted. The paced roll's
      prerequisites must hold for this worker:
      - usable, uncordoned coverage from another worker of the same owner and lane,
        where pacing requires it;
      - capability coverage, where required;
      - a known image and version;
      - no blocking canary in flight.

      If they do not hold, stop here and uncordon the worker; nothing has changed yet.
      Do not weaken pacing to get past it. A manual cordon on the only usable covering
      worker, or on the pool's unpromoted canary, also holds the restore back.
   3. Stop the controller: scale its Deployment to 0 and wait until its pods have
      terminated. Under GitOps, pause self-heal for it first, or the sync restores it.
   4. Scale the worker's Deployment (`uzi-hw-<id>`, where `<id>` is the worker id) to 0
      and confirm no worker pod exists.
   5. Recheck step 2.2; another worker may have been cordoned since. If the
      prerequisites no longer hold, do not delete anything. Instead:
      1. restore the worker Deployment's replicas;
      2. start the controller again and restore self-heal;
      3. uncordon the worker.

      It returns on its old placement with its volumes intact.
   6. Delete all of the worker's volumes (`uzi-hw-<id>-data`, `uzi-hw-<id>-nix`, and
      `uzi-hw-<id>-dind-data` on Docker workers) and confirm they are gone, not
      Terminating.
   7. Start the controller again (restore its replicas and self-heal). On the following
      reconcile passes it creates the volumes stamped, re-renders the worker's
      Deployment with the new placement, and restores its replicas once the existing
      placement guards permit: the controller does not start a worker pod over a
      missing or Terminating volume, and waits until it has observed the recreated
      claims live. The restore goes through the normal paced roll admission (roll evidence
      for the worker, a free roll slot in its pool, no other unpromoted canary), so it
      can wait on that. With a `WaitForFirstConsumer` StorageClass the volumes bind in the
      new zone when the pod is scheduled.
   8. Confirm the worker is online on a new node, then uncordon it.
3. When no unstamped worker remains (hibernated workers included), copy `newPlacement`
   into `workers.nodeSelector` and `workers.tolerations` first, then clear
   `newPlacement`. Helm merges maps into the
   chart default, so an empty `nodeSelector: {}` keeps the default
   `kubernetes.io/arch: amd64`; when the new placement has no node selector, set
   `workers.nodeSelector: null`. Render the chart and confirm the global selector and
   tolerations equal the new placement before clearing it.

Check which workers are stamped. Annotations are not shown by `-L`, so use:

```sh
kubectl get pvc -n <worker namespace> \
  -o 'custom-columns=NAME:.metadata.name,PLACEMENT:.metadata.annotations.uzi\.dev/placement'
```

Caveats:

- Step 2.6 permanently deletes the worker's `/data` (run clones and the recovery store)
  and any Docker state. The controller does not guard a manual delete, so step 2.1 is the
  only safety gate.
- While the controller is stopped, no worker is provisioned, rolled, hibernated or
  woken. Keep that window to minutes.
- Clearing `newPlacement` before updating the global placement sends stamped workers back
  to the old nodes, where their new volumes may not attach. Rolling back to a controller
  version without this feature has the same effect, because it ignores the stamp.
- A paced restore that waits on admission holds its worker at zero replicas, so its
  `WaitForFirstConsumer` claims stay Pending: such a claim binds only once a pod is
  scheduled to consume it. The controller does not report this narrowly evidenced pause as
  stranded (no synthesized `stuck`, no `pvc-bind-timeout` log line) when, among other checks
  (see [ADR-0837](../adr/0837-worker-disk-lifecycle.md) D6), the worker has one Deployment
  held at explicit zero replicas under an open roll reservation for the API's desired
  worker, no pod labelled for the worker exists, no pod mounts the claim, and the claim's
  StorageClass reads as `WaitForFirstConsumer`. Without an open reservation there is no
  exemption: a worker scaled to zero by hand in step 2.4 gets one only once its restore is
  admitted, and a pin change can cancel one while the worker stays at zero. Until the worker
  is admitted again its claims can still be reported stranded after the bind timeout, and
  the report alone does not distinguish that wait from a storage fault. The class read
  needs `workers.storageClassRead.create` (default `true`); without it, a waiting restore's
  claims can be reported stranded after the bind timeout, and that report keeps the restore
  unadmitted at zero replicas, so its claims cannot bind and its roll pool stays held until
  the class read is restored or an operator intervenes. Claim
  ages are never reset: after replicas are restored the original age applies, so a brief
  `stuck` until the volume binds is expected. Waiting alone is not grounds to delete or
  recreate claims repeatedly, bypass pacing, force-roll or remove reservations. Pending
  alone proves neither a storage fault nor healthy storage (#4468).

## Pod shutdown grace

Worker pods render `terminationGracePeriodSeconds: 40`. On a stop, the worker joins its own already-authorized authority settlements and logs one `worker_shutdown_result` line within 35 s of the first signal; the extra 5 s is margin (the result is described in [Configuration](./configuration.md)). The field is part of the pod spec, so upgrading the controller changes the pod spec hash once and every hosted worker rolls once through the existing paced roll ([ADR-1470](../adr/1470-paced-hosted-worker-rolls.md)). If a worker stops on its own and its shutdown is `incomplete` (exit 1), the container restarts in the live pod, and the roll health view may briefly name that terminated container (exit 1) as the blocking one; a pod being deleted by the roll is normally not shown. An `incomplete` result never certifies anything: any unresolved record keeps its protections (a successor still refuses it), while a write already started may still complete after the diagnostic. Hosted end-to-end acceptance is pending.

## Draining and cordoned

Persistent hosted workers roll one canary first in each owner's placement and
capability pool. Eligible uncordoned workers waiting for their turn keep claiming
runs on the old image; custody-held migration drains are a separate exception.
A stuck replacement holds further replacements in that pool; it does
not trigger an automatic rollback. Size and worker type do not divide pools.

When a busy worker is admitted for replacement, the cluster **cordons** (drains)
it. It may finish its own pinned continuations and checkers, but refuses unrelated
new roots, unassigned children and new judge intake. An already-claimed judge
finishes under its existing budget. Actual spec-hash/generation drift
(image pin, template or size) and associated recycle wait **indefinitely for genuine
idle**, including run-bound workers outside pacing and calls with no pacing entry
or a plain drain reason. Any assigned nonterminal run blocks, including queued,
paused and all waits/gates. Idle guards still apply; custody remains separate even
when there are no assigned blockers.

An admitted busy drainer occupies pool concurrency (default one), supplies no
replacement coverage, canary proof or post-promotion proof, and can hold the pool
indefinitely. Healthy peers waiting for admission normally stay uncordoned and claimable,
except for eligible custody-held migration drains; legacy recycle cannot evade
that policy. Separately fenced DinD maintenance remains
independent. A pool with one worker can have an outage during its roll. Waiting
indefinitely can delay capacity turnover and security fixes indefinitely.

A roll pool whose participants still carry incomplete reservations but no canary
(for example after its reservation annotation was reset) recovers on its own when
one participant already has full current-incarnation proof: a fresh registration,
exact version, heartbeat and coverage on its reserved template with one replica,
and it is not cordoned or drained.
The first tick only marks that participant canary and does nothing else in the
pool. Later ticks restore the other participants through normal admission, for
example recreating a paused worker's claims and scaling it back. Removing only one
participant's marker, uncordoning, or deleting a previously registered worker's
Deployment need not repair the pool: the other markers remain, uncordoning alone
supplies no registration proof, and deletion loses the evidence. A deleted
worker usually trips the missing-deployment guard (`missing deployment lacks
first-provision evidence; explicit recovery required`), which blocks adoption for
the whole pool. If it kept a retained claim reservation, the guard is avoided but
the pool still holds with `participant reservation without canary; explicit
recovery required`. Either way that Deployment stays missing until a canary
exists again or explicit recovery.

While no canary exists the pool can stay held:

- no participant has the proof, or the observation is not clean enough to adopt
  (for example a hibernating, unavailable or unplanned worker, a stray annotated
  Deployment, or an uncertain or migration fence): held with `participant
  reservation without canary; explicit recovery required`. This applies even when
  every participant is already proven, so no new canary is admitted beside them,
  and also when a canary of the same owner exists in another capability pool of
  the namespace: that canary touches no Deployment in this pool, so it cannot
  fence an adoption request still outstanding here;
- a smaller-ID participant is neither proven nor fenced (stale evidence, a desired
  generation change, a claim mirror, or a Deployment recreated still carrying its
  marker): held with `earlier participant may hold an unresolved adoption
  request`. It clears when that
  participant regains proof or its Deployment is rescaled, retemplated or loses its
  marker. Deleting that Deployment replaces this hold, usually with the
  missing-deployment guard above.

A pool with exactly two incomplete canary reservations is normally held with
`duplicate canary reservations unresolved; explicit recovery required`. The
controller cancels one of them on its own only when it is provably stale: its
Deployment is at zero replicas with no pod, PVC or claim attributable to that
worker, every attributable ReplicaSet (including terminating ones) has a known
zero replica count, its reservation no longer matches its deployed template and it has
drifted from the target, and it is not custody-held, under maintenance, busy or
hibernating. The other canary must be current: one replica, not stuck, with the
reservation, deployed template and rendered target all matching, and no claim
mirror or malformed reservation, and it must not be custody-held. The rest of the pool and namespace must also be clean (no hibernating,
waking, unavailable or blocked worker, no uncertainty, migration or layout fence,
no unplanned worker, no stray or ambiguous reservation, no same-owner canary
outside the pool). The controller then makes one metadata-only cancellation of the
stale reservation, holds the pool with `duplicate canary cancelled for absent
worker; re-observation required` for that tick, and resumes normal roll planning
on the next. This grants the surviving canary no promotion proof. A conflicting
or unconfirmed write keeps the hold and is reported as an error.

The pool stays held with the unresolved-duplicate reason when any of those
conditions fails: the absent worker is already on the target template, a worker is
waking from hibernation, the surviving canary is absent, terminating, stuck or
otherwise not current, or there are three or more canaries. Two live canaries
cannot use this absent-worker recovery; the existing old-incarnation proof may
still cancel their reservations when both satisfy that proof.
A waking current canary no longer waits on this hold: it settles its own wake
first, and absent-worker recovery is then evaluated again. A live custody-held peer
is still excluded from that recovery.
When the absent worker has drifted, an operator can pause controller
reconciliation, remove the stale `uzi.dev/image-roll` annotation from its data
claim first (if present), and then remove it from the Deployment. Re-observe both
objects and verify the annotations are absent before resuming reconciliation;
otherwise the retained mirror can restore the stale reservation. The worker then
re-enters the roll as a fresh drifted participant. Other held shapes need
case-specific recovery.

Two cautions on that manual procedure. In one observed incident, an operator
removed a stale reservation from a live, custody-held worker whose claims carried
no mirror, and that cleared the hold. That was an incident-specific intervention,
not a general procedure: a stale-looking reservation on a live worker is not enough
evidence for removal. And scaling the controller to zero does not pause it under an
ArgoCD self-healing install, because the sync restores it; pause self-heal first.

Design: [ADR-1470](../adr/1470-paced-hosted-worker-rolls.md).

`workers.drainDeadline` / `UZI_WORKER_DRAIN_DEADLINE` retains its `24h` default and
positive-only parsing, now only for independent **nondrifted** pressure/nix-size
maintenance. That maintenance can interrupt busy runs and delete /data unless
custody-held. Shortening the deadline no longer forces image upgrades; no knob is
added. An unchanged retained zero-replica Deployment can still be restored while
busy under its existing guard.

An operator can set `workers.forceRoll: true` as a **global emergency override**.
It bypasses pacing, holds, incarnation proof and busy deferral for drift, plus busy
deferral for independent maintenance. It may interrupt runs and lose all capacity;
it is neither targeted nor a recovery guarantee. Custody-held data and independent
DinD readiness/identity/pod-absence guards remain authoritative; DinD has no deadline
or ForceRoll bypass. Restore `false` after the emergency.

For a persistent drifted Docker worker held on an old or unknown layout, the controller
may request an `image_roll` migration drain after ordinary admission planning.
This grants no replacement admission, reservation, canary, roll slot or pod-template
patch under custody. Run-bound workers are excluded. A distinct live eligible
uncordoned sibling in the same owner/lane must individually cover the full frozen
capabilities; busy is acceptable, and free run slots are not required. Observed
held drains of any reason in the full poll, including unrenderable workers, and
selected or possibly committed drains block additional migration selection.
A retained drain can delay later ordinary rolls; it stays if its covering sibling
disappears, potentially removing all intake coverage.

Eligible reconciliation retries after registration/restart or an explicit
undrained poll, without a fixed time bound. Registration and poll/write failure
gaps can allow claims. Failed writes retain process-local uncertainty until
evidence resolves it; restart loses it. A timed-out cordon can commit after an
undrained poll, so more than one held worker can physically drain. Review
`blocking_reason` and health for the operator decision. This controller-only
change reuses `image_roll`, adds no schema/protocol/API product or server-side
fence, and is deployment-order independent. See
[operational limits](./hosted-worker-roll-verification.md#migration-drain-policy-and-operational-limits).

A cordoned worker shows a dashed **draining** or **cordoned** pill next to its
status in the Workers list — **draining** while it's still finishing runs,
**cordoned** once it's idle and waiting for release. `uzi worker
list` shows the same thing folded into the STATUS column, e.g. `online
(draining)` or `offline (draining)`.

This is what explains an otherwise confusing moment: a worker that's online
and shows a free run slot, but isn't picking up a run sitting in the queue.
That's expected while it's cordoned — it isn't a bug, and it isn't stuck. It
resumes claiming when the roll-owned drain can safely be released. Independent
maintenance or recovery fences can keep it cordoned. No timer automatically
uncordons it. This automatic lifecycle is separate from an owner's manual
cordon. Operators can follow the
[hosted roll verification runbook](./hosted-worker-roll-verification.md).

### Pause new work with a manual cordon

On the Workers page, choose **Cordon** on your persistent hosted or external
worker, optionally enter a reason, and confirm. Choose **Uncordon** to remove
your manual hold. The CLI offers the same controls:

```sh
uzi worker cordon <id> [-m <reason>]
uzi worker uncordon <id>
```

Both commands accept `--json`. Reasons are limited to 500 Unicode code points
before trimming and sanitization; blank reasons become null. Repeating a cordon
keeps the original actor, time and reason. Run-bound/ephemeral workers cannot be
manually cordoned (HTTP 409:
`manual cordon is only supported for persistent workers`).
These are owner actions; being an admin does not grant control over another
owner's worker.

A manual cordon pauses new intake. Assigned work, including eligible pinned
continuations and checkers, can continue subject to other restrictions. It
does not cancel runs or end held chats, and it creates no new continuation
affinity. New chat continuations may resume elsewhere. Offline status is
independent: an offline worker can still carry a manual hold.

Worker details show the manual actor, time and optional reason alongside
automatic drains and other fences. Health and admin views show this information
for diagnosis and offer no cordon action. A manual wait explanation requires
suitable workers to be present, each manually cordoned, with no claimable
assigned continuation. A suitable uncordoned worker that is busy or
automatically drained prevents that explanation. Manual waits are not
upgrade-only waits.

Your manual hold survives registration, roll, restart, deadlines and ForceRoll.
It ends when you explicitly uncordon or delete the worker. **Uncordon** removes
the manual hold; automatic drain, maintenance, custody and other restrictions
can still prevent new work. An idle hosted worker may roll and return manually
cordoned. A busy worker still waits under the ordinary roll policy. Manually
cordoned workers do not provide replacement coverage, so a multi-worker pool
with no uncordoned provider can remain held.

After migration 00355, older APIs whose ClaimRun SQL projects the previous
worker columns fail claims with SQLSTATE 42846 before selecting a run, including
ordinary runs. Update every serving API; rollback can prolong this claim outage.
Older chat claims can still admit work and ignore manual intent. Do not rely on
cordon enforcement until every serving API is compatible.
Older controllers may count manual workers as coverage; use compatible
controllers for ordinary coverage guarantees. Decisions from an earlier poll
may finish. No worker-image upgrade or feature activation flag is required.
See [CLI manual cordon](./cli.md#manual-worker-cordon) for response fields.

### See which assigned runs block an upgrade

Existing worker `upgrade_detail` and health evidence use API assignments, not the
worker's `reported_runs`. Worker detail shows up to five owner-safe assigned
nonterminal blockers with full run UUID, status, kind and continuation actions,
plus omissions. **Unavailable** evidence differs from **no assigned blockers**;
neither establishes custody clearance. Health retains at most five waiting-run
rows, each with one bounded blocker and omission information. These are read-only
diagnostics, not a new instance alarm. The existing owner wait/drain overlap reaches
danger at 24h; CLI danger exit `8` is unchanged and does not authorize replacement.

For a `pool_wait` blocker, the wait is for a spendable credential in the owner's
Anthropic token pool. The release wording is: "a pooled token becomes spendable, or the owner adds or selects a usable token / runs `uzi run resume-now`".
This action enables continuation; upgrade release still requires the assigned run to become terminal
or be unassigned. See [Run recovery](./run-recovery.md) for custody held separately.

The Workers page's **Ephemeral workers → Docker-capable** preference adds
Docker when auto-provisioning for repositories your admin allows; see
[the triggers, scope and warm-reuse policy](./scheduling.md#auto-provisioning-a-worker-for-an-unmet-capability).

An eligible worker can finish its own pinned plan checker while cordoned,
subject to maintenance fences. Plan checkers have separate capacity; see
[Cross-check slots](./worker-setup.md#cross-check-slots). An ephemeral worker
can check its bound lead on the same pod without provisioning an extra pod
when the lane is eligible and has space. Active children block lease entry,
teardown and reaping; checking the parent preserves its binding, including
legacy run-slot fallback.

## Ephemeral worker lease

When an ephemeral worker finishes its run it is not removed at once. It stays
idle for a **lease** so a follow-up run can reuse the clone, build caches and
tools it already warmed up, instead of waiting for a new worker to provision
and download everything again.

- **What is reused.** The same worker, with its working clone and caches. Nothing
  about the earlier run's result or credentials carries over.
- **Who can take it.** Only a run with the same owner, the same repository and
  the same branch. A run for any other repository, branch or owner never
  claims a leased worker. A leased worker does not count as a free slot for
  those runs.
- **Which runs.** Issue runs, `mr_rework` runs and `ci_fix` runs that continue
  the same branch (a `ci_fix` run's branch is the ref of the failure it fixes). Other kinds (chat, task, job, prompt, judge and self-improve runs), a
  run without a repository, a run on an egress profile, and a worker on the
  isolated research lane never reuse a lease.
- **How long.** 2 hours by default, which is also the maximum: an admin sets the
  `ephemeral_lease` [setting](./admin-settings.md#ephemeral-workers) on **Admin → Workers** to
  anything up to `2h`, with no restart. `0` turns the lease off, so an ephemeral
  worker is removed when its run finishes, as before. Expiry is always the lease
  start plus the current lease, so shortening it releases leased idle workers whose
  new expiry has passed on the next reaper pass, and `0` releases every leased idle
  worker (not ones under a custody hold). An operator can pin it with
  `UZI_EPHEMERAL_LEASE` (chart `workers.ephemeralLease`, unset by default), which
  locks the admin field; a pinned value above 2h or a malformed one refuses to boot
  the api.
- **At the cap.** A leased worker still counts toward your per-user ephemeral
  cap. If a new run needs a slot and you are exactly at the cap, the oldest
  releasable leased worker (one that is not busy and holds no custody hold) is
  evicted first. An owner over the cap is refused instead.
- **What ends it early.** A cordon, a roll to a new worker image, a restart of
  the worker, or the owner deleting it. A cordoned or restarted worker never
  keeps a lease. When the lease runs out the worker is removed by the normal
  cleanup.

`uzi worker list` shows a leased worker as `online (ephemeral) (leased, 1h12m
left)`, with the time remaining. `uzi worker list --json` (and the admin
fleet list) carries `ephemeral_lease_expires_at`, present only while the lease
is live. The lease branch is not shown.

## My Codex run says "no Codex-capable worker is online"

A hosted worker only claims a Codex run once it can actually run one, so an
unmet precondition leaves the run queued rather than claimed and then failing
partway through. This applies to a full Codex run and to Codex judge/review
advice alike. Four things can hold a worker back:

- The fleet does not have the opt-in uid-split profile Codex needs turned on.
  Ask your admin to enable it (`UZI_WORKER_UID_SPLIT`).
- The fleet opted into Landlock (command sandbox `required`) and a node's
  kernel lacks it. Either move the fleet onto Landlock-capable nodes, or set
  the command sandbox back to its default `off`, or to `best-effort`
  (`UZI_CODEX_COMMAND_SANDBOX`).
- The fleet opted into Landlock (`required` or `best-effort`) and the Landlock
  probe fails outright: it could not run, or the kernel returned an unexpected
  result. This is distinct from a clean "unavailable" and is fatal in both
  modes: check the node's kernel/Landlock support and that the command-sandbox
  binary is present on the worker image, or set the mode back to `off`.
- The worker's Codex installer receipt is not intact (the Codex runtime is
  missing or corrupt on the image). Re-provision or rebuild the hosted worker
  so the runtime is reinstalled; an operator knob does not fix this.

The [operator knobs](./configuration.md#controller) that control the first two
are `UZI_WORKER_UID_SPLIT` and `UZI_CODEX_COMMAND_SANDBOX`.

A related knob does not hold a worker back: the controller also forwards `UZI_CODEX_COMMAND_CACHE_RUN_BYTES` (chart value `workers.codex.commandCacheRunBytes`) to the worker container, only when it is set. It is the per-run budget past which a running Codex run's command cache is rotated to a fresh generation (default 4 GiB, `0` disables; best-effort, no hard size bound). Setting or changing it changes the pod spec and rolls the fleet once. The controller likewise forwards `UZI_RUN_CACHE_CAP_MAX_BYTES` / `UZI_RUN_CACHE_CAP_FRACTION` (chart values `workers.runCacheCapMaxBytes` / `workers.runCacheCapFraction`) only when set, and setting or changing either rolls the fleet once. See [Configuration](./configuration.md#controller).

## My Codex run says "no worker supporting custom Codex models is online"

This is a narrower version of the message above, and only shows up when the
run's effective worker or planning root uses a [custom Codex
ID](./worker-model.md#custom-codex-model). A curated Codex model
(`gpt-6-astra`, `gpt-5.6-sol`, `gpt-6-sol`, `gpt-6.1-sol`, `gpt-6.2-sol`, `gpt-6.2-astra`, `gpt-6.3-astra`) does not need
the custom-model capability; a custom root model additionally
needs a worker advertising `codex_custom_model_v1`, which only ships with a
newer worker image.

- Ask your admin to upgrade or roll the hosted worker fleet to an image that
  advertises `codex_custom_model_v1`. An old worker never claims the run and
  never silently substitutes `gpt-6-astra`; it stays queued instead.
- Or switch to one of the curated Codex models in [Settings →
  Models](./worker-model.md#harness-and-worker-models) if you don't need
  the custom ID right now.

A resumed run can stay tied to its previous worker until the configured
affinity ceiling (two hours by default), even if another capable worker
comes online. This preserves unpublished work on the previous worker's
volume before a cold move is allowed. A Codex run that has been claimed is
stricter: no other worker, including a new ephemeral one, takes it at the
ceiling. With valid claimant provenance, wait for the recorded worker or follow
the health reason's restart advice. Runs claimed before this deployment have no
recorded claimant (no backfill): waiting cannot enable a fresh claim, even by
their last worker. An existing flight may continue through readoption under the
existing fences; otherwise cancel with `uzi run cancel <id>`. Cancellation does
not itself release custody (see
[Codex credentials](./codex-credentials.md#a-codex-run-held-for-its-last-worker)).

## My run says "no worker supporting separate planning settings is online"

A Claude or Codex run that uses a [planning model or planning effort](./worker-model.md#planning-model-and-effort)
needs a worker advertising `claude_phase_models_v1` or `codex_phase_models_v1`,
respectively. An effective custom Codex planning model requires both
`codex_phase_models_v1` and `codex_custom_model_v1`; curated planning models
and effort-only settings do not add the custom-model requirement. A curated
frozen run model wins in both phases and suppresses a saved custom planning model.
Deploy the API before the workers. An incapable worker leaves the run queued.
For an otherwise eligible run with curated roots, missing phase support reads
**no worker supporting separate planning settings is online**. A custom effective
root can instead show the custom-model reason above when no worker supports both
custom models and the required separate-planning capability.

- Ask your admin to upgrade or roll the hosted worker fleet to an image that
  advertises the phase capability for the run's harness (and the custom-model
  capability when needed). Ephemeral and hosted placement provisions
  a current worker for such a run on its own once hosting can supply one.
- Or clear the planning model and planning effort for the run's harness in
  [Settings → Models](./worker-model.md#planning-model-and-effort) if you
  don't need them right now. A run that already queued uses the settings
  resolved when a worker claims it, so the change reaches it at its next claim.

A run that was just requeued because its worker lacked the capability may stay
tied to that worker for a short affinity window before another can take it. A
placement that over-approximates which runs need the capability can, in rare
cases, leave a run pinned to a worker that cannot claim it; cancel and restart
it if the health reason does not clear after you roll the fleet.

## Disk self-heal

A hosted worker also reports its disk usage now — the same CPU/memory gauges
on the **Workers** page and the Overview's Capacity rail gain a Disk bar per volume (`/nix`, `/data`); see [Resource stats and
sizing](./worker-setup.md#resource-stats-and-sizing).

Automatic recycle handles these cases:

- **A tools cache smaller than the current size** (provisioned before a size
  bump, like the one above) gets reconciled to the current size automatically:
  only the `/nix` cache PVC is recycled, and the `/data` PVC is preserved.
  On Docker workers, this recycle keeps the DinD data volume (images, named
  volumes and build cache survive) and, on a worker already on the #3153
  layout, `/data/runner` (a subPath of the `/data` PVC); running DinD
  containers stop with the pod.
- **Sustained disk pressure** (at or above 90% used across fresh heartbeats)
  on a plain hosted worker still drains and recycles **both** `/nix` and
  `/data`: the tools cache re-downloads and the workspace is permanently lost
  (policy revisit #3710). On an eligible non-ephemeral, non-custody
  Docker-capable worker, explicit `nix` in the latest pressure-volume list
  permits **Nix-only** recycle, subject to the toggle and cooldown. Docker `/data`
  is preserved regardless of custody or runner layout, including under
  ForceRoll or an elapsed deadline. Data-only, data+DinD, DinD-only and
  nil/empty/unknown or stale flags without `nix` select no legacy pressure recycle.
  The controller logs `disk-recycle-skipped-docker-data worker=<id>` before
  admission, DinD handling or cooldown for enabled, non-ephemeral,
  non-custody Docker workers with disk pressure but no `nix` cause.

**Deploy the fixed controller to protect Docker data (#3852).** An old
controller can still delete it; upgrading the API or worker alone does not
establish this protection. Deferral neither requests nor clears a drain.
Existing `pressure_recycle` drains, including old-controller drains and
mixed Nix/data Nix-recycle drains, remain while pressure persists. Controller
release requires pressure to clear; server uncordon also requires the
pressure streak to drop. A data-full worker stays excluded from roll coverage
and roll-hold release while pressure remains.

A **persistent Docker-capable worker** also has a separate DinD-only
pressure recycle. It preserves the `/nix` and `/data` PVCs, worker UUID,
and join Secret, but **loses all DinD state, including named Docker volumes,**
when the Deployment is replaced; the shared run directory
`/data/runner` is on the `/data` PVC and is kept.
Deliverables belong in git, published checkpoints, or captured work.
**This destructive behavior defaults on for existing installs on upgrade.**

DinD maintenance waits for every run to finish (`completed`, `failed`, or
`cancelled`); parked, paused, approval, input, and follow-up waits block
cleanup. A pending drain refuses unrelated new run, chat and cross-check
work while letting this worker's own parked runs and pinned plan checkers
finish; maintenance fencing still closes claims. It then fences claims and
requires fresh custody clearance and zero local activity before gated
anonymous-volume pruning or stop. No timer, forced park, or force-roll
override bypasses this DinD gate. There are two pressure-only exceptions. The
first is a separate anonymous-volume prune (#3891): after two fresh samples at or above
85% of bytes or inodes it runs `docker volume prune -f` on a busy or custody-held
persistent Docker worker without closing claims or waiting for idle, terminal
runs or custody. It is not recycle, touches no PVC, and is enabled by the same
default-on flag, so already-enabled workers get it once the fixed worker deploys;
`workers.diskRecycleEnabled: false` opts out of it, but also of PVC recycle,
the cache prune and the builder-cache leg below, and rolls non-ephemeral Docker
worker pods. See
[Pressure-only anonymous-volume prune](./worker-docker.md#pressure-only-anonymous-volume-prune).
A second, separate pressure-only leg (#4291) runs
`docker builder prune -f --filter type=regular --filter until=24h --max-used-space 4GiB`
on busy or custody-held persistent Docker workers under the same pressure rule,
again without closing claims or consulting idle, terminal runs or custody. It
needs the master flag and its own default-on chart value
`workers.dindBuilderPruneEnabled: true` (a strict boolean); `false` opts out of
this leg only. Adding the env rolls every Docker worker pod once after the
controller upgrade, through the normal drift roll that waits for idle unless the
global `workers.forceRoll` is set. Below 4 GiB of total cache it frees nothing,
and records shared with a local image are never pruned. See
[Pressure-only builder-cache prune](./worker-docker.md#pressure-only-builder-cache-prune).
Legacy recycle (plain nix/data; Docker Nix-only) associated with
spec-hash/generation drift also waits indefinitely for idle. Only independent
nondrifted pressure/nix-size maintenance retains the compatible deadline; global
ForceRoll can bypass its busy deferral, while custody-held data remains protected.
Independent Nix pressure can therefore still deadline-interrupt a busy Docker
pod; changing that policy is an unresolved owner question outside #3852.

If eligible Nix and DinD pressure coincide, Nix-only recycle goes first; the
pending DinD intent resumes on a later tick before another legacy recycle.
Docker data-only pressure yields to DinD: requested data+DinD maintenance
advances without waiting for a forbidden data recycle.
The legacy cooldown does not delay DinD cleanup, whose cooldown reads its
own PVC's creation time. Older workers are report-only; ephemeral Docker
workers report metering/admin pending state but use terminal teardown
instead of prune/recycle. See
[Docker inside a worker](./worker-docker.md#dind-scratch-and-pressure-recycle).

These are cluster-driven; there is no self-heal button. An admin can set
`UZI_WORKER_DISK_RECYCLE_ENABLED=false` to opt out before DinD stop;
requested/ready maintenance cancels with `recycle_disabled`, while an operation
already stopping finishes safely. The default remains enabled for Nix recycle
and DinD maintenance/pruning; flipping the rendered prune flag rolls
non-ephemeral Docker worker pods. Upgrade the chart's Docker
controller Role with the controller: replacement readiness requires
`apps/replicasets` `list` in the Docker namespace only, with no Secret
read permission. An observation limit or list failure leaves maintenance
pending/fenced rather than granting cleanup; see
[ADR-1759](../adr/1759-dind-data-metering-and-prune.md#d9--fresh-bounded-observation-and-replacement-readiness).

Plain hosted nix/data recycle remains the **last resort**. A full Docker
`/data` PVC instead leaves capacity degraded until existing run park-and-trim
or supported manual settled-tree cleanup frees space. See
[Worker disk safety](./worker-setup.md#worker-disk-safety-prd-1809) for cache
bounds, periodic reclaim, admission stop and the bounded `data_volume_full`
park, and [Run recovery](./run-recovery.md) for supported inspect/discard
procedures; pressure does not authorize deleting protected sources.
[PRD #3431](../prds/3431-pod-epoch-reclaim.md) M1b attempt deletion is
implemented behind an off-by-default startup opt-in, so production deletes no
attempts unless an operator selects one canary worker, and #3329's genuine-idle reclaim roll is deferred. One exception is requested by default but still runs only on an eligible pass with an attested runtime declaration (the chart's default empty runtime declaration supplies no attestation, so with chart defaults it deletes nothing): the
runner TMPDIR scratch reclaim (#4043, see
[startup disable and observation](./run-recovery.md#runner-tmpdir-scratch-reclaim-startup-disable-and-observation)).
The bound `.retire-*` parent phase (#4263, see
[Disk-full residual](./worker-docker.md#disk-full-residual-on-the-data-volume)) deletes no
bound parent on a uid-split pod: nothing writes `settled`, so every bound parent is kept. This policy adds
no reclaim authority.

### Docker workers: run directory on the data volume

On a Docker-capable worker `/data/runner` is a subPath of the `/data` PVC, so
replacing the pod keeps the run clones (a reschedule to another node also
depends on the data StorageClass supporting reattach, which has not been
verified); manual deletion of the data PVC or ephemeral-worker teardown
still deletes them. Automatic Docker pressure recycle preserves that PVC
with the fixed controller. This guarantee covers the migrated layout only: on a
pod still on the old layout, `/data/runner` is a pod-lifetime `emptyDir`, so
any pod replacement, including an eligible explicit Nix-volume recycle, deletes
its checkouts even though the data PVC is kept. A rootless dind
container cannot write into worker-created run checkouts through bind
mounts by default; that predates this layout in both uid modes. In single-uid
mode it also lost writes at the `/data/runner` and `TMPDIR` roots (owner
decision 2026-10-21: accepted as a documented regression; code analysis only,
no real rootless container run; see
[Docker inside a worker](./worker-docker.md#run-directory-on-the-data-volume)).
**Run Docker workers in uid-split mode** for a different reason:
it closes the single-uid subPath re-resolution residual. Upgrade order, the
custody migration guard (surfaced as the fleet health warning
`Worker roll held at <image>: layout_migration_custody`), rollback and the disk-full
residual are in [Docker inside a
worker](./worker-docker.md#run-directory-on-the-data-volume) and
[ADR-3153](../adr/3153-runner-shared-pvc-subpath.md).

The hold still refuses replacement under ForceRoll, recycle and maintenance,
including old/unknown layouts. A persistent held worker can nevertheless receive
the migration drain described under [Draining and cordoned](#draining-and-cordoned).
Idle terminal holds need an operator custody decision; the #3031 automatic path
is not added here, and nothing automatically discards held work. Chat continue
drops a draining-worker pin and may cold-resume. Once custody clears, ordinary
release predicates may reopen claims, allowing fresh work before a later re-drain.
Worker-pin rollback retains custody refusal, then ordinary release rules apply. Independent
DinD/pressure/maintenance guards stay in force. Eviction, node drain and manual
pod deletion remain outside controller protection. Unknown-target multiple-drain
diagnostics are display-only, keep desired image/version empty and grant no
mutation authority; the existing rolling fallback may stamp the first
`upgrading_since`.

## Message outbox

A hosted worker gets the same [message outbox](./worker-setup.md#message-outbox) as
any worker: an api outage of any length no longer costs a run its message feed,
since the worker spills to a durable on-disk outbox after a sustained outage and
replays it in order once the api is back — as long as the retained data stays
within the outbox's configured quotas (`WORKER_OUTBOX_RUN_MAX_BYTES`,
`WORKER_OUTBOX_MAX_BYTES`, `WORKER_OUTBOX_SPILL_BUFFER_BYTES`); beyond them, some
message frames are dropped and replayed as contiguous per-seq gap markers rather
than the original messages. One caveat is worth restating here rather
than at length, and which profile the worker runs decides it. On the default
single-uid profile a hosted worker runs the `#58` posture, so the model process
shares the worker's uid and could read, forge, truncate, or delete its own outbox —
there the outbox protects against the outage, not against a hostile model. On the
opt-in uid-split Codex profile the model runs under a distinct uid while the outbox
tree stays worker-owned and `0700`-private, so a hostile model can no longer read or
tamper with it (see ["no Codex-capable worker is online"](#my-codex-run-says-no-codex-capable-worker-is-online)
for that profile). See [worker-setup.md](./worker-setup.md#message-outbox) for the
full caveat and the tunable quotas.

## Surviving an api restart mid-run

For Codex subscription flights that negotiated operation admission, an API
outage blocks the next supported new model dispatch, even without a known
cooldown. Already dispatched turns and preservation continue under existing
controls, budgets and deadlines; the restoration semantics below still apply.
See [operation-admission upgrades](installation.md#codex-account-admission-upgrades).

The message outbox above is about the run's message feed surviving an
outage; this is about the run's own status. A hosted worker reports, on
every heartbeat, which run-lane attempts it's actually executing and in
which phase — running, or waiting at a plan-approval or a clarifying-question
gate. Once the api is back up (after a boot grace during which it holds off
declaring workers stale, so a worker that only lost the api and not its own
health isn't wrongly re-queued), it uses that report to restore a run the
outage flipped to `queued` back to its exact phase within one heartbeat,
without spending the run's re-queue budget or opening a new custody hold. A
run genuinely re-queued during the outage has that charge refunded once it's
back. See [configuration.md](./configuration.md#server-api) for
`SWEEPER_BOOT_GRACE` and the related knobs.

The same write-ahead protection covers a run's actual outcome, not just its
status. If a run-lane attempt (an issue run, a judge, or a review — chat is
excluded) finishes `completed` or `failed` while the api can't be reached,
the worker journals that outcome to disk before it ever tries to send it,
in the same durable tree the message outbox above uses. Once the api is
back, the journal replays after the run's own messages have caught up, so
a run that finished during the outage still lands its MR and its final
state exactly once — never redone, even if a duplicate claim attempt races
it. If the worker container itself restarts mid-outage, it resolves every
journaled outcome before claiming anything new, so the outcome still lands
even though the process that produced it is gone. If the api permanently
refuses a journaled outcome, it's never silently dropped: the run shows it
as a held outcome, and only you can clear it, by cancelling the run and
confirming you want to discard what's held. See
[worker-setup.md](./worker-setup.md#message-outbox) for the outbox
mechanics and the same-uid caveat, which applies to a journaled outcome
exactly as it does to the message feed.

A restart in the narrower window before that journal exists is also covered, once in the initial recovery episode (issue #1742). Right after the agent's final result, and before the worker starts finalizing (fetching the branch back, pushing, opening the MR), the worker writes a small authenticated finalize-pending record; it is not an outcome. If the worker container restarts while finalizing, it reports that record on register, and the api re-queues the run once even when that episode's re-queue budget is already spent, provided `RUN_MAX_REQUEUES > 0` and the lifetime finalize-resume marker is unused. Owner-started worker-death recovery episodes get no extra allowance. The run resumes through the ordinary claim path and completes only through the normal completion path at a later claim generation (the next claim, or the one after it when that claim first captures retained work and parks) (the claim-generation fences, plus the completion permit where the run is interlocked). A crash before that record is durable, or a slow restart without timely attested proof, uses ordinary disposition: requeue under the episode cap; at exhaustion, hold for the owner when recorded recovery evidence or uncertainty exists, otherwise fail `worker_lost` (not proof that no unrecorded worker work survives). The extra resume is once per run, never renewed by owner Resume, and off at `RUN_MAX_REQUEUES=0`, and `uzi run recovery` reports a source it could not archive as retained `source_only` custody rather than offering an export. See [ADR-1742](../adr/1742-finalize-resume-allowance.md).

### run_not_owned: an outcome this reporting worker cannot replay

If the api answers a worker's report for a run with `run_not_owned` (the run is attributed to another worker or to none, or no longer exists), this reporting worker cannot replay that outcome at its recorded claim generation; another worker may own the run. It keeps the journal, marks it **blocked** with reason `run_not_owned`, and stops sending it; it never deletes or retries it, and the block survives a restart. Only that exact structured answer does this: any other 404 keeps the ordinary retry. The worker logs once: `outbox: terminal journal blocked...` with the run id, claim generation and `terminal-<G>.json`.

The blocked journal no longer pauses claims or appears in the worker's active snapshot lease, since the api cannot lease a run it does not attribute to that worker. Its local files are still protected. It shows as `outbox_blocked` (the reason) and `outbox_blocked_run_id` on the worker: in the TUI worker detail, `uzi worker list --json` and the admin workers JSON; the table cell shows only `blocked`. It does not appear on the run page.

This is an **operator-assisted interim path**. Hosted-worker owners normally have no pod or volume access and should contact their operator; self-hosted owners with volume access are their own operator. A server-mediated owner discard is planned follow-up work. Every step below is a gate: stop on any mismatch or missing evidence.

1. **Quiescence.** Stop the worker (scale the workload to 0, or stop the container). Verify with the platform's process listing that no worker process and no process using the run's checkout remains (pod gone, or `fuser`/`lsof` from a debug pod mounting the volume shows nothing). Confirm with `uzi run get <run>` that the run is not attributed to this worker, and that it is absent from the worker's last active snapshot. If the operator's token cannot read the run (404 or permission error), that is not evidence: get the attribution from the run's owner (their `uzi run get <run>`) or an admin-scoped read. Never operate on a running worker.
2. **Exact attribution.** Open `outbox/<run>/terminal-<G>.json` (plaintext JSON with a MAC). Require `run_id` equal to the reported `outbox_blocked_run_id` and to the directory name, `claim_generation` equal to `G` from the filename, `blocked` true and `blocked_reason` `run_not_owned`. Unreadable or mismatched: stop.
3. **Siblings.** List `outbox/<run>/` (`finalize-<G>.json`, other generations), the run's clone and recovery-store directories, and the database holds via `uzi run recovery <run>` (or have the owner or an admin list them). Leave them all in place; never delete a finalize record or recovery data.
4. **Evidence, or an informed decision.** Copy the journal off the volume and capture commits from the stopped checkout with `git bundle create <run>.bundle --all`. Preserve uncommitted work as follows:
   - Require **GNU tar** for the command below (`tar --version` must identify GNU tar; use an already installed `gtar` where that is its name). Do not substitute a newline-delimited file list.
   - Save `git status --porcelain=v1 -z --untracked-files=all` as a binary status record outside the checkout. Parse its NUL-delimited records with a byte-oriented parser: each record starts with two status bytes and one space, followed by the literal path. A rename or copy has a second NUL-delimited path (the original path); preserve both names and the status in a separate metadata record. Do not feed the status record directly to tar, split paths on whitespace/newlines, use shell command substitution for them, or interpret them as shell commands.
   - Capture every dirty tracked path regardless of directory name, including under `dist/`, `target/` and `node_modules/`. Record deletions and renames in the metadata record. Produce a separate binary `existing-paths.nul` containing only existing paths to archive, one literal repository-relative path followed by NUL; missing/deleted paths belong only in metadata. Preserve symlinks as links, including dangling links. Reject absolute paths or paths outside the stopped checkout.
   - Include every untracked path unless it is a build or dependency artifact verified to hold no unique work: wholly regenerable from committed inputs (for example a committed lockfile or build definition), with no hand-edited or downloaded-only content. If that cannot be shown, include it. Record each exclusion and its reason separately.
   - From the stopped checkout, use `tar --create --file <run>-uncommitted.tar --null --verbatim-files-from --files-from existing-paths.nul`. Both file-list options precede `--files-from`, so spaces, newlines and leading hyphens are literal filename bytes, never tar options. Quote the archive/list arguments if their paths require it. Keep the binary status record, deletion/rename metadata, exclusion record and a path-safe checksum manifest alongside the archive; process manifest paths as literal arguments, never space-joined shell text.
   - Verify before deleting anything: `git bundle verify`, then a clone from the bundle into a fresh directory succeeds with the expected refs and tips; extract the tar into a fresh directory and compare each path from `existing-paths.nul` with the stopped checkout, including file contents and symlink targets. Check the separate deletion/rename metadata too. Any missing or differing path stops the procedure. A matching checksum manifest can verify regular-file contents, but `tar -tf` alone is not enough. The copied journal must parse with matching `run_id` and `claim_generation`.

   Alternatively, the run's owner records an explicit informed decision to discard, naming what is lost: the outcome body's status, branch and MR fields, unbundled commits, and every listed uncommitted path. Without verified evidence or that decision, stop.
5. **Delete and restart.** Delete only `terminal-<G>.json`, restart the worker, and confirm `outbox_blocked_run_id` no longer names the run.

Deleting the journal releases only its own local physical protection. It does not release database custody or recovery holds: those release only through a server-side disposition, such as settlement on publication or archive evidence, the worker's release and settle endpoints, or the owner's `uzi run discard` / **Discard held work** (see [run-recovery.md](./run-recovery.md)). The worker's other local retention is unaffected. Design rationale: [ADR-1393](../adr/1393-worker-outbox-outcomes.md).

## How this differs from running your own worker

A worker you run yourself is a container on hardware you control: you copy a
join token, start it, and keep it running. A hosted worker is the same
protocol against a container the cluster manages for you — provisioning and
deleting from the UI stand in for starting and stopping it yourself. Both
kinds work identically once online: same claim/run behavior, same resource
gauges, same [concurrency](./worker-setup.md#concurrent-runs) rules.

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
