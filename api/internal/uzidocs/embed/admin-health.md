---
title: Admin health
order: 55
audience: operator
---

# Admin health

Admin health ([PRD #1484](../prds/done/1484-admin-health-tab.md)) is an admin-only
diagnostic of what uzi itself can tell about its own ability to run
work: worker rolls and capacity, the queue, the controller's own liveness,
background loops, the database, integrations, and a handful of housekeeping
signals. It exists because, before this, an admin had no instance-level way to
see that the whole fleet was stuck — only each affected user's own worker page
showed anything, and nothing pushed a notice to anyone.

It surfaces six ways:

- **Admin → Health**, the last tab in the admin strip, laid
  out triage first ([PRD #1648](../prds/done/1648-admin-health-triage-first.md)),
  always in the same order:
  - a header line with "Checked N s ago" and a **Copy diagnostics** button;
  - when anything needs attention, an attention card: the verdict, a count
    per severity, and every danger, unknown and warn check fully expanded,
    worst first, each with its summary, what to do, evidence, a copyable
    command and its docs link (a `fleet.*` check also links down to the
    fleet). When nothing needs attention, one quiet "All systems normal" line
    instead;
  - **All checks**: "P of T passing" (not-applicable checks are counted
    separately, never as passing) and one row per group, collapsed by
    default, showing a chip per check; a check that needs attention links up
    to its item, and expanding a group lists each check's own summary;
  - **Fleet, all users**: a cross-user table (owner, worker, status, version,
    upgrade, blocking reason, last seen). It is read-only except for the
    worker [hibernation](./hosted-workers.md#hibernation) controls: a
    Hibernate button on an idle persistent hosted worker, a Wake button on a
    hibernating, hibernated or waking one, a status chip for each of those
    states, and the last wake failure. A refused hibernate shows its reason.

  The sidebar Admin nav item and the tab itself carry a count pill when
  anything needs attention, red when any check is danger and amber
  otherwise; its accessible label names each severity ("3 health checks need
  attention: 2 danger, 1 warning").
- **Overview**, for an admin: a health chip in the page header opens a popover.
  When every check passes it lists them by area; otherwise it shows every
  attention item with its evidence and docs link, plus a disclosure for passing
  checks. The popover has an Open health link. The Overview makes no admin-health
  request for a non-admin.
- **An app-wide Danger banner**, admins only, shown while `blocking` is
  `true`. It carries the instance-blocker verdict, the first instance danger
  check's own summary, an Open health link, and **Snooze 1 h** — per admin, per danger
  episode. The snooze button appears only while an episode is open; a new
  episode (a fresh incident, not a continuation of the same one) shows the
  banner again even if the prior one was snoozed.
- **An app-wide attention banner**, admins only, for explicitly opted-in
  owner-scoped warnings; see [Attention banner](#attention-banner). It is
  separate from the Danger banner and has a per-check **Dismiss** control.
- **`uzi admin health`** (below), plus roll-health columns (`VERSION`,
  `UPGRADE`, `BLOCKING`) on `uzi admin workers`, which previously showed no
  upgrade information at all for another user's worker.
- **One notice per admin per Danger episode**, as a Slack DM for a linked
  admin, selects checks with server-supplied `scope: instance` and severity
  `danger`. The current instance checks are `db`, `db.size`, `controller.report`,
  `loops`, `fleet.roll`, `fleet.hibernation_wake`, `fleet.hibernation_cleanup`, `fleet.hibernation`, `fleet.hibernation_retirement`, `maintenance.active`,
  `agentsource.update` and `pricing.codex`; the rest are `owner`. `fleet.roll` remains instance infrastructure even when the hosted
  workers belong to a single owner. Instance scope alone does not send a DM: `fleet.hibernation`,
  `fleet.hibernation_wake` and `fleet.hibernation_retirement` never reach `danger`,
  so they raise no notice.

  Episodes follow `blocking`: the opening evaluation sends nothing, and the
  next still-blocking evaluation claims one notice per admin. Another instance
  failure in the same episode does not send a fresh notice. When `blocking`
  becomes `false`, the evaluator closes the episode and rearms notices, even
  if owner danger remains. Owner-only danger neither opens nor holds an
  episode, sends an admin DM, nor raises the banner. A one-tick instance danger
  blip notifies nobody. Notices use the same "Enable run-health detection"
  (`health_enabled`) setting as the run-health detector.

  Health, Overview, counts, attention pips, history and CLI status retain the
  full registry. Owner run-health DMs, including a `waiting_worker` capability
  reason, keep their existing routing. This replaces #2271's overall-episode
  timing ([#2293](https://github.com/vtmocanu/uzi/issues/2293)).

A non-admin gets none of the above. Instead, Overview shows a single platform
line — "Your hosted workers cannot start right now… This is a platform
problem, not your run" — when the viewer has a queued run, owns at least one
hosted worker, and every hosted worker they own reads `upgrade_failed`. It is
built entirely from the viewer's own runs and workers (the same data their
Workers page already shows them), so it needs no new endpoint and names no
other user.

## Attention banner

The optional per-check boolean `attention_banner` is presentation metadata,
omitted when false. The web banner selects checks with
`attention_banner === true`, `scope: owner` and `severity: warn`, in server
order. Currently `recovery.storage` is the sole producer. This does not change
scope, severity, overall status, counts, `blocking`, episodes or Slack notices.

One warning surface renders after the Danger banner, with `role="status"`,
`aria-live="polite"` and accessible name "Admin health attention". Titles and
summaries render as React text, with **Open health** and a **Dismiss** control
per check. The admin-only component is keyed by `user.id` and reads the shared
`HealthStatusProvider`: one poll every 10 seconds while the tab is visible.

Dismissal is local React state keyed by check ID. It survives Warn updates,
counts, summaries, flag changes, changes to other checks or episodes, navigation,
missing checks or flags, loading and failed polls; the provider retains the
last-good document. A dismissal clears only when a successful document explicitly
reports that check as `ok`, `unknown`, `danger` or `na`, even without the flag.
Remount, reload or a change of admin identity resets local dismissals. There is
no browser storage, timer, write request, snooze or episode coupling. The Danger
banner's per-admin, per-episode **Snooze 1 h** is unchanged.

## The boundary: no Kubernetes access, ever

**In-app health never reads the Kubernetes API.** The api process holds no
kube credential at all — that is enforced, not just documented (see
[ADR-1484](../adr/1484-in-app-health-boundary.md)) — so every Kubernetes-derived
fact this page shows arrives secondhand, over the existing controller report
(`POST /api/controller/status`) that `uzi-controller` already sends. This
feature adds no new field to that report and no new RBAC anywhere.

The direct consequence: **pod-level state of the api, web, database, and
controller pods themselves is out of scope.** If the api is down, this page is
down with it — that failure belongs to cluster monitoring and to the public,
unauthenticated `GET /api/health` probe, not to an admin-only in-app page. A
future `/metrics` endpoint with an opt-in `ServiceMonitor`/`PrometheusRule` is
the right home for that, as its own PRD.

## Severity

Every check reports one of five severities: `ok`, `warn`, `danger`, `unknown`,
or `na`.

- A **stale or missing liveness signal is `unknown`, never `ok`.** A health
  page that reads green while it is actually blind is worse than one that
  says it cannot tell. `forge.sync` measures completed attempt outcomes,
  not the freshness of a prior success, and `issue_tracker.sync` does the same for repos linked to an issue tracker; see [Forge issue-sync failures](#forge-issue-sync-failures)
  and [Issue tracker sync failures](#issue-tracker-sync-failures).
- A check that **cannot apply on this deployment** (no hosted workers, Slack
  not configured) is `na`. It stays in the checks list — it never disappears
  and never silently counts as passing.
- The **overall status** is the worst of `danger`, then `warn`; `unknown`
  ranks as `warn` for that rollup, and `na` never contributes (an all-`na`,
  all-`ok` deployment — compose, with no hosted workers and no Slack — reads
  overall `ok`). Each check carries `scope: instance` or `scope: owner`.
  The server emits `blocking` on every document, `true` exactly when an
  instance check is `danger`. Episodes, admin notices, Danger banner and snooze
  follow this separate field, not overall status.
- Owner-only danger reads **"N checks need attention; no instance-wide blocker
  detected"** ("1 check needs attention" for one). Warn/unknown use neutral
  attention copy. With instance danger, the blocking headline count and cause
  use instance-danger checks; owner evidence remains in the attention list.
- **`fleet.roll` does not alarm for an orderly roll in progress.** It reports
  stuck pods (`CrashLoopBackOff`, `ImagePullBackOff`, `ErrImagePull`,
  `CreateContainerConfigError`, `CreateContainerError`, `InvalidImageName`).
  Confirmed CPU/memory scheduling blockers remain fresh `stuck` roll signals,
  but worker views distinguish them as **waiting for capacity** instead of a
  failed upgrade. First provisioning also has its own progress/failure labels.
  Both capacity and provisioning failures retain attention and the same
  some-stuck warning/all-stuck danger escalation, including during paced rolls.
  Capacity diagnosis stays visible beyond the upgrading progress window;
  stale controller reports follow the existing unknown/freshness rules.
  Mixed fleets retain storage and other failure evidence beside capacity causes.
  Wait for capacity, choose a smaller worker, or ask an operator to add capacity;
  the capacity label does not prove that Pending storage is healthy.
  `fleet.capacity` separately reports overdue confirmed upgrade waits at
  24 hours, as described [below](#workers).

Every `summary`, `action`, and `command` string the endpoint returns is
composed server-side from a fixed template per check id, plus numbers, closed
enums, and identifiers an admin may already see (owner names, worker names,
repo paths). No free text from Kubernetes, a forge, a run, or a worker is ever
interpolated as-is.

## Mixed-version web and api

The web honors a present `blocking: true` or `blocking: false` exactly, using
server scope for the blocker count and cause; it has no client-side ID map.
If `blocking` is absent on an older api response, it conservatively uses the
legacy `status`, `counts.danger` and first danger check, including the snooze
expiry timer. This accepted fallback supersedes the originally deferred
mixed-version fallback in #2293. It can show a legacy owner-only banner.
Upgrade the api before the web, and roll back the web before the api, to avoid
those false positives; that order is preferred, not required to prevent a
suppressed banner.

## The checks

Thresholds below are named constants in code
(`api/internal/healthsvc/thresholds.go`), not admin-configurable settings,
except `forge.sync` and `issue_tracker.sync`, whose windows follow the effective forge poll interval.

### Workers

| Check | What it means | `warn` | `danger` | `unknown` / `na` |
|---|---|---|---|---|
| `fleet.roll` | Whether hosted worker pods are rolling cleanly to their target image tag, from the controller's per-pod roll signal | some hosted workers are stuck | every hosted worker is stuck | `unknown` when the newest roll signal is older than the controller-signal freshness window *and* `controller.report` is not `ok` (a genuinely silent controller, not just an idle fleet); `na` when no hosted workers are configured |
| `fleet.capacity` | Owners waiting without a fresh non-draining worker; stored upgrade reasons are confirmed against current composed eligibility; runs held for a returning worker or an expected code cross-check (see below) are excluded | — | genuine wait at least 5 minutes, or confirmed upgrade-wait overlap at least 24 hours | `unknown` when the run-health detector is off/unreadable, the query fails, or a genuine wait has unavailable age unless a valid wait establishes danger |
| `fleet.disk` | Whether any worker is under sustained disk pressure | any worker with a fresh heartbeat has a disk-pressure streak of 2+ consecutive polls | — | — |
| `fleet.rundisk` | Whether one run is close to filling its worker's data volume (PRD #1809 M6, D8) | a fresh worker's largest reported run HOME is 40%+ of the data volume's total bytes, or the volume has less than 5% of its inodes free | — | `unknown` when the largest-run-size lookup itself fails |
| `fleet.quarantine` | Whether any worker has latched a [residue quarantine](worker-setup.md#quarantined-worker) (an unreadable, unattributed runner-uid process was found, so it claims nothing until its container restarts) | any worker with a fresh heartbeat reports a quarantine; the evidence names at most 10 workers (the summary carries the full count), each with how long ago it latched and the run that detected it (the worker's reported cause is not shown here: read `residue_quarantine_cause` in `uzi admin workers --json` or the worker view in `uzi tui`) | — | — |
| `fleet.memory_authority` | Whether any worker has lost [memory authority](worker-setup.md#lost-memory-authority) (the api withholds guard-bound runs from it until its container restarts) | any worker with a fresh heartbeat has a gated claim recorded; the evidence names at most 10 workers (the summary carries the full count), each with how long ago it was first gated | — | — |
| `fleet.hibernation_wake` | Whether a [hibernated worker's wake](hosted-workers.md#hibernation) failed or is not confirmed (scope `instance`) | a wake failed, or is not confirmed within 15 minutes; the evidence names at most 10 workers (the first evidence row, `Workers`, carries the full count) | — | `na` when no hosted workers are configured |
| `fleet.hibernation_cleanup` | Whether a [hibernating worker's cache cleanup](hosted-workers.md#cache-cleanup-before-sleep) has an unknown settlement, which keeps the worker's claims fenced (scope `instance`) | — | any attempt's settlement is unknown; it stays until the same attempt reports or the controller observes its pod stopped, and blocks the worker's delete | `na` when no hosted workers are configured |
| `fleet.hibernation` | Idle persistent hosted workers that [automatic hibernation](hosted-workers.md#automatic-hibernation) could not hibernate, and workers kept awake only by long-parked runs (title "Automatic hibernation", scope `instance`); the evidence is an exact "Workers" count, then up to 50 worker lines in total, idle workers first and then parked ones, such as `worker <name> idle 20d, hibernation blocked: recovery custody hold`, `worker <name> idle 20d, hibernation blocked: controller refused (roll reservation)` or `worker <name> blocked: assigned run parked (<run id prefix>, paused)`, and a "More" line when more than 50 match | an idle persistent hosted worker past `worker_hibernation_idle_after` has a recorded hibernation refusal (custody hold, manual cordon, maintenance, image roll, draining, intake fenced, a queued run waking it, controller not advertising hibernation, no pod identity, controller refused; for controller refused the evidence names the controller's reason as `controller refused (<label>)`, one of roll reservation, roll blocked, disk pressure, DinD maintenance, busy, layout migration held, roll evidence unavailable or roll cohort cleanup pending, and an unknown code shows sanitized and cut to at most 20 bytes; see [Diagnosing a blocked hibernation or a stuck roll](hosted-workers.md#diagnosing-a-blocked-hibernation-or-a-stuck-roll)), or a worker's only assigned runs are parked (`recovery_wait`, `paused`, `limit_wait`) for longer than the threshold; it clears once the blocker is gone and the worker hibernates. With the [surplus warm reserve](hosted-workers.md#owner-wide-long-clock) on, a pooled worker counts as idle past the threshold only by its owner-wide long clock, and a refusal recorded by the surplus rule alone does not raise the check | — | `unknown` when the settings or the query cannot be read; `na` when no hosted workers are configured or automatic hibernation is off (`worker_hibernation_enabled` and `worker_hibernation_auto` must both be on) |
| `fleet.hibernation_retirement` | A **dry run** of [volume retirement](hosted-workers.md#volume-retirement-dry-run-m1) for workers that have been hibernated a long time (scope `instance`). Nothing is deleted: it says which workers a later release could retire and which are blocked, and why | a worker past the 21-day (504 hour) retirement period is blocked, or more than 50 workers are hibernated so only the oldest 50 were evaluated (the summary says "evaluated 50 of N (oldest first)"); each evidence row is a short worker id with `blocked by <code> (<source>)` (a missing receipt names the retained source and the run, `<kind>:<path> run <id>`, cut to fit, so a long path can hide the run), followed by `; class policy <policy>, actual PV unverified` when the inventory recorded the claims, or, for a worker nothing blocks, a fixed sentence that it "would retire only after M2 verifies" the actual PV reclaim policy and that no pod ran between observations (flagged when the StorageClass policy is `Retain` or unknown), `not yet eligible: <time> left` (blocker and class policy appended as for a blocked worker), or `cancelled: wake requested`; at most 10 rows, blocked workers first | — | `na` when no worker is hibernated or waking; `unknown` when the evaluation itself fails |

`fleet.quarantine` reads the worker's own heartbeat report, which the api keeps in
memory only. A worker without a fresh heartbeat is skipped (`fleet.capacity`
covers a silent worker), and after an api restart a still-quarantined worker
reappears here on its next heartbeat. There is no `danger` band: the remedy is
restarting the worker's container, see [Quarantined worker](worker-setup.md#quarantined-worker).

`fleet.memory_authority` reads the api's in-process gate record, which resets on an
api restart until the worker's next run-lane claim poll re-observes it. A worker
without a fresh heartbeat is skipped (`fleet.capacity` covers a silent worker).
There is no `danger` band: the remedy is restarting the worker's container, see
[Lost memory authority](worker-setup.md#lost-memory-authority), including the
limits that apply until it restarts.

Worker-roll waiting is informational (`ok`, no warning) while suitable workers finish
current runs before an upgrade. Each stored upgrade reason is confirmed against current
fresh online eligibility, including all static requirements on one worker, affinity,
released incarnation and strict lease guards. Slots are ignored. A suitable own draining
worker vetoes confirmation, including an admissible bound ephemeral worker; other
eligible drainers must be persistent. A stale or incompatible worker, a different stored
reason, a missing callback or a failed read leaves that run on the genuine five-minute
capacity path; one such run prevents blanket suppression of its owner.

The overlap starts at the later of the run's `health_since` and the **latest** drain start
among currently suitable other persistent workers. An incompatible later drainer cannot
reset it. At 24 hours (including equality), `fleet.capacity` reports danger for an
**overdue wait while workers upgrade**, independently of the controller drain deadline.
Genuine and overdue owners have separate counts and ages; the combined count is their
union, so an owner in both groups is counted once.

### Queue

| Check | What it means | `warn` | `danger` | `unknown` / `na` |
|---|---|---|---|---|
| `queue.waiting` | Oldest genuine wait across the full `waiting_worker` population, excluding confirmed upgrade drains, runs held for a returning worker and expected code cross-check waits | oldest genuine wait is 10+ minutes | oldest genuine wait is 30+ minutes | `unknown` when the run-health detector is off/unreadable, the query fails, or a genuine wait has unavailable age unless a valid wait establishes danger |
| `queue.undispatched` | A queued task run that never got dispatched (the [#1367](https://github.com/vtmocanu/uzi/issues/1367) failure class) | — | any `kind = 'task'`, `status = 'queued'` run with no dispatch for 10+ minutes | — |

The queue evaluates the full waiting population, including owners with usable
workers. Upgrade-drain exclusion requires the exact stored `workersvc.ReasonWorkersUpgrading`
value ("your workers are finishing their current runs before an upgrade; this
run starts after"), valid non-null, finite, nonzero, nonfuture `health_since`
and latest suitable drain timestamp,
and current eligibility with `DrainingEligible > 0`, `NonDrainingEligible == 0`
and `SuitableOwnDraining == 0`. An unconfirmed wait stays on the genuine path.
Confirmed drains remain excluded from `queue.waiting` even when overdue;
`fleet.capacity` owns the 24-hour overlap rule above.

A run requeued because its worker went stale is held for that worker for
`WORKER_STALE_REQUEUE_GRACE` (default 10m, [configuration](configuration.md)), and shows
`waiting_worker` with the reason "waiting until <time, RFC3339 UTC> for its previous worker
<name> to return; another worker may take it after that". That wait is expected, so both
`queue.waiting` and `fleet.capacity` exclude rows carrying that reason, so the early explanation does not trip
either alarm. Both keep their previous timing, measured from the end of the hold: for an owner
whose only worker died, `fleet.capacity` reports danger about max(`WORKER_STALE_REQUEUE_GRACE`,
`health_queued_seconds`) + 5 minutes after the requeue, which is about 15 minutes by default.
When the hold ends (the grace elapses, `WORKER_AFFINITY_CEILING` releases the run, or the worker
row is deleted) the wait becomes a new episode, `health_since` is restamped, and it counts as a
genuine wait again.

A queued Codex run that has already been claimed is held for the worker that last
ran it (issue #4476, [ADR-4476](../adr/4476-codex-claim-provenance.md)); no stale-requeue
grace, affinity ceiling, deleted owner row or cross-check exemption releases it to
another worker. It shows `waiting_worker` with a recorded-worker or unavailable reason: "held for worker
<name>: wait for it or cancel the run; only the worker that last ran this Codex run
may resume it" (the name comes from the recorded claim provenance, or the worker id
when that worker row was deleted). If that worker is still fenced by its released
registration nonce, the reason instead says "restart it or cancel the run; its
previous process was released"; waiting alone cannot clear that fence. A new
registration nonce restores ordinary waiting advice. "held: predecessor provenance unavailable;
cancel the run; no worker may resume this Codex run" is shown for a run with no usable
provenance (any Codex run at generation 1 or later when the rule deployed,
including a paused or parked one, or a run claimed by an older api). The reason is
shown from the first evaluation, after the isolated egress lane blocker and before
the manual cordon, owner hold and stale-requeue pin reasons; the account
prerequisites above, the intake pause, the weekly reserve and the Codex admission
wait still take precedence. The named reason is quiet while a stale-requeue pin
or a draining or maintenance hold is in force by its clock, and nudges once when
that window ends. If the condition behind the window ends early (the drain is
cleared, or the worker row is deleted or replaced), the single nudge comes at the
affinity ceiling after the run's last update. When the health detector observes a
draining or maintenance owner hold in force during the episode, it records that on
the run (a per-episode marker, valid only for the current episode), and the single
nudge then waits for the affinity ceiling (the run's last update plus
`WORKER_AFFINITY_CEILING`) even if the stale-requeue grace expired earlier and the
drain then cleared. An episode held only by the stale-requeue pin still nudges once
at grace expiry. Only owner holds the detector observed and committed are
remembered: a hold that starts and clears between two health ticks, or whose marker
write fails, falls back to the earlier timing, the end of the stale grace when the
stale pin covered the episode and otherwise the affinity ceiling. This affects
notification timing only. A hold that began in another quiet
state (leaving a maintenance intake pause, a Codex admission wait or a reserve)
nudges once at that point too, and not at all when that ceiling had already
passed when the episode began. A held run outside any window (for example after a
normal Resume onto a live worker) nudges on the first health tick, ignoring the
young-run grace, and counts in `queue.waiting`. The unavailable reason never resolves
itself, so it nudges on entering it from any state (the nudge cooldown still
applies). Admission, custody, credentials and run state are unaffected by the
nudge timing. None of these reasons starts with "waiting until", so `queue.waiting` and
`fleet.capacity` count these runs as genuine waits: a routine drain of the last
worker of a Codex run can raise `queue.waiting` while no nudge is sent. The Slack
nudge text for `waiting_worker` ("still waiting for a worker to pick it up") does
not match the unavailable reason; this is a known inconsistency. Owner action: wait
for the named worker, restart it when the reason requests that, or `uzi run cancel <id>`.

A queued run whose previous worker is draining or in active maintenance instead shows
"waiting until <time, RFC3339 UTC> for its previous worker <name> to finish draining or
maintenance; another worker may take it after that" (the name is omitted when empty).
This independent hold lasts through `updated_at + WORKER_AFFINITY_CEILING` (default 2h),
including the exact deadline; peers are released strictly past it. It needs no fresh
heartbeat or stale-requeue grace. Deleting the owner row or clearing its draining and
active maintenance flags ends this hold early. Cross-check runs are exempt.
When both holds apply, the draining/maintenance explanation takes precedence.
Both holds are explained even below the queued-health age threshold, while queued
health remains disabled when `health_queued_seconds` is zero. Both are expected waits:
neither sends a run-health nudge, contributes to `queue.waiting` or `fleet.capacity`,
nor triggers ordinary ephemeral capacity provisioning. Adding capacity or expediting
the run does not bypass the hold. Moving between these two reasons keeps the expected
wait episode; leaving both for a genuine wait restamps `health_since`.

For a regular-intake continuation whose assigned worker lacks
`repo_agent_source_v1`, either hold instead ends with
"; assigned worker also lacks repo_agent_source_v1 required by this continuation".
This suffix keeps the expected-wait classification and suppresses nudges; it does
not predict placement after the deadline. After the hold, health diagnoses current
prerequisites first, then fleet capability absence and the assigned dependency.
At the final dependency fallback, "compatible worker currently unavailable" needs
both a confirmed online source-capable peer and zero claimable workers in composed
eligibility. A free peer is not a promise of claimability.

The upgrade blocker diagnostic intentionally has broader scope than run health:
for any queued assigned run, a source requirement **or** a recorded source commit
plus an assigned worker missing the capability is an independent fact, including
generation zero and cross-check or egress lanes. Stronger health reasons may take
precedence without removing that upgrade fact.

A running lead awaiting a required code cross-check also uses `waiting_worker`,
with the reason "waiting until <UTC deadline> for code cross-check". The deadline
is the persisted check deadline, formatted as RFC3339 UTC; it stays stable across
health evaluations. This applies to a pending, non-interrupted, unexpired code
check matching the lead's current unreleased claim, with a valid associated
checker child that is queued, claimed or running. The child must target that
lead, share its owner and worker, and use the recorded opposite harness.
`report_only` leads and `not_code` fixes are excluded.

A queued or running checker, including one facing child-capacity problems, does
not make the lead a silent model; the child's own health remains separate.
This expected wait sends no per-run worker-pickup or stall nudge. Both
`queue.waiting` and `fleet.capacity` exclude it through their existing
`waiting until %` reason exclusion. Persistence failures and tool loops still
take precedence; plan cross-check behavior is unchanged. Ordinary health
classification resumes when no live code check remains, including at deadline
equality, or when the lookup fails. This classification does not refresh activity
timestamps or extend run budgets or deadlines.

Capacity runs first with a shared per-evaluation confirmation coordinator,
memoized by run (including failed reads). It permits at most 200 distinct
confirmation calls, two seconds per call and a shared four-second budget,
started lazily on the first call. Errors, elapsed deadlines, exhausted caps or
budgets and invalid timestamps fail closed to genuine-wait treatment. Callbacks
must honor their context. Queue and capacity evidence show at most five run
rows with sanitized run/owner IDs, wait and stored reason, plus an omitted-row
count; severity still uses the full population.

### Control

| Check | What it means | `warn` | `danger` | `unknown` / `na` |
|---|---|---|---|---|
| `controller.report` | The fleet-independent "is the controller still posting" signal — a one-row singleton that advances on every report, including a zero-worker one | — | no report for 5+ minutes | `unknown` from 3 missed ~10s poll intervals up to 5 minutes, and for the first 5 minutes after api boot with no report received yet (also covers a stale row surviving a restart); `na` when no hosted workers are configured |
| `db` | Postgres reachability, connection acquisition delay, schema currency, and recent disk-full write failures | ping slower than 250ms, or connection acquisition was delayed for 250ms or more in total per 60s over the last completed sampling window (per api replica, at least 60s, sampled lazily so it can run longer). The delay counts both queueing for a full pool and opening new connections, plus the check's own acquires, so it does not by itself show the pool is too small. Evidence includes the window's `New connection attempts` (attempts include failures and background maintenance); many attempts warrant investigating connection setup latency or churn. The action suggests a larger `DB_MAX_CONNS` only when saturation is shown independently, such as repeated observations of a full pool coinciding with acquisition queueing; a single `In use` sample at the cap is not that proof. Pool occupancy alone never warns | ping fails, the applied migration version differs from the embedded head, or the api saw SQLSTATE 53100 (disk full) on a pool statement or commit within the last 5 minutes (summary "Database writes are failing: disk full (53100)."); see [Database storage signals](#database-storage-signals) | — |
| `db.size` | `pg_database_size(current_database())` against the operator-declared `DB_STORAGE_CAPACITY_BYTES` budget; evidence is the size, the capacity, the percentage used and up to three of the largest relations | 75% or more of the budget | 85% or more of the budget | `na` when `DB_STORAGE_CAPACITY_BYTES` is unset or invalid; `unknown` when the size cannot be read. Cached for 60 seconds per api replica; see [Database storage signals](#database-storage-signals) |
| `loops` | Whether the four in-process background loops (forge poller, sweeper, run-lifecycle reconciler, scheduler) are still ticking, via an injected `Beat(name)` per loop | a loop's last beat is older than 3 of its own tick intervals | older than 10 intervals | `unknown` for a loop that has not beaten since it registered and is still within 3 intervals (it hasn't had a chance yet); a loop never started on this deployment (the scheduler, when disabled) is left out of the evidence entirely, not counted |

### Database storage signals

Two checks watch for a full database, and neither can read the volume itself
(the api holds no Kubernetes or filesystem access; see [the boundary](#the-boundary-no-kubernetes-access-ever)).
Treat them as a backstop, not as your low-disk alert.

**Run an infrastructure free-space alert as the primary control.** Alert on the
database volume's free space in your own monitoring (for example the kubelet's
`kubelet_volume_stats_available_bytes`, or the CNPG exporter's metrics, into
the alerting you already operate). That sees the volume as the filesystem does;
the checks below do not.

**`db` disk-full danger.** The api records the last time it saw SQLSTATE
`53100` on any statement or commit through its connection pool (a pgx query
tracer). For 5 minutes after the last sighting the `db` check is `danger` with
the fixed summary "Database writes are failing: disk full (53100).", an
action, and a "Last seen" timestamp. Limits:

- The record is in the memory of each api replica and resets on restart.
- Only `53100` counts. Other class-53 codes (out of memory, too many
  connections, configuration limit exceeded) are never labelled disk full.
- It does not see goose migrations at boot, connect or ping errors, a
  WAL-volume-full PANIC and restart, or a CNPG primary that shuts down after the
  data volume fills. In those cases the existing ping failure is the signal, if
  there is one.

**`db.size` budget.** The check compares `pg_database_size(current_database())`
with `DB_STORAGE_CAPACITY_BYTES` ([configuration](configuration.md#database-storage-capacity)):
`warn` at 75% or more, `danger` at 85% or more, evaluated on exact integers.
The largest-relations evidence reads "unavailable" when that query gives up
(for example under a table lock) while the size itself stays current. The
helm chart sets the budget from the database storage size
(`database.simple.storage.size`, or `postgres.cluster.storage.size` with CNPG);
with `database.mode: external` set `api.config.DB_STORAGE_CAPACITY_BYTES`
yourself, as a quoted string (`DB_STORAGE_CAPACITY_BYTES: "107374182400"`):
an unquoted number renders as `1.073741824e+11`, which the api rejects. `db.size` is an instance check, so `danger` opens the same instance
episode and sends the same admin Slack notice as any other instance danger.

**Blind spots.** `db.size` is a database-size budget, not volume usage:

- It excludes WAL. With the chart's default CNPG settings
  (`walStorage.enabled`) WAL is on a separate volume; in simple mode it shares
  the data volume.
- It excludes other databases, temporary files, non-Postgres files and
  filesystem overhead, and it can include tablespaces that live on other
  volumes.
- So it can read below 75% while the volume fills, and above it while the
  volume has room.
- Each api replica evaluates and caches it independently.

**Banner side effect.** Because `db.size` is instance danger, reaching 85%
raises the app-wide Danger banner, titled "uzi cannot run work: N blocking
check(s)", even though work may still run at that size. This is accepted: an
85% database is meant to be acted on, but the banner wording is not specific to
storage.

**Emergency notice when the database refuses writes.** Opening the episode and
recording the per-admin notice both write to Postgres, which cannot work while
it returns `53100`. When the episode open (on the second consecutive evaluation
whose open fails with `53100`), the per-admin notice claim, or the notification
insert fails with `53100`, the api posts the admin Slack notice from memory instead. The rules
are the normal notice's: the same "Enable run-health detection"
(`health_enabled`) gate, admins only, Slack DM opt-in, the same escaping. Limits:

- At most one per admin per 30 minutes per incident; it re-arms once `53100`
  has gone unseen for 5 minutes.
- The cooldown is in memory per replica: it resets on restart and replicas can
  each send one, so an admin may get duplicates.
- It still needs database reads (the health setting, the admin list and the
  Slack link lookup), so it cannot help during a database shutdown, failover or
  connection exhaustion.
- A dropped enqueue, or an admin who has not opted in to Slack DMs, still arms
  the cooldown.
- After recovery the `db` check stays `danger` for up to 5 minutes, so the
  normal claimed notice can follow the emergency one.

### Integrations

| Check | What it means | `warn` | `danger` | `unknown` / `na` |
|---|---|---|---|---|
| `forge.sync` | Completed poller issue-sync outcomes for each currently enabled repo (for a repo linked to an issue tracker, the code-host probe instead); `I` is the effective poll interval | some repo's failure streak is 3+ `I`, unless danger applies | any streak is 10+ `I`, or every enabled repo has a streak of 3+ `I` (pending repos block this second condition) | `unknown` when enabled-repo enumeration fails, or any repo is pending without warn/danger; `na` when no repos are enabled |
| `issue_tracker.sync` | Completed poller linked-issue-sync outcomes for each currently enabled repo linked to an issue tracker; `I` is the effective forge poll interval | some repo's failure streak is 3+ `I`, unless danger applies | any streak is 10+ `I`, or every enabled linked repo has a streak of 3+ `I` (pending repos block this second condition) | `unknown` when enabled-linked-repo enumeration fails, or any repo is pending without warn/danger; `na` when no enabled repo is linked to an issue tracker |
| `forge.ciwatch` | Whether a repo has more eligible run branches than the CI watch's per-repo cap (`CI_WATCH_MAX_REFS`), so some go unwatched | any repo over the cap | — | `na` when the CI watch is disabled (`CI_WATCH_MAX_REFS=0`) |
| `slack.socket` | The Slack socket's connection state | configured but disconnected for 5+ minutes | — | `na` when Slack is not configured |

### Forge issue-sync failures

`forge.sync` ([#2203](https://github.com/vtmocanu/uzi/issues/2203)) covers
the poller's forge-client construction and the returned outcome of
`FullSync` or `IncrementalSync` for each currently enabled repo.
Success is recorded before sibling work such as MR-state, pipeline, or
project sync; errors in that work do not change this outcome. Arbitrary
forge calls, handler/seed syncs, and independent issue/board freshness are
outside this check. An internally tolerated incomplete finding-group marker
scan can still return a successful full sync; this check follows that return,
not each internal operation.

A repo whose latest completed attempt succeeded is `ok`. A repo without a
completed attempt since api startup or its history reset is **pending**.
The first failed completion after the last success or reset starts
`failingSince` at that completion's time; repeated failures preserve that
baseline and update the error class. A successful completion clears the
streak immediately. With `I` equal to the poller's effective interval
(`FORGE_POLL_INTERVAL`, with a non-positive value clamped to one minute),
the evaluator applies these rules in order:

| Severity | Condition |
|---|---|
| `unknown` | The current enabled-repo SQL read failed; history is not pruned |
| `na` | No currently enabled repos |
| `danger` | Any failure streak is at least 10 `I`, or every enabled repo has a streak of at least 3 `I`; a pending repo blocks the latter condition |
| `warn` | Some failure streak is at least 3 `I`, without danger |
| `unknown` | Some repo is pending, without warn or danger |
| `ok` | No pending repos and each repo's latest attempt succeeded or its failure streak is less than 3 `I` |

Evidence reports **N of M failing**, a separate pending count, and, when
there are failures, the longest failure age and the latest failing
completion's closed error class. `since` is the earliest current failure
baseline. Evidence carries no raw error text or repo/connection identifiers.
Typed errors and HTTP status are classified before PAT redaction; the safe
error retains a scrubbed message and a closed class, with no original error
chain. The classes are `timeout`, `auth`, `server_error`, `rate_limited`,
and `other`. Warn/danger actions use the latest failure class:

| Class | Action |
|---|---|
| `timeout` | check outbound reachability from the api pod. If other pods reach the forge and only the api process times out, restarting the api pod is a workaround, not a fix. |
| `auth` | the connection's token is invalid or lacks scope; re-check the forge connection. |
| `server_error` / `rate_limited` | forge-side; check the forge's status and rate limits, and wait. |
| `other` | read the api logs for `poller:` errors. |

For a repo linked to an issue tracker, `forge.sync` does not measure the
issue sync. It measures a cheap code-host probe (one project lookup per linked
repo per poll tick), so a revoked forge token turns `forge.sync` red and an
issue tracker outage does not. The poller's code-host steps (MR watching, CI
autofix and the like) run whatever the probe returns.

#### Membership, resets, and consistency

The authoritative membership read selects only currently enabled repo IDs
from SQL. Disabled or deleted repos are excluded, and their captured history
is pruned after a successful enumeration. The registry lives in the single
api replica's process, starts empty after seed and before polling, and has no
persisted state, schema, or generations. Api restart clears it, leaving
enabled repos pending until an attempt completes.

**Every successful enable/disable write resets this repo's health history,
including an idempotent write.** Re-saving an already enabled repo therefore
clears its warning and restarts its failure grace period; repeated saves can
postpone an alarm. Refused or failed writes do not reset history. Re-enabled
repos become pending even if the poller missed the disabled interval.
Completion callbacks bound before invalidation cannot restore the old
result. This reset does not reset the poller's incremental marks or poll
counts.

These are bounded observations, not a globally ordered snapshot:

- An attempt binds its history at `Begin` inside `syncRepo`, after the
  poller's earlier DB enumeration. Queued old work that starts after a reset
  remains eligible with its older inputs; the next normal poll refreshes them.
- Health snapshots copy entry values and identities before enumerating
  enabled IDs. A concurrent toggle or new completion can produce a
  conservative `unknown` or a preceding observation; there is no global
  snapshot ordering.
- The enabled write and invalidation callback are not one DB transaction.
  An evaluation before the callback can observe the preceding history.
- An out-of-band SQL toggle that bypasses the writer hook and whose disabled
  interval is missed is not detected. Observed absence still prunes history.
- The GET check cache remains five seconds, with concurrent cache misses
  evaluating independently and the last cache write winning. A recovery
  clears the streak in direct evaluation without extra hysteresis, then
  becomes visible through that cache.
- A last success without further attempts does not become a freshness
  failure. Poller liveness remains the separate `loops` check.

### Issue tracker sync failures

`issue_tracker.sync` is the counterpart of `forge.sync` for repos linked to an
issue tracker. It covers the poller's issue tracker client construction and the
returned outcome of the linked issue sync for each currently enabled repo that
is linked to an issue tracker; unlinked repos stay with `forge.sync`. It is
evaluated right after `forge.sync` and has the same owner scope, evidence
bounds, severity rules, `I` window (the effective forge poll interval),
membership and reset behavior described above, over linked repos only. It is
`na` when no enabled repo is linked to an issue tracker. When the poller cannot
build the repo's forge client, no issue tracker attempt is recorded that tick
(`forge.sync` fails instead), so a linked repo whose forge connection is broken
from the start stays pending here. Warn/danger actions use the latest failure
class:

| Class | Action |
|---|---|
| `timeout` | check reachability of the issue tracker from the api pod. |
| `auth` | the issue tracker connection's token is invalid or lacks access; re-check the issue tracker connection. |
| `server_error` / `rate_limited` | issue-tracker side; check the issue tracker's status and rate limits, and wait. |
| `other` | read the api logs for `poller: linked issue sync` and `poller: build linked issue tracker` errors. |

### Housekeeping

| Check | What it means | `warn` | `danger` | `unknown` / `na` |
|---|---|---|---|---|
| `schedules.paused` | A user with a [pause-all](scheduling.md#pausing-everything-at-once) in force while still owning enabled schedules — their labelled issues look queued but will not fire | any such user | — | — |
| `maintenance.active` | [Instance maintenance mode](instance-maintenance.md) is on: new runs wait in the queue. Carries the start time, reason and readout counts (active, held, custody). Liveness and readiness are unaffected | while on | — | `unknown` when the state cannot be read. A missing state row reads as paused, so the check warns |
| `board.drift` | A board column move on a run that has an issue, still pending for over 30 minutes within the last 48 hours. Reported in two bands: "still retrying" (pending under 24 hours; slow retries every 10 minutes continue, batch-limited and oldest first) and "given up" (pending 24 to 48 hours; retries stopped, heal by hand). Each band is a bounded sample of 100, and totals read "at least" when a band is capped | any move in either band; if one band cannot be read and the other confirms drift, the check still warns and names the unreadable band, never counting it | — | `unknown` when neither band can confirm drift because a band query failed |
| `custody.holds` | An owner at the [recovery custody admission limit](run-recovery.md), counted in admission units (a run's generations on one original worker are one unit) | any owner at the limit | — | `unknown` when the `custody_hold_limit` setting cannot be read; `na` only when the health service has no settings wired |
| `recovery.storage` | Logical recovery/shared byte-budget pressure and current persisted quota-refused recovery captures; [diagnosis](./recovery-storage-diagnosis.md) | any enabled byte budget at 80% or more, or any matching refusal marker | — | `unknown` when the read fails, the aggregate is missing or the four-second deadline is reached |
| `release.check` | Whether this instance is far behind the latest release, per the same derivation [Update checks](updates.md) uses | far behind | — | `na` when the upstream release check is disabled |
| `agentsource.update` | Persisted [agent-source discovery](agent-source.md#update-checks-and-the-update-badge), compared with the current pin and last-applied SHA | newer semver tag or tracked branch moved | — | `na` when disabled, unconfigured or SHA-pinned; `unknown` before a recorded check or on a settings read failure |
| `pricing.codex` | Recent Codex usage on models without a currently valid price in this release's table | any such model | — | `unknown` when the usage query fails or exceeds its five-second deadline |

`unknown` and `na` are first-class outcomes, not edge cases to squint past: a
check reading `unknown` means its observation is missing, stale, unreadable,
or turned off, and a check reading `na` means it genuinely does not apply here (no
hosted workers, no Slack). Neither is ever folded into, or displayed as, `ok`.

### Agent source updates

`agentsource.update` is an instance-scoped housekeeping advisory
([#2902](https://github.com/vtmocanu/uzi/issues/2902)). Health reads persisted
discovery facts only: it performs no remote request, sync, pin change or apply,
and staging results do not affect its verdict. A newer semver tag or a tracked
branch tip different from the last-applied SHA yields `warn`; otherwise a
recorded check yields `ok`. Disabled or unconfigured sources and immutable
40-hex SHA pins yield `na`; no recorded check or a settings read failure yields
`unknown`. Failed discovery preserves last-good facts, so this check does not
report discovery freshness or sync failures.

The check never yields `danger`, so it cannot open a blocking episode, raise
the Danger banner or trigger an admin Danger notice. Its `warn` or `unknown`
still contributes to Health and Admin attention counts, and the **Instance**
tab carries a separate advisory mark linking readers toward agent-source
settings. The attention item links directly to `/admin/settings#agent-source`.
A tag warning clears by bumping the pin; a branch warning clears by applying
a snapshot matching the recorded branch tip. See
[Agent source](./agent-source.md#update-checks-and-the-update-badge) for the
review workflow and badge behavior.

### Recovery storage

`recovery.storage` is an owner-scoped housekeeping check for
[#2544](https://github.com/vtmocanu/uzi/issues/2544). It is `warn` when any
enabled byte budget is at **80% or more**, including equality, or when a
persisted capture has the exact pair `state = needs_action`,
`reason = storage quota exceeded`. These are independent signals; otherwise
it is `ok`. A failed read, missing aggregate or four-second read deadline
is `unknown`. There is no `danger` band. The warning appears on the Health
page and contributes to attention counts; it does not raise the instance
Danger banner, set `blocking`, open or hold an episode, or send an admin
Slack DM.

The three utilization signals use one logical snapshot:

- **Per-owner recovery:** the maximum across owners of available capture
  payload bytes plus preparing and uploading reserved bytes. Job files do
  not enter this signal.
- **Instance recovery:** the sum of those recovery bytes across owners.
- **Shared stored files:** instance recovery bytes plus job-file bytes whose
  `state != expired`, including overdue files before cleanup.

Reclaimable job bytes are evidence, not a deduction from these signals.
A limit `<= 0` disables only its utilization signal (shown as `disabled`);
persisted refusals still warn. The summary lists pressured budgets in the
stable order **per-owner recovery**, **instance recovery**, **shared stored
files**, followed by the current quota-refused count.

When its final scope is `owner` and severity is `warn`, this check emits
`attention_banner: true` for the separate [attention banner](#attention-banner).
Otherwise the flag is omitted. Dismissing it hides this presentation locally;
the refusal and Health evidence remain.

Evidence reports global bytes and counts across owners: available recovery
captures, preparing/uploading reservations, non-expired job files, quota
refusals and owners, plus reclaimable job bytes, recovery/shared totals and
the effective owner/instance/shared byte limits. **Maximum owner recovery
bytes** is a scalar without an owner identifier. At most eight owner examples
follow, ordered by refusal count descending then owner ID, with an
omitted-owner count. The maximum and totals are computed across owners
before this cap. These refusal-first examples may omit the owner with the
largest recovery usage.

With pressure and zero refused captures, the action is to reduce stored
bytes or raise the pressured budgets before recovery uploads are refused.
When markers exist, the action also asks operators to review those captures
with their owners using `uzi run recovery`.

Custody release does not remove a persisted refusal, so a released hold can
still warn. An admitted retry clears the marker as it becomes uploading,
**before success**; independent byte pressure can keep the check at `warn`.
Marker clearance is not proof of an available archive. Discard, a nonquota
reason or a stalled-upload reason replacing the quota marker also removes
that capture from the refused count. Capture-count reserve refusals that
create no capture row add no persisted marker. Neither an absent marker nor
an absent capture row rules out independent byte pressure.

Upload-failure recording is best-effort. The check observes current state,
not history, and its logical byte totals are not PostgreSQL/PVC physical
capacity. It adds no quota, retention or custody policy.
See [Recovery storage diagnosis](./recovery-storage-diagnosis.md) for
snapshot SQL and the evidence needed to distinguish owner, instance,
shared and count refusals; `uzi run recovery` alone omits capture reason.

Implementation:
[checkRecoveryStorage](../api/internal/healthsvc/recovery_storage.go) and
[RecoveryStorageHealth](../api/internal/store/queries/recovery_storage_health.sql).

### Codex price coverage

`pricing.codex` ([PRD #2560](../prds/done/2560-pricing-freshness.md)) is a
read-only coverage check, not a rate fetch or price-freshness verification.
It looks at Codex `run_usage` rows whose `updated_at` is within the last
seven days, including the cutoff. That timestamp is the last usage fold,
including redelivery, not the exact inference time.

The check compares observed model IDs with the API's embedded price table
for this release. Coverage includes the GPT-6.2 Sol and Astra rows; it does
not verify cache-write retention or billed cost (see [cost estimates](./run-cost.md#metered-subscription-and-unreported-cost)). The currently priced set and the distinction between
**no price** and **promotional price expired** use the same UTC clock;
promotions expire at midnight UTC on their review date. Counts are distinct
runs per model, not usage rows. Priced models are excluded before the
evidence limit. Evidence lists at most ten models, ordered by run count
descending then model ID, with an **and more** row when further models exist.

Usage from the [Now summary](run-activity.md#now-summary) is stored under a
`progress_note:<model>` key; this check strips that prefix, so a summary-only
model is named and counted under its real ID together with the run's own usage
of it. Usage from the intent, plan and PR-description summary passes is stored
under `summary_pass:<model>`, and the check strips that prefix the same way.

Runs bound to a custom model provider are left out. Their cost is always
recorded as `unreported`, whatever this table holds, so a price added here would
never apply to them; their tokens and usage rows are kept and still count in
Spend.

Any finding is `warn`; this check has no `danger` band. With no findings it
is `ok`, with the summary **"no recent Codex usage on unpriced models"**.
A failed query, including its five-second deadline, reads `unknown`.
Every result, including `ok`, `warn` and `unknown`, is cached for ten
minutes per API replica, so a new finding, cleared warning or recovered
query can take up to ten minutes to appear. These bounds are fixed; there
is no new index or admin setting.

Workers price runs with their own copy of the table. During a worker roll,
or with a worker image tag override, that copy can differ from the API's
embedded table. This accepted skew means the check describes release
coverage, not why an individual run's cost was unavailable. A maintainer
must verify rates against official sources before updating the table; see
[Updating prices](run-cost.md#updating-prices).

## What it cannot see

Two checks shown in the accepted mock are **deferred**, not shipped:

- **Version skew** — whether web, api, and controller are running different
  releases. Only the api build is stamped with its version today; stamping
  the controller and web bundle needs a `.github/workflows/**` change, which
  is out of scope for this feature.
- **Per-forge-connection sync freshness** — whether a connection's issue/board
  sync is current. `synced_at`/`last_synced_at` exist per cached issue, per
  pipeline row, and per repo, but never per forge connection, so there is no
  per-connection bookkeeping to read yet. The delivered `forge.sync` and
  `issue_tracker.sync` checks measure per-repo poller failure streaks, not this independent freshness
  signal or a fix for an underlying transport problem.

- **Database volume usage** — the volume's free space, WAL growth, or a full
  WAL volume. `db.size` is a database-size budget and the disk-full signal sees
  only `53100` on the api's own pool; see
  [Database storage signals](#database-storage-signals) and run the
  infrastructure free-space alert.

And **pod-level health of the api, web, database, and controller pods is out
of scope entirely** — see [the boundary](#the-boundary-no-kubernetes-access-ever)
above. Cluster monitoring, not this page, owns that.

## The probe recipe

`uzi admin health` reads the same document the Health tab shows, needs a
`uza_` (admin, read-only) token, and is built for polling from cron or another
external monitor:

```sh
uzi admin health              # checks needing attention, verdict, tally
uzi admin health --all        # every check, including ok/na
uzi admin health --json       # the endpoint's document, unchanged
uzi admin health --strict     # also exit nonzero on warn/unknown, not just danger
```

Text output includes `blocking: true (instance-wide)` or
`blocking: false (instance-wide)` alongside the overall status and tally.
Owner-only danger still exits `8`; `blocking` does not change `--strict`,
transport/auth handling or malformed-document handling.

JSON may include the optional per-check `attention_banner` boolean (omitted
when false). It is presentation metadata; the CLI has no dismissal state.
A Warn still exits `0` by default and `8` with `--strict`, independently of
that flag or a browser dismissal.

The text table's `EVIDENCE` column prints bounded evidence entries, using
continuation rows for additional entries, including the capped model list
and `and more` marker.
Both the default attention view and `--all` print those entries; `--json`
continues to return the endpoint's document unchanged.

The exit code is the probe contract:

| Exit | Meaning |
|---|---|
| `0` | overall status is `ok`, or `warn`/`unknown` without `--strict` |
| `8` | overall status is `danger` (or `warn`/`unknown` under `--strict`) |
| `3` | the request itself failed — bad/missing/insufficient-scope credential |
| `6` | the server is unreachable, or returned a 5xx |

Exit `8` is a **success-path** exit: the HTTP call returned 200 carrying an
unhealthy verdict, so the full report prints before the process exits nonzero.
A transport or auth failure keeps its own code (`3`/`6`) rather than also
returning `8`, so a probe can always tell "the instance is unhealthy" apart
from "I could not even ask" — see the full exit-code table in
[uzi CLI](cli.md#agents---json-and-exit-codes). `uzi admin workers` is the
companion read for the cross-user roll-health detail behind a `warn`/`danger`
on `fleet.roll`.
