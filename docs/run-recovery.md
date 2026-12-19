---
title: Recovering unpublished work
order: 113
audience: user
---

# Recovering unpublished work

Sometimes a run commits real work but fails at the very last step: a
workflow or secret preflight check, a rejected push, or exhausted base
alignment against a moving default branch. Before this failure can happen,
uzi captures the run's **original committed history** — exactly what the
agent committed, not a diff or a rebased copy — into a durable, encrypted,
owner-only Git bundle stored in the database. The archive bytes can outlive
the worker and its disk. A thin bundle also needs external prerequisite commits;
verify those in the destination clone before import or discarding retained source.

uzi captures at other boundaries too, not only at final failure: when a run
is parked (a usage limit or a recovery wait) or gracefully stopped while it
holds committed work, uzi archives that exact work before its source can be
torn down. For guarded generations, release normally requires final acknowledgment
of a covering, prerequisite-free archive or a verified empty inventory (or, where
the operator enables it for GitHub.com, a thin archive whose prerequisites are
pinned and re-confirmed; see [Prerequisite pins](#prerequisite-pins-lifecycle-and-custody-release)).
Eligible completed issue, MR-rework and self-improvement runs can instead
release their exact completing-generation hold after the API verifies the
published final commit against the run's branch and MR (see below). Legacy generations can release on proof that their
recorded work is published. If the boundary cannot verify and resolve the
source, it keeps the source held for you to decide (see below). A hard
crash with no shutdown window — a killed node, an out-of-memory kill — is
outside this guarantee.

An eligible run that ends `failed` or `cancelled` first tries a different route:
uzi publishes its held work to a run-scoped ref on your forge,
`refs/uzi-held/<run-id>/<generation>`,
and releases custody against that ref. The archive above is then the fallback
when publishing is not possible. See
[Publishing terminal held work](#publishing-terminal-held-work).

Background recovery passes now cancel their Git and HTTP work during worker
shutdown and wait for that work to settle before releasing their locks.
Foreground preservation keeps its existing grace period. An interrupted
request still has an uncertain outcome; shutdown does not acknowledge an
archive or authorize deleting its source.

After an ordinary recovery archive upload succeeds and the run's work has
fully settled, the worker promptly retries its saved custody finalization.
It need not wait for the next heartbeat or restart. If settlement is uncertain,
the saved archive remains available to the existing replay paths.

Automatic model-free preservation of blocked or orphaned terminal work
remains disabled, and its capacity remains unverified. This change adds no
new automatic preservation guarantee for uncommitted or local-only work.
Local sources keep their existing protection and inspection/discard paths. See the
[terminal-producer delivery hold](../adr/1197-transient-recovery-park.md#historical-terminal-producer-delivery-hold-issue-3031-2026-10-20)
for the implementation boundary and outstanding acceptance.

This is a safety net for a run that already produced real commits, not a
guarantee against every possible failure. It does **not** cover uncommitted
files (except the work-in-progress commit a terminal run's held ref carries), the SDK transcript, the worker's HOME directory, or a worker that
died before it reached this protected boundary.

For operators investigating checkpoint acknowledgement failures, see
[Checkpoint publish diagnostics](./checkpoint-publish-diagnostics.md) for the
HTTP evidence boundary and a deployment comparison procedure. An unknown
acknowledgement does not prove that origin rejected the update.

For a definitive declined source end, follow the
[source-end declined hold instructions](./run-recovery-wait.md#source-end-declined-hold).
This is distinct from an uncertain source end or a settled memory park.

## Memory-pressure holds

With the [proactive memory guard](./worker-setup.md#proactive-memory-guard)
enabled, allowance exhaustion, uncertain drainage or unconfirmed outcome
reporting invokes capture and attempts to park the affected run at `recovery_wait` with cause
`worker_memory_pressure`. An accepted park is **owner-held**, with no automatic
retry time. An unconfirmed capture or park retains local custody. It is separate
from recovery after an actual OOM kills a worker.

1. Check the run's intervention outcome and current recovery archive status.
   A historical **Available** report may be outdated: an archive can expire or
   be discarded. Verify availability by exporting it. Neither that report nor
   an export proves that the latest work was captured, that the command drained,
   or that the memory hold's custody may be released.
2. Resolve the memory/custody problem, then use owner **Resume** to queue a
   fresh memory episode. The previous episode's persisted maximum and spent
   allowance survive ordinary redispatch; Resume renews the memory episode
   subject to remaining run budget, custody, claim and cross-check lifecycle
   fences. Unknown drain evidence remains retained across Resume.
3. Use **Cancel** to end the run instead. Cancel is terminal; it does not
   prove retained work has been archived or authorize deleting uncertain
   local source.

After a memory park, the parking worker ends its own source use only on
positive evidence. If it did, Resume lets a fresh worker continue normally from
the retained work.

A worker whose park was fully settled can send the server a settlement
receipt, provided its local receipt table is not full of pending entries.
When the server holds a current receipt for the park, owner **Resume**
lets the same worker incarnation (the process that parked, not a restarted one)
claim the run again, where an ordinary memory park keeps that worker excluded.
That worker continues only if its own local checks pass: the claim must match its
record of the park, the settled source must still verify, and the memory guard
must produce a fresh sample. If a check fails, it re-parks the run at the same
`worker_memory_pressure` hold for you and **Cancel** remains the exit. A
refusal on the identity, receipt or source checks writes nothing locally; a
timeout of only the guard sample goes through the existing continuation
re-park, which writes a `memoryPark` journal record. Every such re-park also
reports the park to the server. If the server accepts a guard-timeout re-park,
that new park has no settlement receipt. The earlier receipt cannot lift the
new park's exclusion: another Resume queues the run but leaves the same
worker incarnation excluded. A confirmed park ACK also removes its old local
receipt entry; a lost ACK can retain that entry without making the worker
eligible. This is a known limit of same-incarnation continuation, including
when that worker is the run's only placement.

A receipt that reaches the server after you Resume is refused, and
parks made before this behavior was deployed have no receipt and are never
lifted. After Resume, while the run is queued, the released worker is still
excluded (no receipt lifted it), no other worker can take the run and the
released worker is still heartbeating, the run health reads "waiting for
another worker, or restart worker NAME (its previous process was released by a
memory-pressure park)". A restart does not lift the hold without owner Resume;
after Resume, a restarted worker (new registration nonce) is a different
incarnation and is no longer excluded.

If the parking worker's source end was not settled (the park was not confirmed, or the source end
was not durably recorded) and the journal records the park (a `memoryPark`
record in the active journal, with the successor running the memory guard and
`worker_memory_pressure_v1`), a fresh worker re-parks the run at the same
`worker_memory_pressure` hold instead of failing it. Resume of such an
unsettled continuation re-parks immediately, so **Cancel** or an operator discard of the retained source is the
exit. A worker restart does not release it: the slot stays active under the old
incarnation, so the continuation is still refused and Resume keeps re-parking.
The no-record case matters only for an unsettled park (a confirmed source end
leaves the slot ineligible, so the run continues normally on Resume). The
record may be missing because of an unknown authority incarnation or source
epoch, a stopped or protected source, a write failure, or a timeout whose write
did not land (a write already holding the bare lock may still land, and Resume
then re-parks). Without a record, a different worker process now takes the
eligible #3644 verified-pin restore route; otherwise that route refuses
nonterminally or holds an unsupported predecessor. Outside that route,
including a successor lacking the required memory support, the terminal
`preservation_failed` fallback remains. Restore preserves the predecessor and
may omit edits after the verified pin. Without a record on the same worker process
(the earlier flight's source end unconfirmed), the claim stops without failing
("held by an earlier flight's unended source use") and retries until the requeue
cap, then ends in `worker_requeue_exhausted` or `failed` per the existing
exhaustion rule; this is new with #3638, not as before. A positive definitive
source-end decline now takes the separate owner-held `source_end_declined`
path linked above; sink retirement or an uncertain end alone does not qualify.

At the two retained-predecessor refusals inside retained recovery (before capture
or model execution), a worker can observe an already accepted owner **Cancel**
through one read-only ownership request, bounded to 10 seconds. It honours the
request only for its current, unreleased `claimed` or `running` generation and
with positively clean local outcome evidence, rechecked after the request.
Pending outcomes at any generation, incomplete outbox coverage, unresolved
execution tails, other holds, or unknown evidence keep the retained stop. The
probe never reads or consumes steering inputs. This does not apply to the
fresh-seed canonical held-source refusal or to stops after execution.

A qualifying cancellation uses the normal worker terminal-report path and keeps
the retained source and custody holds; it grants no source cleanup permission.
The new API applies the pending cancel inputs in the same transaction as that
terminal transition. During a mixed-version rollout, an old API can accept the
terminal report without applying the cancel input: that row remains inert on
the terminal run. An old API's ownership response omits the new signal, so the
worker keeps the retained stop instead of cancelling. A timeout or failed probe
also leaves the cancel pending. Unrelated pending worker outcomes still require
the existing explicit-discard confirmation.

On a continuation whose record carries a settlement (not on the re-park path),
the fresh worker logs `predecessor cooperative settlement verified` or
`unverified` for diagnosis only; neither releases custody. A new run of the same
issue on that worker, meeting another flight's unconfirmed source end, now stops
without failing until the requeue cap, then ends in `worker_requeue_exhausted`
(or `failed` per the existing exhaustion rule). A crash after the park was
accepted but before the worker finished tearing down can leave no record;
the eligible #3644 restore route now applies instead of an unconditional
terminal outcome.

A successor that meets a terminal owner whose completed source is not yet retired
(#3645) takes the same kind of stop. The owner's journal carries a
completion-source fence, so the worker retires it through the certified completion
chain rather than clearing it. When that retirement is pending (a busy capture
cycle or authority lock, a failed preflight, a live owner tail), uncertain, or the
journal has retained sources and authority finds the fence's source or a slot for
the path, the claim stops without a terminal report and the
owner's source is left intact; the claim is requeued up to `RUN_MAX_REQUEUES`. A
seed that meets a slot still `retiring` (a retirement interrupted before the claim
arrived) is the same stop, as is an I/O error while the retirement is prepared or a
coordinator that cannot classify a journal with retained sources. An authority
refusal, a cancel or shutdown, or a spent maintenance budget during that
preparation is not this stop: it ends the claim as it did before. A
journal that changes under the call re-admits at most twice per claim, and the
third is the same stop. The stop leaves the claim's own custody hold open, so at
the cap the run parks `recovery_wait` with `worker_requeue_exhausted` for an owner
Resume or Cancel. Every claim on this path opens its own custody hold and the stop leaves it open, so at
the default cap of 3, when the server accepted the initial `running` report,
this stop loop accrues at most 1 + `RUN_MAX_REQUEUES` (4) open holds per exhaustion episode, below the default
`custody_hold_limit` of 8; those holds count toward the owner's admission units (a run's generations on one original worker are one unit), so several exhausted runs can hold the owner's new claims
queued until those holds are discarded or released (Resume and Cancel leave them open). A retained-sources journal
where authority finds neither a record carrying the fence nor a slot for the path
(a classify `not_completion`) still takes the unchanged detach. In retire mode, a
source that is positively invalid or unsupported keeps the outward refusal; for a
journal with retained sources those outcomes are retained stops instead
(`completion_unverified` / `published_source_retained`). A same-process Codex owner without a live disposal witness, a
permanently failing preflight, or a valid fenced source with retained sources
stays retained until exhaustion, then owner-held. See
[ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md) for the lock
order and outcomes.

The requeue-budget bound does not cover a claim whose initial `running` report
was not applied: claimed-never-started resets can repeat without charging that
budget and accumulate more holds (tracked in
[issue #3859](https://github.com/vtmocanu/uzi/issues/3859)).

Workers built before this change reject the new `memoryPark` journal record and
fail closed on it: they refuse to attach, recover or discard that source. Roll
workers back only after memory-parked runs are resolved. See the
[ADR-2396 amendment](../adr/2396-worker-memory-guard.md#amendment-2026-10-30-cooperative-memory-source-settlement-issue-3638).

Credential changes, Codex account changes, budget extension, approval,
follow-up and pause do not release a held memory episode. Extending a timed
run can supply budget for a subsequent owner Resume, but does not itself
queue the run. An available archive does not automatically release this
hold's retained custody. After discarded/released precedence, an OPEN hold at
`recovery_wait` for `worker_memory_pressure`,
`worker_requeue_exhausted`, `retained_recovery_exhausted` (timed or held),
`retained_recovery_adoption_failed`, or `retained_continuation_unwitnessed`,
reports `needs_action` when its latest capture failed,
otherwise `source_only`, before available unguarded archives or capture progress.
Other custody attention decisions retain their existing ordering.

The worker attempts preservation using its existing recovery path. Under the
**slice A contract (Refs #2852) (AI-synced 2026-10-18)**, Codex credential-free capture keeps
execution closed through capture and settlement of the supervised capture processes,
including credential-free recovery and retained-source capture. Clean cooperative
normal checkpoint stops (#3132) do not replace capture's intentional poison.
A normal checkpoint refuses an already poisoned or disposed registry before queue
side effects; a previously queued checkpoint that later expires preserves that
state's capture revision and active or completed evidence. Capture still waits for
full supervised-child settlement; healthy queue expiry still fails closed, without
extending the deadline. (AI-synced 2026-10-18)
Setup, auth and
executor-owned summary cleanup stay joined even after authority or summary delivery
expires; unconfirmed cleanup blocks capture and credential continuation. If a
healthy checkpoint fully stopped and cleaned up the prior Codex execution, then
initial credential release for its replacement exhausts, credential-free preservation
can still proceed after fresh settlement within the original deadline. This grants
no model or credential authority and does not change source retention. Local capture
moves capturable work from the source clone into a verified capture in the durable
worker bare; blanket refusal would strand that work in the source.
Older Docker layouts could lose source work on pod replacement; migrated hosted
workers keep the source on a PVC ([ADR-3153](../adr/3153-runner-shared-pvc-subpath.md)).
Neither layout nor capture authorizes source deletion or guarantees a latest-work
archive. After an accepted owner pause, later source checks require fresh capture authority. If that proof
refuses, the exact parked source, session, journal and custody remain retained;
an uncertain acknowledgment starts neither recapture nor another pause attempt.
A bounded observation can return while memory capture or its cleanup remains
unfinished. The worker keeps that run reserved and its local source held until
the original capture and cleanup actually settle. A same-run duplicate on that
runner waits, and local maintenance refuses entry while the reservation remains.
If cleanup never settles, the reservation can remain indefinitely, reducing
available capacity; occurrence rates and capacity cost are unknown. Command
authority still expires at the original deadline. An uncertain acknowledgment
does not start another capture, establish success or release custody; late
acknowledgments retain the existing isolation from a successor attempt.
An eligible retained source can be checked before the new model session starts,
using a temporary worker-internal binding to that exact source. Existing live-owner
conflicts and clone proof/reproof still apply; missing or invalid binding refuses
the scoped proof and retains custody. This grants no source deletion authority.
See [pre-start binding](../adr/1783-run-quiescence-and-attempt-clone-paths.md#invariants-future-code-must-respect)
(Refs #2852) (AI-synced 2026-10-18).
Retained recovery first holds a separate scope for predecessor quiescence, then
releases it before #3059's independently supervised retained-object permission
normalization. That normalization and credentialed clone refresh (`ensureClone`)
remain outside A's Git-only capture scope. A later held scope covers resumed-tip
verification, direct publication or capture through `recordRecoveryCapture`.
This integration adds no capture allowlist exception. (AI-synced 2026-10-18)
Retained-source capture ends at its durable capture record; creating a fresh
successor from that bare pin follows outside the held capture, without reading
old clone bytes. **Slice B (Refs #2852) (AI-synced 2026-10-23)** now keeps
registered-root process exclusion across Codex wall park, completion hold and
ordinary recovery: from before the first source operation through local verification,
optional publication and source-dependent settlement. Recovery with `terminalDisk`
reuses its held proof rather than acquiring another scope.

The original episode allows 180 seconds total, with 120 seconds for healthy capture
and 60 seconds reserved for fallback. Public wall/hold waiting starts that clock
before the sink gate; parent deadlines can shorten it. Retry, deferral and cleanup
do not renew authority. Owned cleanup stays joined even if it finishes later, but
expiry permits no new sensitive work. After the primary scope joins, A's
`observed_empty` fallback can preserve locally without refresh, PAT or overlay.
Wall/hold fallback is local-only; recovery can use its existing join-token publish.
Verified local work survives optional publication failure without recapture.
Refused or exhausted proof keeps the exact source, session and inventory; it
establishes neither a verified head nor an acknowledgment. Cancellation, claim
fencing and shutdown revocation grant no fallback. Ordinary Codex capture stops
when shutdown revokes authority; the typed #3109 graceful checkpoint stays separate.
See [the canonical A/B contract](../adr/1783-run-quiescence-and-attempt-clone-paths.md#invariants-future-code-must-respect)
for scope and deadline internals. This adds no fresh park secret scan; remembered
findings and the pack guard keep their existing rules.

**Subsequent C (Refs #2852) (AI-synced 2026-10-24)** defers Codex
release-dependent coverage until disposal of the exact executor/facade.
Skipped, incomplete or swapped proof retains clone, journal, inventory and paired
skills, logging `codex terminal disposal unproven; retaining runner clone`.
The revocable witness is checked through retirement; a cleared registry is not proof.
Settlement inside A/B defers the request without reacquiring either safety queue;
post-disposal source reads are inert and hardened.
Current-process completion sources bind exact executor/facade in memory before
durable bind. KnownCodex missing/non-disposed/swapped proof retains before inventory
and never uses legacy fallback; knownClaude stays unchanged. Owner decision
2026-10-24 narrowed R1857-02(e) to current-process sources; since 2026-10-27
(#3404) a persisted completion source is released after a restart only on
durable authority and is otherwise retained, for both harnesses (see
[Completed sources after a worker restart](#completed-sources-after-a-worker-restart)).
Registered-root capture exclusion does not exclude daemon or sibling writers,
accepted-but-invisible creates (#1860), or Claude terminal residuals; per-attempt
cgroup proof (#1862) remains unshipped. Automatic reclaim remains disabled (#1858;
verified-epoch attempt deletion under PRD #3431 is selector-gated, default off;
scratch reclaim is independently requested by default, see [Verified-epoch reclaim](#verified-epoch-reclaim-prd-3431)),
and custody SETTLE and physical CLEANUP remain separate (#2746).
Failed or uncertain capture keeps local source custody; there is no archive or
latest-work guarantee, and loss of that worker's retained storage can lose
uncaptured work. Confirmed drain, a resolved outcome and fresh usage below
the quiet threshold for the configured dwell are required before another
intervention/retry. Transport retries do not provide an exactly-once
delivery guarantee.

Source boundaries: [captured-context reconciliation](../agent/src/runner.ts),
[memory reservation and outcomes](../api/internal/workersvc/memory.go),
[owner Resume](../api/internal/store/queries/memory.sql) and
[custody release](../api/internal/store/queries/recovery.sql). Automatic and
credential-driven promotion exclude this cause in the
[runtime queries](../api/internal/store/queries/runtime.sql).

## Completion publication holds

An interlocked issue run can hold before push when a non-closing delivery
contains a commit message that closes its source issue, or when its current
completion projection cannot be confirmed. The feed names up to five
offending SHAs and a remaining count, or reports unreadable messages without
a SHA. Unknown projection uses fixed copy without commit content.

1. When no offending commit is reachable from published history, on a
   declared or owner-partial run without Stop, use
   `uzi run decide <id> --continue --guidance "<text>"`. Name the SHAs and
   ask the lead to reword its own unpublished commits. The worker does not
   rewrite history or force-push. Published history is the run branch as it
   exists on the forge and any [published checkpoint ref](#published-checkpoint-refs),
   not the local candidate; mid-run checkpoints count. Check each offending
   SHA with `git merge-base --is-ancestor <sha> <published tip>` in a full
   (non-shallow) clone holding both commits: exit 0 means published; exit 1
   means unpublished only when the history is complete; an error or
   unavailable history means unknown, so treat it as published. When the
   feed shows a remaining count, the listed SHAs alone cannot settle this:
   check every commit in the default-branch..candidate range or cancel.
2. For an offending commit reachable from published history, a Stop
   directive, or a hold that returns after a reword, cancel and manually
   deliver the preserved work with corrected messages through the recovery
   paths on this page. Continue cannot clear such a hold, because finalize
   re-parents published checkpoint floors into the push candidate and the
   push-time rescan refuses the same commit again. Stop resumes into
   finalization without another lead turn. Partial and accept decisions
   cannot repair commit history.
3. Check the available recovery evidence before replacing the worker.
   Pre-push holds skip remote checkpoint publication. If bounded capture
   exhausts, a degraded hold can record an empty head and retain the clone
   and session without a verified recovery copy. Latest work may exist only
   on that worker; an older archive does not prove it contains that work.

An accepted or ambiguous hold does not produce a failed terminal report;
a definitive hold refusal can fail. An uncertain completion-attempt report
still proceeds to the hold; stale claim ownership stops the flight while
retaining its source. See [Completion holds](run-completion-hold.md) for scope
decisions, plain-resume refusal and version limits.

## Credential-switch holds

The Claude flow below retains its legacy compatibility rules; see
[ADR-1247](../adr/1247-per-run-token-selection.md). Codex has a separate
[live owner switch](codex-credentials.md#switching-a-live-run), with no
release/reclaim fallback. Unproven teardown keeps settling/unsettled custody;
an uncertain apply uses the plain owner pause described below. Parked Codex
runs cannot use set-token to select a replacement.

When you switch the token of a Claude run that still carries retained recovery work
([Anthropic tokens](anthropic-token.md#where-you-can-pick-it)), the worker
first proves the run's own processes stopped before it reports the switch:
a guarded command settle, a kill of the agent's process tree, a reap of
processes attributed to the run's HOME, and a quiescence check, all within a
bounded allowance. If that is proven, the switch releases as usual. If it is
not, the run is held for you. The hold is `paused` and keeps the run's work
and custody on that worker:

- **`credential_switch_settling`**: the worker is still finishing its own
  operations: the Claude guarded-lane disposal and dependency
  install, joined without starting or killing anything.
  While the holding worker is live and still the same registration, **Resume**
  and `uzi run set-token` are refused with a 409 ("the worker is still
  finishing its own operations for this run; try Resume again shortly, or
  Cancel the run"); the refusal lifts on the worker's acknowledgement, a stale
  heartbeat, the worker's removal or its re-registration. **Cancel** always
  works. The CLI shows `credential switch settling`, the web shows
  **settling: token switch** (Resume and Switch token stay enabled and show
  the refusal inline).
- **`credential_switch_unsettled`**: the worker has acknowledged that its own
  operations joined and the run is held for you. The acknowledgement does not
  prove the run's processes stopped. The CLI shows `credential switch unsettled`, the web shows
  **held: token switch**. **Resume** requeues the run on the token you chose
  (the same worker is preferred); `uzi run set-token` saves a token and
  resumes. **Cancel** ends the run. The owner feed message names only a fixed
  survivor class (`worker_child`, `unreadable`, `restarted`, `kill_failed`, or
  `unverified`, `settle unconfirmed`, `deadline`), never a pid; the worker log
  keeps the sanitized detail, which can include pids.

Settling lifts only on the worker's acknowledgement (fenced on the worker,
run, claim generation and registration nonce), the worker's heartbeat going
stale, the worker's removal, or the worker re-registering. Elapsed time never
lifts it. Resuming after a lift does not skip any check: the next claim still
runs its fail-closed predecessor quiescence proof, and a survivor that stays
unverified still ends the run `worker_residue_blocked` with custody kept.

This does not cover every switch on a retained run. The worker stops non-terminal
without requesting a hold when the API lacks the `credential_switch_hold` protocol
feature or the retained flight's ownership reads `awaiting_*`. A refused hold report
also stops the flight without a hold.

If a hold report stays unconfirmed (for a v1 report, after one retry and an
ownership read; an in-place report retries transient failures on a capped backoff
until it is confirmed, refused, the claim goes stale or a lifecycle stop arrives,
and any other failure ends it unconfirmed at once), the hold
may already exist on the server. After its own operations join, the worker still
sends the fenced settlement acknowledgement, with bounded heartbeat retries if
delivery is uncertain. If the hold never applied, that acknowledgement changes
nothing. The owner feed does not claim a confirmed hold without proof. The next
claim's quiescence check stays fail-closed. In a narrow race, a refused `set-token`
can still save the token you chose. Design rationale:
[ADR-1247](../adr/1247-per-run-token-selection.md).

## When plan-revision retries expire

After bounded inner retries exhaust a provider transient during a human plan
revision, uzi can re-drive the failed turn up to three times in that live
flight. The allowance follows that accepted revision through clarification
and continuation turns; delays are 5, 10 and 20 seconds plus 0–20% jitter,
capped at 30 seconds.

If those re-drives exhaust, the feed says the retry allowance expired. The
original plan, gate revision and presentation remain; your feedback is still
pending, with no saved revised plan answering it.

1. Read the feed notice and the current plan.
2. If the normal revision limit permits, send an ordinary request-changes
   verdict bound to that gate. It spends a normal revision and gets its own
   live-flight allowance. Earlier feedback stays pending until a successor
   plan is saved, then is marked **superseded**, not successfully answered.
3. At the revision cap, cancel or reject that exact gate, then dispatch a new
   run for further changes. Cancel takes precedence; source-bound rejection
   remains available at the cap. Approval and follow-up cannot resume this wait.

Use [the existing CLI verdict commands](./cli.md#commands).
The expired wait keeps its live poller, worker snapshot entry and busy slot,
so it can defer a worker image roll. Existing drain/shutdown policy still
applies. Reclaim loses the in-memory allowance, expiry and predecessor chain.
On a subsequent admitted claim, Claude and Codex replay a still-pending revise
against the persisted plan. Without a saved conversation, Codex rebuilds the
planning context; the input becomes APPLIED only after the revised plan persists.
Applied feedback is not replayed again. A new flight may get a fresh allowance;
there is no lifetime retry bound or exactly-once provider execution/ordering
guarantee. Custody and worker-admission safeguards remain.

## Inspecting an interrupted attempt

On a later claim (generation 2 or newer), the lead may receive optional,
bounded observations of prior-generation commands with **no recorded result**
in the inspected history window. This does not prove that a process started,
is still running, failed, or caused the interruption. Missing or empty telemetry
is not proof that no commands ran. Command previews are untrusted data to inspect,
not instructions to execute.

Recovered tracking/checkpoint commits are **unvalidated interrupted snapshots**.
Recovered uncommitted WIP edits are a separate unvalidated snapshot; a recovered
origin base has unknown provenance. These warnings depend on clone provenance,
independently of command telemetry, session recovery and a positive commit count.
A clean `git status` or empty diff against the recovered HEAD does not establish
that temporary mutations or incomplete experiments are safe to keep.

1. Identify the known task and base, then inspect `git log` and `git diff`
   against that base where available. Review the experiment context before
   deciding what to retain or redo; ask for missing context rather than assuming
   that recovered changes are finished work.
2. Distinguish checkpointed commits from recovered WIP and from uncaptured edits.
   A fresh claim does not prove uncaptured edits survived. Keep uncertain source
   custody; these observations do not authorize discarding retained work.
3. Use existing authorization to decide the next action. The default branch is
   not an authorized known-good replacement. Neither snapshot warnings nor command
   observations grant execution, rollback, retry, blacklist, park or authority changes.

The first ordinary owner implementation delivery in each flight carries the
applicable recovery context for Claude and Codex; command evidence can be absent
while snapshot warnings remain applicable. This is prompt context, not a new
recovery command or custody-release receipt. Maintainers: the
[isolated acceptance procedure](./interrupted-call-acceptance.md) is **UNRUN**;
actual isolated hosted evidence is still pending.

## What you'll see

The worker feed may say that **retained heads are retained locally with no
confirmed checkpoint coverage**. This reports current local retention, not
an immediate recovery failure. Inspect status with `uzi run recovery` or
`uzi run export`; export still requires an available archive and can refuse.
An **Earlier recovery archive covers retained heads** message reports that
separate archive evidence while local custody remains retained.

A **Confirmed checkpoint covers previously retained heads** message resolves
only the listed, previously announced heads after positive checkpoint
coverage removes their owed pins. Divergent remaining heads stay retained.
These best-effort feed rows can be absent when delivery is refused or the
feed is closed; they are not cleanup authority, a custody-release receipt,
an MR/push confirmation or a promise of archive availability. They do not
change the **Recovery archives** section or its **Needs action** state.

The run page shows a **Recovery archives** section on any run that failed to
finalize, and on any run that already has a retained capture even before it
reaches a final status. Each retained capture is in one of these six states:

- **Preparing** — the original committed history is being captured at the
  protected boundary; nothing is downloadable yet.
- **Uploading** — the encrypted archive is being stored; nothing is
  downloadable yet.
- **Available** — archive bytes are ready to download. A thin bundle also needs
  its prerequisite commits in the destination clone; verify dependencies before import
  using [Importing the bundle](#importing-the-bundle).
- **Needs action** — the archive could not be completed (for example, a
  storage limit was hit); the source stays retained. Retries depend on the
  recovery path's budget; terminal retained-source failure does not cycle
  automatically or offer Resume.
- **Expired** — uzi purged the bytes, either when the ready download window passed or
  early, after proving the archive redundant with your published branch (see
  [Early expiry of a published archive](#early-expiry-of-a-published-archive)). The
  record stays for audit and no longer counts toward the per-owner capture limit.
- **Discarded** — the archive was explicitly discarded and its bytes deleted.

When a run has **no** retained captures at all, the section reports one of
three whole-section conditions instead of a per-capture state:

- **Preparing** — recovery is armed and a custody hold is open, but no
  capture has been registered yet (the archive is still being produced).
- **Unsupported / legacy** — the run predates durable recovery (an old
  worker or server never captured anything for it).
- **Unavailable source** — recovery was armed but nothing needed capturing,
  or the source could not be preserved.

### Failed runs that need landing

A run can finish every milestone and pass every gate, and still end up
`failed` — because the worker could not publish its branch. That happens
for a handful of reasons: a workflow-scoped file the bot can't push, a
base-alignment conflict against a moving default branch, a push blocked by
secret-scanning, or a rewritten published history. In every one of those
cases the committed work itself is usually still intact, and uzi labels the
run **needs landing** instead of a plain failure, so it's obvious a human
can land it by hand. It still counts as a failure in your run stats — the
factory didn't publish anything — the label just tells you the work is not
lost.

Where the work actually is depends on what got captured for that run: a
preserved diff, shown inline on the run page (or via `uzi run get <run-id>
--field preserved_patch`), or a recovery archive you can download — see
[Downloading an archive](#downloading-an-archive) below, or `uzi run export
<run-id> --output <path>`. When a run needs landing but neither a preserved
diff nor an available archive exists yet, uzi reports it as
**unrecoverable** instead: the same underlying cause, but nothing left to
hand a human.

A third place to look on a terminal run is its **held ref**: when uzi could
publish the run's work to your forge, the run page shows a **Held work** panel
and `uzi run held <run-id>` lists the ref. See
[Publishing terminal held work](#publishing-terminal-held-work).

Every download surface warns that the original may contain secrets: review
it before publishing anywhere, and if it exposed a real credential, revoke
and rotate it and remove it from the affected history — deleting the
archive alone does not undo that exposure.

## Retained-source failure and local proof

A claim discovers retained source before forge refresh or disk preflight
and recovers it within that claim. Its source-bound durable budget reserves at most **3 total
iterations**, blocked and nonblocked together. Each positively verified claim gets
one **five-minute deadline window**, starting at its first reservation. The first
window is fenced by the acquired server claim and charged before ownership probes.
Renewing an existing episode requires a fresh ownership proof; a lost claim leaves
that predecessor episode unchanged. A transient renewal-proof failure also leaves
the episode untouched and stops the flight without a terminal report; ordinary
bounded missing-flight requeue governs the next attempt. First-window and
same-window ownership outages still spend the charged recovery budget. Retries
and process recreation within that claim preserve the window. A later verified
claim renews only the deadline, retaining the cumulative count, source attribution
and exponential retry cap of 16 times the base delay. A legacy episode without a
claim fence binds once to a positively verified claim; its old claim identity is
never inferred. Already-blocked episodes retain their original reason except for
the `budget_exhausted` and owner-authorized `adoption_failed` renewals below.
A trusted, successfully settled real model turn resets the
reservation count. Owner Resume of `worker_requeue_exhausted` and bounded
`retained_recovery_exhausted` retries can also renew: a fresh generation and
higher derived episode charge one of three reservations in a new five-minute
window and clear only `budget_exhausted`. The default three timed parks are
followed by an owner hold; Resume preserves that count. A window refused
only for data-volume capacity is held for the owner without consuming a counted retained park.
Timer promotion resets
the run wall, while manual Resume preserves remaining wall budget and may need
an owner extension. Other requeues, disk retries, memory-pressure Resume or a
new claim alone do not renew. See
[Retained recovery exhausted](./run-recovery-wait.md#retained-recovery-exhausted)
and the [ADR-1197 #3495 amendment](../adr/1197-transient-recovery-park.md#amendment-2026-10-26-3495-bounded-retained-recovery-parks).
Recovery adopts work on a fresh attempt path and model
session even on an unwired worker; ordinary unwired keys that never entered
retained recovery keep same-path continuity.

A confirmed `adoption_failed` blocker can instead hold at `recovery_wait` /
`retained_recovery_adoption_failed` for owner Resume or Cancel, with no timer.
A temporary API connection failure of the ownership check after the successor
is verified is retried in place first; see
[Retained recovery adoption failed](run-recovery-wait.md#retained-recovery-adoption-failed).
When the refusal confirms the retained source still descends from a secret-scan-flagged
commit (and the API advertised `recovery_detail_adoption_refusal_v1`), the run carries
`recovery_wait_detail` `secret_remediation_active` and owner
Resume is refused (409, no claim, no generation, no audit row, no custody released):
export an available archive (`uzi run export <id> --output <path>`, which may omit later
work kept on the worker) or have an operator recover from retained worker storage (see
the failed source-only paragraph below). Before Cancel, check that the exported archive
or the operator recovery contains the work you need. Cancel ends the run. After Cancel,
remove every flagged value from the recovered work locally, including from every
unpublished commit that would be pushed (not just the working tree), and verify the
resulting history no longer contains any of them before publishing. Then continue from the clean
result: push the cleaned branch, or start a new run. A new run for the same issue is
refused while the held run is open. `remediation_proof_unknown` means
the proof could not be verified and a retry may help.
On those two details the run owner's single-run read also carries the reason class
(`recovery_wait_reason`) and, for a finding, one redacted record of the detector and the
commit (`recovery_wait_finding`); never a path or a value. It is stored after the park
is acknowledged, so it can lag the park or be missing, and every surface then shows a
fixed fallback line. It decides nothing: Resume and its refusal still read only
`recovery_wait_detail`. See
[What held the adoption](run-recovery-wait.md#retained-recovery-adoption-failed).
A retained continuation whose `running` report the server refuses, and whose
flight departed or showed presence without a witnessed departure, is charged
against the requeue budget or held at `retained_continuation_unwitnessed`
instead of being reset uncharged; see
[Unwitnessed continuation hold](run-recovery-wait.md#unwitnessed-continuation-hold).
A fresh owned claim and a new raw owner grant charge one reservation in a new
three-iteration/five-minute window; a higher derived episode alone cannot renew
adoption. Without a new grant it reholds without capture or model execution;
repeated adoption failure reholds. Quiescence and verification before model
execution remain required, including an exact `ready-for-model` handoff. See
[Retained recovery adoption failed](./run-recovery-wait.md#retained-recovery-adoption-failed)
and the [ADR-1197 #3527 amendment](../adr/1197-transient-recovery-park.md#amendment-2026-10-27-3527-owner-held-retained-adoption-retry).

An owner **Pause now** delivered while a retained re-claim is recovering
(`recoverRetainedClaim`, before any model turn) is only recorded, like a pause
pending at claim time; it no longer stops recovery. A successful park spends
no requeue; a refused park (`pause_failed`) still leaves the run for the normal
requeue path. When
recovery returns and no stronger control (cancel, credential switch, wall,
fence, worker shutdown) is pending, the run parks through the ordinary
checkpoint-first owner pause, before any planning turn or provider call. If
recovery fails or holds first, that outcome wins and a `recovery_wait` hold
leaves the request pending. A publication-only retained claim keeps its
immediate stop. When recovery is stopped, the worker's HOME-preservation log
says "retained recovery stopped" (naming a pending owner pause) instead of
"run interrupted by worker shutdown". See the
[ADR-1190 #3995 amendment](../adr/1190-run-pause-invariants.md#amendment-2026-11-06--3995-owner-pause-during-retained-recovery).

Other permanent blockers, or exhaustion without both durable journal confirmation
and API support, end the run **failed** with custody kept,
without automatic reclaim or failed-run Resume. The reason names the
blocker: missing source, invalid clock, preservation failure, unsupported or
unproven adoption recovery,
missing or unverifiable needed prerequisites, or a fallback still oversized.
`worker_residue_blocked` identifies an actual quiescence failure, not an
archive or prerequisite failure. Transient capture, forge and disk failures
spend the same reservation budget. These bounds are separate from healthy
provider/empty-turn parks and the owner worker-recovery-exhaustion hold.

Before seeding a fresh attempt, the worker also checks that the data volume has
room for it. When current or projected usage would reach the disk hard-stop
threshold, it refuses the seed, keeps the predecessor work and custody, and
posts a feed message beginning "retained recovery deferred:" with the observed
usage (and the projected usage when it was computed). The refusal is not a disk
park and spends one of the same three reservations; the worker runs one reclaim
pass and re-checks before refusing. If the volume stays full, the iterations end
in the existing retained-recovery park, whose automatic retries stop for owner
Resume once the retained-park allowance is spent, or at once, uncounted, when
every reservation in the window was refused for data volume capacity. The
projection is an estimate and applies only when the API supports both the disk
and retained-recovery park causes. The check has no off switch: setting
`UZI_DISK_HARD_STOP_ENABLED=false` disables the hard governor's stops but not
this admission check, which uses the same effective hard threshold either way.

A verified thin bundle within the cap, with its needed prerequisites locally
available and verified, permits local adoption and model execution even
when remote publication is unknown. Nonempty prerequisites alone do not
block it. Local verification reads reachable history and checks object hashes.
Decoded history above the worker's configured cap (default **8 GiB**, or
8589934592 bytes) fails closed with work and custody retained, even when the
thin archive is below 64 MiB. Verification covers the full reachable history,
including prerequisite history, and refuses missing or corrupt objects.
`uzi run recovery` and the worker log show the recorded blocker. Local proof does not establish independent recovery
or remote durability and does not release custody: predecessor sources, pins, journals
and descriptors remain until the existing verified final disposition or
explicit discard. The guarded prerequisite-free archive/empty-inventory
release conditions below remain unchanged; the pinned-closure release is a
separate API proof.

The configured budget counts delivered object contents cumulatively within a
recovery operation. Successfully verified objects are cached per bare identity
within that operation; only uncached objects are hashed and charged. Nested
operations share the cache and delivered-byte counter. Every check still walks
the complete closure and checks object presence, type and size. The operation-wide
cache entry bound leaves overflow objects uncached and fully verified. A fresh
operation starts empty. Reuse assumes immutable worker-owned object storage;
corruption, replaced loose objects or pack files, or an added alternate object
store can escape later hashing within unchanged directory identities and matching
cached type/size metadata. The user explicitly accepted this additional risk on
2026-10-14. Object contents stream through a pipe
chunk and bounded header, without content buffers proportional to the cap.
Metadata listings retain the existing 64 MiB output cap (`GIT_MAX_BUFFER`);
object arrays remain bounded by that listing. The delivered-byte cap is **not a
RAM limit** and does **not** bound Git-internal delta decompression memory. The
deadline limits duration, and the shared worker cgroup does not isolate this
verifier from sibling runs. The resulting residual resource-exhaustion risk
remains deferred scope, as authorized by the human review on 2026-10-09 (#2512).

Operators can set `UZI_RECOVERY_DECODED_LIMIT_BYTES` at worker startup; see
[Recovery decoded-history limit](./configuration.md#recovery-decoded-history-limit).
The blocker shows exact cap bytes, plus GiB for caps of at least 1 GiB. A
previously blocked journal remains blocked after restart or a cap increase:
its reason reports previous decoded verification exhaustion, the current cap,
and that the prior cap was not recorded. This changes neither the 64 MiB
encoded archive cap nor archive storage quotas. Per-operation object
deduplication does not exclude any reachable history from the walk. Cancellation and existing deadlines still apply.

A healthy run with an unknown publish outcome continues in the same claim
generation, retaining its tip, owed roots and publication time gate.
Confirmed durability requires positive proof. External restarts require a
genuinely fenced successor; loss of local storage can still lose work.

For a failed source-only run, an operator must recover from retained worker
storage. `uzi run export` still requires a manifest-bound available archive;
there is no new source download API or failed-run Resume. Downgrade during
pending recovery is unsupported because older workers may drop recovery
fields. See [bounded retained-source recovery](./run-recovery-wait.md#bounded-retained-source-recovery).

## Downloading an archive

From the run page, click **Export archive** once a capture shows
**Available**. From the CLI:

```sh
uzi run export <run-id> --output ./recovered.bundle
```

- **Owner-only.** You can export only your own runs; an admin viewing
  someone else's run is refused. The download talks to the API directly, so
  it works even if the worker that ran the job no longer exists.
- **Explicit capture choice.** A run can retain more than one archive. With
  exactly one `available` capture, export uses it; with more than one, it
  refuses to guess and lists every capture's id and state so you can pick
  with `--capture <id>`.
- **Byte-verified and atomic.** The byte count and checksum are verified against
  the server's manifest before the file is written, and the destination is
  never overwritten (an existing file or symlink there is refused).
- **No partial files.** An interrupted, corrupt, or expired download exits
  nonzero and leaves nothing at the destination.

See [the CLI reference](cli.md#recovering-unpublished-work-uzi-run-export)
for the full flag and exit-code contract.

## Importing the bundle

A downloaded archive is a real Git bundle with a dedicated
`refs/heads/recovered-source` ref. A thin bundle requires its declared
prerequisites in the destination clone; use the [confirmed-pin procedure](#restoring-with-a-confirmed-pin)
when those commits are missing. For a clone that already has the prerequisites:

```sh
(
  set -eu
  git clone '<your-forge-repo-url>' 'recovered-repo'
  cd 'recovered-repo'
  git bundle verify '../recovered.bundle'
  git fetch '../recovered.bundle' 'refs/heads/recovered-source:refs/heads/recovered-source'
  git rev-parse 'refs/heads/recovered-source'
)
```

Run verification inside the destination clone **before importing or discarding
retained source**. Every required prerequisite commit must already exist in that
clone. The download's byte count and checksum verify the file against its
manifest; they do not prove that those external commits are available. If
verification fails because dependencies are missing (for example after a forge
history rewrite), keep custody and recover the missing history from retained
source before importing. Do not discard the source on the strength of a checksum.

Inventory-guarded capture tries a self-contained bundle first. Only a size-cap
refusal permits a thin fallback using the exact worker-bare cached default-branch
tip and **all** its merge bases with the captured source. If a merge base equals
the source H, it excludes H's verified parents instead so H remains in the
bundle; a root H has no useful boundary and keeps the self-contained/oversized
outcome. This needs no forge PAT
and makes no fresh public-availability guarantee. The prerequisite list records
the dependencies actually written in the bundle header. Legacy capture using a
fresh verified forge tip is unchanged; restart and quarantine capture without the
explicit guarded fallback option stays self-contained. The thin fallback obeys
the same byte cap as self-contained capture. Historical oversized
captures are not automatically reproduced. Original commits retain identical
commit ids, parent relationships, trees, and binary contents.

For an inventory-guarded capture, `recovered-source` can be a **synthetic
aggregate**, with the current source tree and the retained divergent heads
in its ancestry. It is not necessarily an original agent commit, and its
tree does not combine the contents of those divergent heads. Inspect the
ancestor history and **every original root**, not just the aggregate tree, then
check out each exact original SHA you need:

```sh
git log --graph --oneline 'recovered-source'
git show '<original-sha>'
git checkout -b 'recovered-original' '<original-sha>'
```

The worker's retained-head feed notices and recovery journal identify the
original roots; feed labels may abbreviate SHAs, so resolve them against the
imported history. The server receipt identifies the selected archive and
its `coverage_digest`; it does not provide a new server-side root list or
prove Git ancestry. Preserve the downloaded bundle while reviewing which
original head to land.

## Prerequisite pins: lifecycle and custody release

C1b (#3591) implements the API pin lifecycle for qualifying new thin captures;
C2 (#3727) lets a pinned thin archive release custody (see
[Releasing custody on a pinned closure](#releasing-custody-on-a-pinned-closure)).
The API advertises `recovery_prerequisite_closure_v1` on register and heartbeat
responses only while `UZI_PREREQUISITE_CLOSURE_FORGES` contains `github`, the
closure FINAL port is wired and the per-worker admission limiter is wired (the one
predicate that also gates a closure-backed archive FINAL); it is computed per
response, never cached at boot. A `pinned` response alone does not release custody:
release needs the worker's thin archive FINAL and the API's fresh pin listing
below. Owner/CLI pin visibility reports persisted observations as described
below; it adds no release authority. The parent #2506 remains active. See
[ADR-3591](../adr/3591-prerequisite-closure.md) for the pin lifecycle and
[ADR-1296](../adr/1296-durable-run-recovery.md) (2026-11-01 amendment) for the
release boundary and its limits.

### When a pin can be created

Admission (S0) occurs in the upload transaction after verified bytes become
available. It requires an open inventory-guarded hold, a bound manifest with
1–64 prerequisites, the original authenticated uploading worker's registered
`recovery_prerequisite_closure_v1` capability, and the configured reviewed
forge strategy. Existing available receipts, upload retries and sweeps do not
backfill rows.

`UZI_PREREQUISITE_CLOSURE_FORGES` defaults to empty. Its parser accepts
comma-separated `github`, `gitlab`, and `forgejo` (trimmed, lowercased,
deduplicated; empty entries ignored); an unknown kind refuses API boot.
Syntax acceptance is not forge support: actual S0 admission currently requires
`github` and base URL `https://github.com` (trailing slashes normalized).
The reviewed E2 probe covered one GitHub credential/repository configuration;
GitHub Enterprise, other forges, rulesets and protected configurations need
their own reviewed probe before enablement. Local synthetic driver tests do
not establish live provider compatibility.

The API reads a fresh default-tip D from the same bounded advertisement that
proves the target ref absent, then positively proves **each declared**
prerequisite P is an ancestor of or equal to D. It creates
`refs/uzi-prereq/<capture-id>` at D, create-only, with no run-content pack.
D must remain compatible with the forge's workflow/policy checks at send time;
a workflow-tree change can cause refusal. There is no retry at a new D after
the durable invocation marker.

The marker freezes connection identity, forge kind, normalized base URL,
project ID, default branch and pin tip, against the immutable capture/hold,
checksum and prerequisite list. A changed binding grants no rebind or resend.
A matching read-back establishes `pinned`; explicit refusal plus confirmed
absence establishes `pin_refused`; ambiguity becomes `create_unknown`.
A crash after the marker can leave an unknown even if nothing was sent.

### What pinning proves

This is the conditional trusted-worker T1–T5 proof:

| Fact | Boundary |
|---|---|
| T1 | The trusted worker produces/verifies the bundle and records its actual header prerequisites. |
| T2 | The API checks byte length/checksum and binds the immutable manifest. It does not parse, apply or verify Git bundle contents. |
| T3 | The forge positively proves every declared P ancestor/equal to fresh D. Undeclared dependencies are outside that proof. |
| T4 | Create-only pinning and read-back observe the ref at frozen D. |
| T5 | Exact capture/hold binding and uzi's cleanup rules retain the pin while its archive is available. FINAL-time observation re-lists the pin before every release (see below); an external writer can still delete it later. |

A pin cannot repair an incorrect worker declaration. Native restore tests
include an omitted second prerequisite: the declared prerequisite is fetched,
but bundle verification/import still fails naming the omitted one. No
independent server bundle-validity or per-capture restore claim follows.

### Reading the owner's pin snapshot

The optional `prerequisite_closure` on owner capture metadata is a persisted
snapshot, not a fresh forge probe or release, cleanup or publication authority.
It carries `state`, optional bounded `reason`, `pin_ref`, optional `pin_tip`,
`absence_unconfirmed`, `cleanup_exhausted` and `updated_at`. The timestamp
records a row update, **not last verification**.

| Recorded state | Owner interpretation |
|---|---|
| `pending` | Protection not established; preparation may remain unresolved indefinitely. |
| `invoked` | Create invocation recorded; protection not established, outcome may remain unknown indefinitely. |
| `create_unknown` | Create outcome uncertain; no timeout establishes protection or absence. |
| `pinned` | Recorded protection is conditional on external refs surviving; `absence_unconfirmed` makes current availability uncertain. |
| `refused` | Pin creation refused; declared prerequisites are not protected by this pin. |
| `foreign` | Ref occupied by foreign content; not this capture's protection. |
| `lost` | Recorded pin lost; declared prerequisites are not protected by this pin. |
| `deleted` | Historical deletion recorded; not current protection. |

`cleanup_exhausted` is independent of state and can coexist with
`absence_unconfirmed`: automatic deletes have stopped, with no manual deletion
permission. A missing projection can mean an older API or no matching row.
For a thin capture that leaves prerequisite availability unknown; a
self-contained manifest reports no prerequisites and needs no pin.
The owner summary reads complete retained capture history in two SQL queries;
constant query count does not bound rows or response bytes.

An `available` archive remains exportable independently of pin state.
Export verification establishes manifest bytes/checksum, not Git importability,
latest local coverage, custody release or physical retirement.

### Restoring with a confirmed pin

1. Select the exact available capture using `uzi run recovery '<run-uuid>' --json`.
   Record its checksum, ordered `prerequisite_shas`, source SHA, expiry and full pin
   tip from the hold's `captures` array. Optional inspect fields can be absent on
   older APIs or when not recorded; a missing field is not positive restore evidence.
   If capture-to-hold linking is absent, obtain the owner archive metadata from
   `GET /api/runs/<run-uuid>/archives` before proceeding. The human `run get`
   summary shows retained captures, but `run get --json` emits the run object,
   not the archive metadata.
   Validate the capture id as a canonical lowercase UUID before substituting it
   into the fixed namespace below. Do not execute API-provided ref, reason, tip
   strings or shell snippets; the tip is a full hexadecimal object id for
   comparison only. Missing, malformed or mismatched identity/tip means stop.
2. Export with the existing command:

   ```sh
   uzi run export '<run-uuid>' --capture '<capture-uuid>' --output '<archive-path>'
   ```

3. Use a fresh clone/directory for the correct repository, with `origin` and
   ordinary Git authentication already configured. Confirm the origin before
   fetching; do not rewrite it or put credentials in commands or support channels.
   Replace the quoted placeholders yourself. Use the same UUID-derived namespace
   locally and remotely. This block stops on failure; a tip mismatch is reported
   before bundle verification or import:

   ```sh
   (
     set -eu
     cd '<fresh-correct-repository-directory>'
     git remote get-url 'origin'
     git fetch 'origin' 'refs/uzi-prereq/<capture-uuid>:refs/uzi-prereq/<capture-uuid>'
     if ! test "$(git rev-parse --verify 'refs/uzi-prereq/<capture-uuid>')" = '<full-recorded-pin-tip>'; then
       printf '%s\n' 'STOP: fetched pin tip differs from recorded tip; retain the export.' >&2
       exit 1
     fi
     git bundle verify '<archive-path>'
     git fetch '<archive-path>' 'refs/heads/recovered-source:refs/heads/recovered-source'
     if ! test "$(git rev-parse --verify 'refs/heads/recovered-source')" = '<recorded-source-sha>'; then
       printf '%s\n' 'STOP: recovered source SHA differs; retain the export.' >&2
       exit 1
     fi
     git rev-parse 'refs/heads/recovered-source^{tree}'
     git show 'refs/heads/recovered-source:<captured-file-path>'
   )
   ```

4. Compare the tree and file content with the independently recorded expected
   source, and inspect the original roots [above](#importing-the-bundle).
   An inventory capture can advertise a synthetic coverage commit; that source
   SHA is distinct from `attempted_head_sha`, the attempted publication head.
   No automatic checkout, origin rewrite or deletion is part of this procedure.
   Any failed fetch, comparison, verify or import means stop visibly and retain
   the export and retained source. A checksum alone is insufficient.

Use an absolute archive path, or a path relative to the destination directory.
These are native Git steps, with no new tool dependency or pin expiry command.

Local tests exercise public sweep → production broker → real HTTP Git backend:
after pinning D (a strict descendant of P), rewriting default history leaves a
fresh `--no-local` clone missing P; fetching the pin permits verify/import and
restores the exact source commit, tree and file. The no-pin control fails on P.
A rewrite before preparation is refused without marker/send. These fixtures use
fake persistence and native graph ancestry; separate LiveDB tests exercise
upload/manifest/state/locking behavior. They are not a new live forge probe.
The combined released-custody proof is described under
[Releasing custody on a pinned closure](#releasing-custody-on-a-pinned-closure).

The separate [local E5 owner measurement](../prds/done/2506-prerequisite-closure.md#c3-local-e5-measurement-2026-11-01-3728)
used owned native HTTP Git transport and full 2,405-commit input history, with a
tiny generated 26-byte source file: 507 archive bytes, 97,835,961 native
upload-pack response-body bytes and a 13.915937-second export-through-import
owner clock. This measures that fixture, not hosted GitHub latency, large changed
content, a C2 FINAL or parent release acceptance. Source/tree/file assertions,
setup costs and substitutions are recorded in the parent; E6 is still post-roll.

### Releasing custody on a pinned closure

A thin (prerequisite-carrying) inventory-guarded archive can release its
custody hold when its prerequisites are pinned and the API confirms the pin at
release time. Otherwise the hold stays protected exactly as before. Release
needs all of the following.

- **Knob and advertisement.** `UZI_PREREQUISITE_CLOSURE_FORGES` contains `github`
  and the API wires the closure FINAL port and the per-worker limiter (the
  advertisement predicate above). Only GitHub.com (`https://github.com`) is
  authorized; GitLab, Forgejo, GitHub Enterprise and other hosts are unprobed
  and are refused as `manifest_conflict`.
- **Worker.** The worker registers `recovery_prerequisite_closure_v1` and mints a
  thin archive FINAL only under a transient grant: the frozen path (which also
  serves park-observed records in `paused`, `recovery_wait` or `limit_wait`) can pass
  any of four grants, and the #2969 retained-claim caller passes only grants 1 and 4
  (it runs while the run still executes, so it captures without minting; the mint
  comes from the later frozen pass; that retained-claim path does not yet settle older
  generations' holds in production, see
  [Automatic settlement of an older held generation](#automatic-settlement-of-an-older-held-generation)):
  (1) a missing v2 metadata record; (2) a proven held-publication ineligibility;
  (3) a held-publication fallback in the same pass that the server explicitly
  refused (a 409, 413 or 422 with a bounded reason, a 200 `create_refused`, or a
  retained held-FINAL fallback reason) or that a deterministic local check refused
  (`secret_found`, `workflow_change`, `ci_config_guard`); or (4) a feature set
  naming the closure feature and neither held feature. It also needs an ordinary local origin, a
  verified local capture and a capture status whose closure is `pinned` and
  matches the capture's checksum and prerequisites. An unknown or transient
  result never grants a mint. A saved thin FINAL replays on its recorded MAC and
  bundle header, independent of the pin, capture expiry or the knob.
- **API.** Each FINAL runs an unlocked precheck, then admission, then one forge
  listing, then a locked release:
  1. The precheck applies every refusal that needs no forge call. A replay of
     an already committed release answers with the original ACK without forge I/O
     or admission.
  2. Admission charges one unit on the per-worker limiter (bucket
     `prereq-final-list|<worker>` on the proposal limiter, sized by
     `PROPOSAL_RATE_LIMIT_MAX` / `PROPOSAL_RATE_LIMIT_WINDOW`, default `20` per
     `1m`). It is a fixed window per API process and an admission is never
     refunded, even when the FINAL later fails. Replays and precheck refusals
     are not charged. The bound is at most the configured maximum per window
     per worker per API process (up to twice that across a window edge),
     multiplied by the number of API replicas. An admitted request costs at
     most two project reads (`GetProject`) and one `ls-remote` of
     `refs/uzi-prereq/<capture-id>` on github.com with the repository owner's
     stored token; it can stop before listing when under 3 seconds of the
     6-second budget remain or a newer reservation supersedes it.
  3. A short transaction reserves a fresh listing pass; the listing runs outside
     every transaction.
  4. A present pin at the recorded tip releases the hold under the full lock
     chain (worker, run, hold, capture, closure). Each locked step waits at most
     500 ms server-side and the whole request has a 6-second budget. The hold
     records `release_evidence = prerequisite_closure` and a `final_closure_id`
     that the schema ties to the exact closure, capture and hold.

**API shutdown uses graceful drain.** In-flight FINALs finish or time out within
their request-bounded context; shutdown does not cancel handler contexts. A valid
release can commit fully during drain, after the same locked checks. A stalled
listing times out without custody effect. HTTP shutdown precedes the prerequisite
drain; after both return there is no detached listing or open transaction. This
is separate from the worker background-recovery cancellation described above.

The API refuses as follows (the closure-specific outcomes plus the two generic refusals the closure path can also return). Every refusal keeps custody; the worker keeps the
saved FINAL and retries.

| Status | Reason | Meaning |
|---|---|---|
| 409 | `manifest_conflict` | Unsupported configuration or binding (knob off, no `github`, capability missing, closure not pinned for this exact capture, expired or mismatched capture); unchanged from the prerequisite-free path. |
| 409 | `prerequisite_pin_missing` | The pin ref was cleanly listed as absent and the absence is recorded. |
| 409 | `prerequisite_pin_foreign` | The pin ref is listed at a different tip. |
| 403 | `not_authorized` | The precheck, a re-precheck after a lost reservation, or the locked release found no hold, run or capture for this worker, or the hold or run is not eligible, or the capture belongs to another hold or worker. A 403 returned after admission (the re-precheck or the locked release) has already been charged. |
| 400 | `bad_request` | The server's configured ready retention is under one second (a configuration fault, not a request fault). |
| 503 | `prerequisite_pin_unavailable` | The listing failed or timed out, the limiter refused, a lock wait or deadline ran out, or a newer reservation superseded this one. Retry shortly. |

Restoring a closure-released archive follows
[Restoring with a confirmed pin](#restoring-with-a-confirmed-pin): fetch
`refs/uzi-prereq/<capture-id>`, compare its full tip with the recorded tip,
then verify and import the bundle.

Limits an operator should expect:

- A FINAL stays stuck, and the worker keeps retrying, while the pin or the
  feature is unavailable (forge outage, knob turned off, limiter exhausted).
  Nothing releases by elapsed time.
- Available-pin audits normally run at 24 hours, so an externally deleted pin can
  go unnoticed for up to a day. The release-time listing catches it before any
  release: absence is recorded and the FINAL is refused. After release, deleting
  or rewriting the pin defeats restore (ADR-1296's accepted external-writer
  residual).
- A closure-released hold is still **not history-safe for forge placement**: the
  forge source-history predicate is unchanged and treats it like any other
  archive-released hold.
- Mixed versions fail closed. Without the API advertisement the worker never
  mints; a rolled-back API that keeps the new schema cannot observe or classify a
  closure-released hold and refuses those checks, though it still ACKs a replay
  of an archive FINAL by kind, capture, source and digest; an older binary never
  writes the new evidence.
- The schema migration takes `ACCESS EXCLUSIVE` on `recovery_custody_holds`.
  Measured on synthetic data it takes about 0.4 s per 500k holds (about 0.8 s per
  million), plus up to 5 s of `lock_timeout` waiting. Live row counts and a cold
  cache are unmeasured, and its Down refuses (SQLSTATE 55000) while any
  closure-backed row exists.
- The opt-in combined proof `TestPrerequisiteClosureReleaseE2E` (in the opt-in leg
  of `e2e/run-store-it.sh`) exercises the worker, API, limiter and a real Git
  backend with a default-branch rewrite after the pin. No live GitHub.com
  observation has been made.

### Unknown pins, cleanup and removal blockers

`create_unknown` is listing-only indefinitely. Expected tip → commit `pinned`
before any later cleanup; foreign tip → terminal `foreign`, untouched;
absence or failed listing → retain the unknown and live removal blocker.
Never resend, rebind, reset attempts, recreate/move the ref or clear its pointer
because of elapsed time, archive expiry, storage pressure or owner action.

S7 cleanup applies to `pinned` rows after the capture is confirmed `expired`
or `discarded`. Under the frozen binding it lists the exact ref, CAS-deletes
at the recorded expected tip, and confirms absence before recording `deleted`
and clearing the live pointer. A foreign ref is untouched. An ambiguous delete
keeps `pinned` and the pointer until a later successful absence listing.
Settling a hold by another route does not clean an available archive's pin.

After eight cleanup attempts, `cleanup_exhausted_at`/`pin_cleanup_exhausted`
retain the pinned row and live blocker; further processing is listing-only,
with backoff capped at one hour. A later confirmed absence can settle cleanup,
but does not grant another delete attempt. This is a schedule cap, not a
one-hour completion guarantee. Available-pin audits normally run at 24 hours;
absence requires a different pass at least ten minutes later to become `lost`.
Owner-facing archive rows and CLI capture details show this persisted pin
snapshot separately from worker readiness; raw forge errors are not exposed.

The active-capture cap (default 256) excludes expired/discarded captures. It
does not bound leaked pins, unresolved rows or permanent audit tombstones.
Live pointers block run/repository/connection removal; terminal tombstones
remain. O10 accepts unbounded total accumulation with bounded processing:
one forge-work slot per API process, ten-second pass, up to five items, an
eight-second item budget and an absolute outcome tail up to five seconds.
These bounds do not promise production latency or eventual resolution.

### Operating an O10 backlog

1. Turn the prerequisite-forge knob off through normal deployment configuration
   to contain incoming S0 admission. This does not instantly cancel in-flight
   upload transactions. Existing rows continue through the registered pass;
   do not disable their reconciliation/cleanup or enlarge limits to hide backlog.
2. Preserve archive bytes and diagnostics: exact capture/hold/row identity,
   checksum, frozen binding, pin ref/tip, state, attempts and fresh observations.
   Repair connectivity or credentials under that **same frozen identity**.
   A changed binding is not permission to rebind, resend or reset a ceiling.
3. Use the existing S7 route after confirmed capture expiry/discard. Available
   pins are not capacity-reclamation targets. For unknowns, wait for S4's
   durable positive observation before cleanup; absent unknowns may block forever.
4. Escalate unresolved accumulation as a separate maintainer contract decision.
   This runbook grants no manual forge-delete procedure, database override,
   pointer clearing, attempt reset or owner/custodian-authorization shortcut.
   Repository-write access does not authorize product capture disposal.

External history/privacy purges are outside this procedure. Pins under
`refs/uzi-*`, including `refs/uzi-prereq/*`, can keep pre-purge history reachable.
An external writer deleting pins or rewriting their history can defeat restore;
this is ADR-1296's accepted external-writer residual, not authorization to purge
or erase server evidence. No eventual-cleanup or bounded-storage guarantee is
made.

## Limits

These are the shipped defaults. Every one below except the last is an
operator-configurable environment variable on the API:

| Limit | Default | Meaning |
|---|---|---|
| Max bundle size | 64 MiB | A larger archive is refused, not truncated. Guarded capture may fall back to a capped thin bundle; if capture still fails, the source stays retained. Historical oversized captures are not automatically reproduced. |
| Ready payload per owner | 1 GiB | Your available archive bytes plus preparing/uploading reservations. |
| Instance byte quota | 4 GiB | Available archive bytes plus preparing/uploading reservations across the deployment; a refusal retains the affected source. |
| Ready-artifact retention | 7 days | Normal ready-download window. Earlier non-final and legacy captures count from readiness; a selected final guarded archive is protected while its local worker exists, then gets this window renewed on physical worker deletion. A completed run's archive can expire earlier, only after uzi proves its commits are already on the published branch. |
| Automatic upload-retry window | 24 hours | How long uzi keeps retrying a stalled upload before it needs your attention. |
| Captures per claim | 16 | Distinct capture attempts one worker claim can accumulate. |
| Retained captures per owner | 256 | Captures on file that are neither discarded nor expired (preparing, uploading, available, needs action; any other state also counts). Expired tombstones stay for audit but free their slot. |
| Admission units per owner | 8 by default; the admin setting `custody_hold_limit` (1 to 1000) | After excluding at most one hold per run backing a healthy current claim without an owner decision, the remaining open holds of one run, from any of its generations, that share the same original worker count as **one unit** together (heartbeat freshness plays no part, so a dead worker's group is still one unit); every other open hold counts as one unit by itself. Total open custody stays protected. At the admission limit, uzi pauses admitting **new** runs subject to custody admission until the counted pressure falls. Hold-free Plan and Code checker children (`kind = 'cross_check'`, both harness families) are exempt; judges and jobs gain no exemption. A requeued run with 1 to limit-1 of its own owner-scoped open holds remains exempt. A queued run whose own open holds (counted or not) reach the limit is not claimable at all, even when its owner is below the limit; only that run waits, Resume does not bypass it, and discarding or settling that run's own holds frees it. This admission gate is not a strict ceiling: concurrent claims and stale heartbeats can raise pressure past the limit. Admins change the limit in [Admin settings](./admin-settings.md#custody-hold-limit); it is not an environment variable. See [ADR-2445](../adr/2445-custody-admission-accounting.md). |

A byte refusal keeps the source retained. The archive's **Needs action**
reason can read `storage quota exceeded`; current workers preserve a typed
API quota refusal as `storage_quota_exceeded` and retry with backoff.
An untyped HTTP 507 remains a generic transient failure.
`uzi run recovery` joins hold and capture identities but omits capture
reason in both human and JSON output; read the web archive or owner archive
API for that reason. A new capture can also be refused at a capture-count
ceiling before a capture row exists.

For exact limits, byte accounting, custody counts and a read-only
reproduction, see [Recovery storage diagnosis](./recovery-storage-diagnosis.md).
Admins can use [Recovery storage health](./admin-health.md#recovery-storage)
to find current persisted quota-refused captures. This warning does not
show historical refusals or measure physical disk capacity.

### Shared stored-file budget

Recovery archives and [job files](./jobs.md#job-files) live in the same database, so they share one ceiling: `UZI_STORED_FILES_BUDGET_BYTES` (4 GiB by default, the same figure as the instance byte quota above). Both stores count against it: recovery-archive bytes (ready archives, plus the declared size of an upload still in flight) **plus** job-file bytes (every non-expired job file, reservations included). It is a hard combined limit, and **recovery wins**:

- When a recovery upload would not fit the budget, uzi first reclaims job files to make room, in this order: files already past their expiry, then the oldest `available` job files (those of finished jobs). It **never** reclaims a file attached to a job that is still running, a file whose upload is in flight, or an unattached upload still inside its one-hour window. A reclaimed job file becomes expired: its bytes are deleted and a later download is a 410.
- Admission itself deletes nothing: it only checks that enough reclaimable job-file bytes exist. The reclaim runs once the upload's size and checksum have verified, and only for the bytes that upload actually delivered, so a worker that declares a size and never sends the bytes cannot expire anyone's files.
- Shared-budget admission refuses if reclaimable job bytes cannot cover the declared excess. After size/checksum verification, bind sizes reclaim from committed bytes plus the verified archive size, excluding reservations; it then checks committed bytes after reclaim plus reserved job bytes plus the verified size. That later check can also refuse, rolling back reclaim and the upload. Job files do not reclaim recovery archives; a job-file upload over the budget is refused 507 `storage_quota_exceeded`.

The owner and instance recovery quotas in the table above still apply on top of the shared budget. If you raise the budget or either store's quota, size the database volume for the budget plus your ordinary data ([Configuration](./configuration.md#job-files-and-product-skill-sets-prd-1909)). The design is recorded in [ADR-1909](../adr/1909-stored-file-budget.md).

## Codex runs held for their last worker

A Codex run that has been claimed at least once is claimed again only by the
worker recorded as having claimed it in its current generation (issue #4476,
[ADR-4476](../adr/4476-codex-claim-provenance.md)). The stale-requeue grace,
the affinity ceiling, a deleted owner row, immediate affinity escape on a
complete guarded history and the cross-check exemption do not release it to
another worker, including a new ephemeral one. Claude runs and Codex runs that
were never claimed are unchanged. The run shows `waiting_worker` with a reason
naming the worker, or saying the predecessor provenance is unavailable; see
[Run health](./admin-health.md) and
[Codex credentials](./codex-credentials.md#a-codex-run-held-for-its-last-worker).
Owner action: wait for the named worker, restart that worker if the health reason
requests it (the previous process is still fenced), or `uzi run cancel <id>`.

Upgrade and rollback:

- **Upgrade.** There is no backfill. Every Codex run at generation 1 or later
  when the change deploys has no recorded claimant, so it is held at its next
  fresh claim, even on its own worker. A run that its worker is still running in
  its current flight keeps going through readoption; otherwise cancel it.
- **Rollback.** There is no in-database rollback fence. While an api from
  before this change serves claims, nothing gates Codex claims, so any worker
  can take such a run and that interval is unprotected. After you upgrade again,
  a Codex run claimed by the older api has a stale record, is held, and cannot be
  re-recorded; cancel it. Rolling the migration back drops the records.
- **Not covered.** A held run does not prove that its previous flight has
  ended; Claude runs and the forge token have the same gap, and a restarted
  worker is admitted for its own earlier run ([ADR-4476](../adr/4476-codex-claim-provenance.md)).

## Custody: why a worker won't disappear

While a run's committed work is unpublished and not yet durably captured
(or already captured but not yet resolved), the worker — and its disk —
that holds it is kept around rather than torn down, even if it would
otherwise be idle or recycled. Such a worker shows a **retaining work**
badge in the worker list. Deleting that worker is refused until the work is
recovered or explicitly discarded, and the refusal names how many holds are
blocking the delete and the exact commands to clear them (`uzi run recovery`
to list, then `uzi run export` or `uzi run discard`). It also lists the
blocking holds themselves — up to 10, oldest first, with the total — by run,
generation and hold id. These are the holds whose live holder is this worker,
which is not always the worker that first created them. On the Workers page
the refusal appears in the worker's own row, recovery first: each hold links
to **Held work** opened at that exact hold, even one the panel would
otherwise hide, and discarding comes last as the explicit destructive
choice. `uzi worker rm` prints the same holds on stderr and carries them in
`--json` as `blocking_holds` and `blocking_holds_total`. `uzi worker rm` never
force-discards held work for you. Removing a repo that still has a run
retaining custody this way is refused the same way, naming how many runs are
retaining unpublished work.

Each retained claim keeps its own hold, keyed to the exact claim that
produced the work, so a later run on the same worker never drops an older
claim's only copy.

## Where the work is kept

Inventory-capable workers pin each divergent unpublished head locally at
`refs/uzi-owed/<run-id>/<sha>` before replacing its tracking head. These
pins retain the original SHAs without descendant compaction. Feed notices
report **local retention with no confirmed checkpoint coverage** separately
from remote confirmation: a local pin does not survive loss of that worker's disk.
Only containment in a broker-confirmed or claim-confirmed remote head can
clear a candidate through publication reconciliation; a local tracking ref
or checkpoint bridge is not that evidence.

**Retention is capped at 64 heads per run.** A run that keeps rewriting its
branch without a confirmed checkpoint cannot grow its pins (which block
garbage collection on the worker disk) without bound. At 64 retained heads the
worker keeps every existing pin and the run's working clone, refuses to
retain or supersede another head, and stops the run through the normal
preservation-failure path: the run reports failed with
"tracking preservation refused: the retained owed-head limit (64) was
reached", even when the checkpoint that hit the limit was a best-effort one.
Retaining a head that is already pinned costs nothing, and a confirmed
checkpoint releases every pin it covers, freeing capacity. Recover the
retained heads with `uzi run recovery` or `uzi run export`. The feed lists a
retained head once: a later checkpoint or a resume on the same worker
announces only heads it has not announced, and archive notices are tracked
separately from head notices.

**A failed run stopped at the cap can still release its hold.** For a failed
inventory-guarded code-publishing run on an inventory-capable worker, the refused head is
not discarded. The worker keeps it under run-attributed refs
(`refs/uzi-incoming/<run-id>/<generation>/...`) and records it in a durable
ledger under `info/uzi-refusals/` in the worker's bare repository (older
workers ignore `info/`). At the terminal transfer, if a durable gate proves the
ledger complete (admissions for every generation from the current worker
process, every refused head covered by the release source, no temp
file of this run's own or an unattributed one), the freeze proceeds with the refused head as the current source and the
ordinary held publication and final custody transfer release the hold. The
gate is checked again before capture, before the held publish and before every
final disposition, and a write-once seal fixes the evidence before the first
final disposition is sent. A sealed final is checked again even when the
current evidence has since disappeared; empty evidence is a mismatch and
custody is kept. After the terminal import on the cap path, and after a
successful terminal import of an inventory-guarded run that has refusal evidence or is at the cap,
no later fetch for that generation can add a refused head; ordinary below-cap
runs are unchanged. Deleting a generation's local state removes
its refusal refs and records only after the acknowledged final source covers
them and the cleanup intent proves itself (its digest equals the seal's, every
listed stage belongs to the run at a matching generation no later than the
released one, and no listed ledger entry is at a later generation; cleanup
removes only exact generation and head pairs); any change in the evidence keeps everything locally. Admissions
are kept by cleanup.

**These runs keep the hold and stay with the owner** (`uzi run recovery`,
`uzi run export` or `uzi run discard`):

- a run claimed before this behaviour shipped, a run that crossed an old or
  another worker, a run whose history spans a worker-process restart (while durable refusal
  evidence exists or its pins stay at the cap), or a generation whose admission
  write failed;
- a run for which recording a refusal failed (seal-directory read, refused-head
  ref write, ledger write or owed-path marker write): a durable, never-cleaned
  `incomplete-<run>.json` marker keeps the gate ineligible across restarts, and
  the census counts it as `refusal_records`;
- a run that filled the owed cap even if every refusal write failed: a
  write-once `owedpath-<run>-<generation>.json` marker in `info/uzi-refusals` is
  written before the pin that fills a positive-generation context's cap (a
  marker failure refuses that pin as `preservation_failed`) and on the refusal
  branch if absent. While a marker at or below the releasing generation exists,
  the gate never answers none: it requires admissions from the current worker
  process, so after a worker-process change, or with an absent admission, the
  hold stays with the owner even if the pins later drop below the cap. Runs that
  never filled the cap are unchanged. Generation cleanup removes the markers
  last, and the census counts them as `refusal_records`. A generation an older
  worker filled to the cap gets a marker only if a refusal happens later on the
  new worker;
- a refusal under a legacy or no-generation context, whose hold and cleanup stay
  closed permanently;
- a bare with a stranded temp file (`.tmp-<run-id>-<uuid>`) in
  `info/uzi-refusals`: the run's own temp keeps it ineligible and its cleanup
  retained, another run's temp is ignored, and an unattributed temp fails closed
  for every run;
- a bare whose refusal stage inventory cannot be verified: listing stderr, a
  non-files ref backend (a reftable directory or `extensions.refstorage` other
  than exactly `files`), or a loose ref under `refs/uzi-incoming/<run-id>/` that
  is a symlink, non-regular, malformed (including a symbolic `ref:`) or
  disagrees with the listing keeps the gate ineligible and cleanup retained;
- a run with an unanchored import stage
  (`refs/uzi-incoming/<run-id>/<generation>/import-<nonce>-<uuid>`, one without
  both a refused ref at the same generation and a ledger row for that head), or
  a live import in this process. An import refused at an already-sealed
  generation leaves such a stage, which then blocks later gates until the owner
  acts (accepted). An import stage that is anchored is excluded from the
  evidence and the seal digest, and cleanup deletes it first. The gate also
  holds (`refusal import stage producer unproven`) on any import stage whose
  producer this process cannot prove finished: a stage left by another or a
  crashed process, or one whose process-local finished record was evicted;
- a bare whose refusal-cleanup deletion was cut short by a SIGKILL. The dead
  owner's `running` bare record blocks later same-bare writes (seeds, pins,
  coverage ref writes) until operator intervention, because no in-product path
  resolves it ([ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md);
  #4066, recovery-design follow-up #4550). Only that bare is affected, and the
  remaining refusal refs, ledger and seal are kept, so no head loses coverage.
  This is a known residual: the record is not force-cleared;
- a leftover import stage from an interrupted import followed by a successful
  retry. The gate removes it only when its producer is proven finished (this
  process's nonce, import returned, not live), an independent anchor sits at its
  exact tip (the owed pin, a recovery pin at a generation at or below the
  releasing one, or the branch's tracking ref when the caller names the branch
  and this run owns it at a positive generation at or below it; that branch
  must also equal the ledger's branch when a ledger exists) and the tip is
  covered (pinned, or an ancestor of the gate head). The removal runs under the
  authority transaction and the registered `refusal-cleanup-delete-ref`
  deletion; if the authority is unavailable or refuses, the stage stays. The
  gate then holds unless the stage is otherwise anchored by a refused ref plus
  a ledger row and proven, in which case the ordinary evidence rules apply.
  This assumes process crash only: it makes no storage or
  power-loss claim, and a crash between registration and settlement leaves a
  `running` bare record that fences later writers on that bare (accepted);
- a bare left with an unresolved bare-mutation record by a worker killed while
  deleting a refusal ref (op `refusal-cleanup-delete-ref`, read-back settled).
  That record fences later writers on the bare, and no in-product path resolves a
  dead owner's running record (the same contract as `recovery-cleanup-delete-ref`),
  so it needs operator intervention (accepted).

Ledger rows are keyed by generation and head, so cleaning an older generation
removes only its exact pairs and a later generation's refusal of the same head
keeps its own row. A failed fetch acquisition deletes its own attributed stage
(compare-and-delete at the fetched SHA), keeping it if it moved, if it is the
sole anchor of a ledgered head, or on a boundary stop. The incoming head's
refusal is recorded before the checkpoint soft-deadline return. After a mid-turn
owed-cap stop, the terminal fetch that releases the refused head waits for
source authority on shutdown, the maintenance budget, a recorded cancel or claim
fence (re-checked at each acquisition) and the terminal lifecycle if still live,
not on the flight signals the stop aborted; a cancel or fence that arrives only
after the transfer began is not observed by that wait, and later steps still
catch it. On recovery, when the refusal gate is ineligible, a saved final the API
already accepted is acknowledged without sending a release (an archive through an accepted-only
reconcile answer with an exact receipt; a settled or held release through an
observed released hold whose receipt equals the saved request, with source proof
and inactivity); new releases and mismatches stay gated, and the residue
quarantine is rechecked right after the refusal seal, immediately before the
release request. All of these orderings are for a process crash; no storage or
power-loss durability is claimed.

`uzi run discard` does not remove refusal refs, records, incomplete or owed-path markers or
admissions; they stay reachable in the worker's bare (no worker-side discard
removes them). In a mixed fleet an older worker may treat a bare holding
these records as disposable and leak the nested refs and records. The gate
is consulted on every inventory-guarded release, but it is a no-op when the
run has no refusal evidence, is below the cap and has no owed-path marker at or below that generation, so releases with no refusal evidence below the cap and no marker
are not held up by these records. A run with earlier recorded
refusals, or exactly at the cap, needs complete admissions even if its
terminal fetch succeeded. An old worker's refused head that old code deleted
leaves no trace, and the ordinary release proceeds as before. Unguarded runs: a
cap-filling pin is refused on a bare lacking `info/` (default bares have it), and
the owed-path marker keeps the bare a refusal-records bare for the census until
generation cleanup removes it; for a run that never reaches recovery generation
cleanup (for example an unguarded run) it stays until the bare is removed. Design:
[ADR-2545](../adr/2545-failed-run-held-publication.md), amendment 2026-11-19.

### When a run is stopped by a stale or fenced claim

A worker stops a flight when its claim has gone stale (`stale_claim`) or when an
input receipt fenced it. In each case the worker keeps the clone's unfetched commits and its dirty
and untracked files instead of tearing the clone down. It stops the flight's own
processes first, then makes no further report, publish or tracking write through
the stopped claim, and records the source as retained:

- **Attempt clone (Docker-wired worker):** the attempt ledger entry is marked
  `reclaimed` and the plain recovery journal is cleared.
- **Canonical clone:** a `uzi-stopped` marker is written, bound by digest to the
  exact plain journal, and that journal is cleared. The key's attempt mode is
  persisted first, so the worker never seeds that canonical path again. The marker,
  not the journal, now attributes and protects the kept clone. If the clear never
  landed (a crash after the marker write), the next discovery finishes it.

A stale or fenced stop keeps the clone even when it is clean and its HEAD is
already anchored. The worker still checks coverage, and logs the verdict as a
diagnostic only ("coverage verified (diagnostic only)"), because the check is a
snapshot: a writer that writes and exits between the status read and the final
process scan is invisible to it, and releasing the clone would delete that
writer's bytes. The clone waits for explicit operator discard. A clone counts as
covered when its HEAD is anchored (a tracking tip this run and generation owns,
an owed pin of this run, or a commit already on the worker bare's default branch,
for a flight that never committed past its seed base) and every
local ref of the clone, in any namespace, points at a commit reachable from
that HEAD or from a ref of the worker's bare repository, with no stash entry. A
commit that only the clone holds (on another local branch, under a tag or under
`refs/remotes/`) or a stash entry makes it not covered. Gitignored files are not covered by any capture, so they do not
make a clone that is otherwise anchored not covered. Accepted residuals: commits reachable
only from the reflog (for example after an agent's `git reset --hard`) are not
counted as source, a bare ref that justified coverage can later move (a
forge force-push, pin settlement), and refs inside an unreadable refs directory are
silently omitted by Git, so the stderr rule below does not detect them.

Coverage is also refused (`not_covered`) in these cases, which matter where coverage
still gates release (terminal exits, below); on parks it is diagnostic:

- **Populated submodule.** A `.git/modules` store, or a gitlink path that holds
  anything but nothing or an empty directory, is never covered, even with
  `ignore=all` set in `.gitmodules` or config. The status read runs with
  `--ignore-submodules=none`, and the parent proof says nothing about a
  submodule's own files, commits or refs.
- **Git reported a problem.** On a terminal exit (completed, failed, cancelled), any
  output on stderr from the worktree `git status --porcelain` read or from the `for-each-ref`
  read of the clone's local refs makes the source `not_covered`. Git exits 0 with empty
  stdout and only warns when it cannot read part of the worktree (`warning: could not open
  directory 'x/': Permission denied`) or a loose ref (`warning: ignoring broken ref`), so an
  empty status is not proof of a clean tree. The clone, its keep flag and the plain journal
  remain, with no stopped marker. No warning text is matched and there is no allowlist, so benign warnings retain conservatively: `core.fsyncObjectFiles=true` in the
  clone's config (a deprecation warning) makes a clean clone `not_covered` and kept. A
  CRLF-conversion warning, if `status` emits one, likewise makes the clone `not_covered` and
  kept; no `core.safecrlf` override is added. The status read still pins
  `core.excludesFile=/dev/null` but uses capture's HOME and attribute inputs. If
  `~/.config/git/attributes` under that HOME is unreadable, status can warn when it
  consults attributes (for example for a stat-dirty tracked file), making even a
  clean clone `not_covered` and kept. Residual: Git silently omits refs inside an unreadable refs
  directory (no stderr), so that case is not detected
  ([#4141](https://github.com/vtmocanu/uzi/issues/4141)).
- **Late writer.** If the final process proof had to kill a writer, the earlier
  byte checks do not cover what it wrote. The residual is a writer that writes and
  exits between the status read and that proof. Stopped and park exits keep the
  clone regardless of coverage. Completed, failed and cancelled terminal exits
  require C's exact post-disposal witness for Codex release-dependent checks.
  Claude terminal behavior and unregistered/Docker-writer residuals remain under
  [#2852](https://github.com/vtmocanu/uzi/issues/2852).
- **Docker teardown failed.** The proof scans processes only, so it is skipped
  unless the Docker half was `not_wired` or `docker_unconfirmed`.

The coverage proof and the inventory's status reads on a kept clone take no
optional index locks, so they do not rewrite the clone's index.

Each clone's inventory source proof runs under the repository's bare lock: the
before-scan, the runner's git (the status read, or the content proof) and the
after-scan. Scans go through the out-of-process helper with a deadline. The
whole section has 12 s, and waiting for the lock has 30 s. Before it spawns
anything, the proof installs an in-memory exclusion keyed by bare repository and
clone key. Once runner git has started, the exclusion clears only when every
operation it started has settled and a fresh observe-only probe over the full
same-key seed scope reads clear. The probe ignores marked processes of other
attempts; unmarked residue in scope keeps the exclusion. So does an unreadable process
owned by the runner user, unless the worker can tie it (by process id and start
time) to another live attempt or a worker-launched process; a persistent untied
one can strand same-key seeds until requeues run out. A failed process-table
read or the deadline also keeps it. The helper scans in the section enforce the
section deadline themselves, and no stage starts after it.

While a key is excluded, a same-key seed or orphan reclaim refuses
nonterminally: it waits once (up to 30 s), retries once, then stops for retry
with custody kept, logging `retained inventory proof still settling on this
clone key; stopping claim for retry`. A restore seed is admitted on its narrower
restore scope without clearing the exclusion, and a full clear is deferred while
a restore entry holds the branch. A restore seed that is still refused after its
one wait and retry is refused with `inventory_source_exclusion`.

The proof adds two checks, `source_lock_unavailable` (the bare lock was not
acquired in time, or a reclaim admission on the key is active) and
`source_settlement_unproven` (the section hit its deadline, was stopped, or a
leftover exclusion could not be cleared). Both refuse as
`inventory_source_not_quiescent:<check>` and keep custody.

The exclusion lives in worker memory for the life of the process. That is safe
where the worker's PID namespace ends with it (tini as PID 1, as shipped). Other
postures are logged once as not namespace-scoped, and after a restart the seed
sweep behaves as before.

A later claim of the issue (a newer generation of the same run, or a different
run) starts on a fresh path on every worker and leaves the retained clone
untouched. On a Docker-wired (attempt-path) worker that is a fresh attempt. On a
worker with no Docker host, persisting the attempt mode switches that issue's key
to fresh attempt paths: it no longer fails with `worker_residue_blocked`. The
claim re-reads the attempt mode right before seeding and retries once on a fresh
path if the mode landed late. Consequences:

- That key stays in attempt mode on that worker permanently, so later claims start
  a fresh model session; the work carries over through the tracking ref and
  checkpoints, not the old session.
- Every stale or fenced stop keeps its clone until an operator discards it, even
  a clean one the bare already holds. Attempt-ledger `reclaimed` entries stay
  until discard, so disk use grows per stop. On a worker with no Docker host,
  every stopped canonical clone (even one stopped while planning, clean at its
  seed base) persists the key's attempt mode. Stopped markers count toward the
  per-run cap of 64; past it the record is `unknown` and the clone stays under
  its plain journal.
- A dirty kept clone keeps the run's hold open, so inspect routes it to
  `owner_hold_discard`.
- The run's final inventory counts marker-kept paths. A missing one makes that
  run's inventory unknown until the source is discarded.

The source is kept in every fail-closed case, but what a later run sees differs:

- **`worker_residue_blocked`** (message naming the worker-local inspect command),
  only when marker evidence names the path or the run: the marker evidence is
  malformed or over its cap, or the journal digest bound to a marker no longer
  matches. Separately, the fresh seed's existing quiescence check finding
  unattributed processes in the key's footprint is refused the same way.
- **Nothing recorded.** If persisting the attempt mode or the marker fails, no
  marker exists. The clone stays
  under its plain journal and routes as before: the same run's next claim enters
  ordinary retained recovery, a different run goes through the existing
  foreign-journal handling (terminal-orphan handling), and inspect lists it as a
  marker-less plain-journal leftover.
- **Journal no longer names the source.** If, when the stop is recorded, the
  journal is absent or already names another source, nothing is written and that
  journal keeps its own routing. Inspect then does not list the kept clone (a
  narrow race). If the journal was absent, the next canonical claim on that key
  frees the path as before; the journal is written before any model runs, so that
  clone holds only its fresh seed.
- **Corrupt attempt mode or failed heal.** A malformed attempt-mode value, or a
  failed write while discovery completes a detachment, fails the run closed with
  "Retained recovery blocked: corrupt journal or unsafe local recovery storage"
  (the default failure origin, not `worker_residue_blocked`).
- **Residue quarantine latched.** The attempt mode and marker are still written
  and the source is reported retained, but the journal is kept. A quarantined
  worker claims nothing until its container restarts; the next discovery then
  completes the detachment.

Recovery handler exits decide once, when the handler exits. A capture taken
earlier, remembered or degraded, never counts as proof. Which record a kept clone
leaves, and whether coverage can release it, depends on the exit:

- **Exits that stop the flight** (a stopped confirm, another generation, a stale
  park report) record the source as retained, as above, and keep it even when
  covered; the verdict is diagnostic only.
- **Park release paths** (recovery, provider outage, credential-switch, disk and
  live non-terminal final parks) keep the exact clone and its existing recovery
  journal even when covered, with no `uzi-stopped` marker or `reclaimed` entry.
  Coverage is diagnostic when checked; shutdown still skips the check. Codex
  recovery parks skip the post-scope clone diagnostic at the original cleanup
  site, preserving `sourceExitDenied` and retention latches. Claude and stale
  paths keep their existing checks; C defers release-capable Codex terminal checks.
  A successful direct Claude credential switch also keeps the clone for recapture.
- **Terminal exits** (`completed`, `failed`, `cancelled`) retain covered release,
  with Codex release-dependent coverage deferred until exact executor/facade
  disposal under C. Missing or revoked proof keeps clone, journal, inventory and
  paired skills; retained terminal clones follow existing terminal-orphan handling.
- An owner-authorized cancel of a non-credential run keeps its normal cleanup; a credential-deferred captured cancel is revalidated at cleanup, and a retained result keeps the clone.

On the same worker, the next claim follows retained-source recovery
(`recoverRetainedClaim`) to recapture late bytes onto a fresh attempt path and
model session. Failed or unknown recapture keeps the source. The old parked
source also stays after successful recapture and completion: recapture or a new
claim alone does not authorize deletion. Existing verified-successor retirement
applies to its exact successor where authorized; the covering FINAL path retires
that successor and reanchors the journal to retained predecessors. It does not
delete the old parked predecessor. Otherwise use explicit operator discard.
Stopped and fenced sources still require operator discard.

Keeping the old parked source costs storage, including after resume. On an
unwired worker retained recovery also starts a fresh path and model session,
instead of ordinary same-path continuity; Docker-wired resumes already start
fresh sessions. Capacity pressure does not authorize deletion. This is a partial
fix for #2852: unregistered/Docker writers, Claude terminal residuals, unknown
completion provenance and safe reclaim remain open.
After recapture, parked predecessors can become abandoned attempts; repeated
disk parks can compound retained storage (#2013/#225). The retention-only,
non-closing #1858 change disables unsafe automatic retention reclaim on every
worker, including abandoned attempts and crash-window live orphans, shared
own-key residue from canonical and attempt entries, and orphaned skills.
Verified-epoch attempt deletion is selector-gated, default off; scratch reclaim
is independently requested by default and does not reclaim these attempt sources (see
[Verified-epoch reclaim](#verified-epoch-reclaim-prd-3431)).

**Slice A contract (Refs #2852) (AI-synced 2026-10-22):** credential-free capture, including owner pause,
keeps execution closed without changing these retention rules. With proven cleanup,
a possibly drained provider epoch is recreated from the saved session before continuing
after failed/withdrawn pause or human/automatic changed-milestone gate revision.
The prior session generation stays until provider adoption. Under accepted B1, unproven
cleanup still throws `EpochCleanupUnprovenError`; the runner converts it to a nonterminal
`RetainedRecoveryStop` only when its safety facade matches the exact refused or
unacknowledged owner-pause capture, subject to newer steering authority. That matching
stop retains clone, session, journal and custody without forcing recreation or another
in-run epoch, and does not report a failed terminal state. This conversion does not
cover every changed-milestone gate revision failure. Subsequent execution may recover
through existing in-budget requeue or owner Resume/hold policy, conditional on budget
and hold state; automatic recovery or Resume is not guaranteed. Retained-source recovery
uses a fresh attempt path and model session (`thread/start`), not the old model thread.
Newer cancellation, pause and vault-lock state are
checked before credentials or another model turn; a locked protected vault can defer recreation
into credential recovery. This does not make an open approval gate parkable.
Slice B now covers Codex wall/hold/ordinary recovery through source-dependent
settlement; see [ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md#invariants-future-code-must-respect).
C adds the exact revocable post-disposal prerequisite described above, without
broadening park or stopped-source deletion authority. (AI-synced 2026-10-24)
After terminal settlement, verified capture evidence can attest that the disposed
Codex registry drained for command-cache release. Later poison, changed registry
facts, unclean cache roots or open roots retain that cache. This avoids retaining
large caches after verified pause/gate capture, without granting source deletion,
credential release or a general clean status. Scoped reaper helpers retain ordinary
kill behavior; no-kill observation requires a genuine report budget. Existing
absolute deadlines expire without detaching owned cleanup or renewing authority.
The detailed boundary is in [ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md#invariants-future-code-must-respect).
Refs #2852 (AI-synced 2026-10-18).
A/B/C do not complete #2852. Independent #3031 work is not a prerequisite and gains no
model-free capture coverage or changes to producers, ledger, custody or settlement.

Retained bytes, identity metadata and the safety inventory have no retention
bound. Existing per-seed process/teardown scope over non-live paths and ledger
compaction work grow with inventory; no cap skips safety checks. Compaction keeps
identities for present paths. The unchanged disk governor does not establish
writer exclusion or guarantee protection against node eviction. Active-clone
measurements are snapshots,
not marginal retention cost, a growth bound or a complete historical deletion rate.

To find these sources, run an aggregate inspect (see
[Retained sources with no open hold](#retained-sources-with-no-open-hold-worker-local-inspect-and-discard)):
it lists protected and episode-journaled sources, stopped-source markers and
attempt-ledger entries. An attempt clone (Docker-wired workers) kept by a park or
terminal exit is listed through its ledger entry. A canonical clone kept under its
plain journal (no marker) is also listed, with marker state `none`, journal state
`plain`, and can be discarded with the same digest confirmation only when the
server reports the run terminal (`completed`, `failed` or `cancelled`; see the
disposition notes below). The same run's resume on that worker still recaptures it,
and the next run's existing terminal-orphan handling still moves it to retention as
before. Park timing, report count and order, and retries are unchanged.

This is **local retention only**. It is not a published checkpoint, an archive or
server custody, and nothing about it appears in the feed or in `uzi run recovery`
as a hold:

- A restart of the same worker pod keeps the retained clone.
- Replacing the pod keeps the clone on a Docker-tier worker that runs the
  runner-shared layout (`/data/runner` is a subPath of the data volume, #3153).
  On a worker still on the old layout, pod replacement loses the `emptyDir`
  clone even though the bare repository's ledger entry or marker survive on the
  data volume; inspect then reports the source as missing, never as empty. A
  custody-held Docker worker stays on the old layout until custody releases.
- Tearing down the PVC loses both.

A successor's release of the old hold is not proof that the old clone's dirty
bytes were preserved; only a published checkpoint, an archive or the retained
clone itself holds them. A retained source is removed only through the
worker-local inspect and discard commands in
[Retained sources with no open hold](#retained-sources-with-no-open-hold-worker-local-inspect-and-discard).

### Guarded inventory and final custody transfer

A claim is inventory-guarded when it has `inventory_guarded: true` and the
API supports `recovery_inventory_v1`. An earlier **Available** archive or
completion alone keeps its hold **open**. The completed-publication exception
below requires a separate API proof and receipt for the exact generation. At a verified source/process
boundary, the worker freezes the unresolved inventory and constructs a
recovery-only aggregate covering the retained roots by ancestry, with one
current source tree. This aggregate never becomes the task branch or a
checkpoint, and introduces no new publication path.

For the archive path, custody transfers after the API acknowledges the final
disposition: either the exact selected available, prerequisite-free archive (capture id,
source SHA and `coverage_digest`) or a verified empty inventory with settlement
evidence. A thin archive is downloadable but, unless its prerequisites are pinned
and the API confirms the pin at release time (see
[Releasing custody on a pinned closure](#releasing-custody-on-a-pinned-closure)),
does not authorize archive-backed FINAL or source cleanup, even when it covers
every original root. Without a
completed-publication receipt, holds, pins and clones remain retained until
independently verified empty-inventory settlement or explicit owner discard.
Thin-archive availability alone does not retire a pod; pod, PVC and hold costs
continue while custody is open.
The owner-readable receipt remains visible through `uzi run recovery`, and
the selected available archive remains downloadable through `uzi run export`
after the hold closes, including after worker deletion. This receipt is an
identity acknowledgment; the worker verifies ancestry locally, not the server.
Closed custody does not authorize new archive reservations or uploads, and a
deleted worker's credentials receive 401 from worker authentication.

After an authenticated final acknowledgment covers the inventory, the worker
can retire that generation's local recovery, coverage and owed-head pins,
bundles and recovery journals. It checks ref deletion before removing bundles,
then removes source journals and the covering acknowledgment journal last.
If an earlier step fails, the acknowledgment stays for bounded retries on
restart or while the worker is live; completed steps can safely be repeated.
Removal of the now-empty directory is best-effort and never recursive.
Unknown, unreadable, malformed, foreign or uncovered inventory keeps local
custody. Shared owed-head pins, sibling generations and lightweight context
metadata still referenced by tracking or publication records remain intact.
Archive coverage is not evidence that the work was published to your forge.

The server keeps the durable archive disposition receipt and selected archive
after local cleanup; this archive path adds no new local receipt or tombstone.
The completed-publication path below stores its receipt in an existing
authenticated recovery record. Execution
or worker quarantine keeps the local evidence. Rejected credentials stop
network recovery work, but bounded local cleanup of an already acknowledged
inventory can still retry when execution and quarantine guards permit it.
Boot discovery does not recreate journals for closed or discarded holds.

Retiring a queued completion or finalization report is a separate decision.
An authenticated report for generation G can retire after real execution ends
when fresh ownership is terminal (`completed`, `failed` or `cancelled`) at
exactly G, and an authenticated exact-G reservation/upload journal identifies
a fresh, healthy **Available** server archive with a matching bound manifest.
The worker must also prove complete current source coverage and strictly clean
actual clone contents; archive byte verification alone does not establish
source completeness. Dirty, untracked or reset-soft WIP retains the report;
a clean, covered WIP commit can qualify. A thin capture can support this
**report-only** decision, without authorizing FINAL, custody release, source
or pin deletion, or clone cleanup. Busy execution, queued duplicates, changed
report identity, missing old-contract evidence, uncertain reads, input overflow
or an expired proof budget retain the report. Proof is bounded to one second
and any shorter caller budget; restart requires fresh proof. Once live execution
has ended and the report retires, the next accepted heartbeat omits its
terminal-pending active-run row. See
[ADR-2652](../adr/2652-report-only-retirement.md) for the protected boundary,
cancellation and rollout limits.

Outside that archive-backed exception, without a covering acknowledgment or a persisted
exact-generation completed-publication receipt,
the worker needs fresh proof of terminal ownership and a complete, nonempty
custody decision for that exact generation,
with no open sibling holds on that worker. Pending guarded inventory requires
every exact hold to be **discarded**; a mixture of released and discarded
holds is insufficient. With absent recovery journals, released or discarded
exact holds can authorize report retirement, but absence alone cannot. A
positively verified legacy generation follows its existing report policy.
Missing ownership, transferred ownership or unavailable evidence keeps the
report. A `stale_claim` response supersedes the report; it does not settle or
delete recovery inventory. Exact discard authorizes report retirement alone:
physical clone or recovery-source retirement still requires the existing
quiescence and retention rules. Guarded recovery journals require a covering
final acknowledgment or the distinct completed-publication cleanup authority. See [ADR-2417](../adr/2417-guarded-local-retention.md)
for the exact checks; the [bad-MAC terminal-record cleanup](#when-a-terminal-record-fails-authentication-after-restart)
below remains a distinct policy.

Forge clone/fetch cooldown, timed retry and owner hold are separate from
source custody. An online heartbeat does not establish direct Git
reachability. Immediate escape from ordinary worker affinity requires
complete immutable guarded positive FINAL/source dispositions for
generations 1..G and no open hold in any generation; missing, nonguarded,
multiple/conflicting-source or local-only evidence remains protected.
That escape does not apply to a Codex run that has been claimed at least once:
it stays with the worker that last ran it (see
[Codex runs held for their last worker](#codex-runs-held-for-their-last-worker)).
An available archive alone does not establish that complete history.
Resume preserves custody and cooldown and does not promise execution.
Export an archive when one is available; a forge park does not promise one.
See [Forge unreachable at clone](./run-recovery-wait.md#forge-unreachable-at-clone).

A forge outage met while **publishing** finished work (#1324) is a different
park (`recovery_wait_phase=publication`). It keeps the custody hold and the
unpublished source on the worker that holds them, and the API refuses the
empty-hold `forge_no_output` settle for it. The run resumes publication
only, with no model work; if the worker that holds the source is gone, the
run is held for its owner and the work is local-only. See
[Forge unreachable while publishing](./run-recovery-wait.md#forge-unreachable-while-publishing).

A guarded generation that parks (forge unreachable) or fails before its
repository was ever cloned adopted nothing, yet its hold stays open until a
final disposition. The worker closes that empty hold itself: after reporting
the park or failure it sends a settled `forge_no_output` release for exactly
that generation, with the empty-inventory digest, and retries a few times if
the API is not ready. It does this only when it can prove nothing was adopted
locally (no journal record for the generation, no retained pin or clone of
the run); on any doubt the hold stays open. The API accepts that release for
a parked run only for a `forge_unreachable` park and only for the settled
`forge_no_output` class. A parked run that adopted source keeps its hold.
The same release closes the hold of a generation held as **repo agents
unreadable** (`repo_agent_source_unavailable`) right after its fetch, before
any clone was seeded, because its default branch had no resolvable commit. The
run stays paused for its owner. The API accepts it only for that hold on a run
with no recorded repo-agent revision.

A dirty or unverified source, or an unproven process boundary, retains the
clone and hold, reports **Needs action**, and uses bounded retries. Boot
recovery cannot automatically capture dirty source and has no forge PAT.
An **Available** source archive with final custody acknowledgment still
pending is not safe terminal release or permission to reclaim the source.

The **selected final archive** is protected from automatic expiry while its
local worker row exists. Physical worker deletion renews its configured
normal ready-retention window (7 days by default) and clears the server's
local-replica marker (a published-redundancy early expiry also clears it);
protection is not perpetual. Local acknowledgment
cleanup leaves that marker and the archive's expiry unchanged. Earlier
non-final and legacy ready captures keep their existing TTL, including thin
captures. Custody itself does not expire when a download expires. Size limits,
quotas, owner-only access and explicit discard behavior are unchanged. The exception to the retention
rules above is the proven early expiry of a completed run's archive, described
below.

Operational rollout: deploy the API's prerequisite-release guard before deploying
the worker producer that can emit guarded thin archives.

### Automatic release after verified completion

A completed **issue**, **MR-rework** (`mr_rework`) or **self-improvement**
(`self_improve`) run can release its inventory-guarded hold without preparing
another archive. Both worker and API must support
`recovery_completed_publication_v1`. After completion is committed, the API
checks that the run's recorded MR names the expected branch in its own
repository, that the branch head matches the MR head, and that this head
contains or equals the fixed final commit reported at completion. A matching
copy in that repository qualifies; this is not a branch-protection or non-fork
guarantee. Later user deletion or rewriting of the published copy is outside
this proof.

The release applies to the **exact completing generation**. It does not
release older or successor holds or backfill older completed runs, including
earlier self-improvement runs without a stamped completion identity. Failed,
cancelled and parked runs, and `ci_fix`, `prompt` and `task`, keep their
existing rules for this completion proof; a failed run's separate route is
[held-work publication](#publishing-terminal-held-work). Healthy
completion release needs no heartbeat prerequisite.

A successful receipt needs no capture, WIP commit, frozen inventory or
clean-source proof. Existing available, thin or needs-action captures do not
block it. Retained archives keep their existing retention policy unless uzi
proves them redundant, as described in the next subsection.
Unavailable forge evidence, missing or mismatched identities, inconclusive
ancestry or identity drift keeps custody open with a bounded reason.
Replaying the exact original completion returns the stored receipt without
depending on current forge or mutable run state.

#### Early expiry of a published archive

After a completed run's custody is released, its worker can ask the API to
expire the run's guarded archive early. The API does not trust the worker: it
checks through the forge, against the current head of the run's published
branch, that every root, the archive's captured head and every prerequisite
the server recorded for it is already an ancestor of that head. For an archive
of parked uncommitted work, the published branch must carry a commit with the
same tree as the archive plus every parent of the captured head; the worker
only offers the run's delivered final commit as that commit. The claim is
bound to the exact hold, generation, coverage digest and source commit, and
needs a released, completed hold stamped with the completion identity and MR.

When the proof succeeds the archive becomes **Expired** with reason
`published_redundant` and its bytes are deleted at once, instead of at the end
of the 7-day window. When any part is missing, mismatched or inconclusive (the
branch is gone, its head differs, the forge cannot answer), the archive simply
keeps its normal retention. A refusal caused by forge answers, including timeouts and inconclusive
answers, is not retried for an hour. The worker sends these claims from its
completion cleanup and its covering final-acknowledgement cleanup, once
per archive in practice, and a missed or failed claim never blocks cleanup; it
only leaves the normal window in place. A completion cleanup that keeps the run's
local records because its whole completion record set predates certified
publication still sends the claim, and the worker process repeats it at most
once an hour per archive while those records remain (the limit is kept in
memory and resets when the worker restarts). Failed, cancelled and parked runs (the API refuses a run that did not
complete as `not_completed`), and archives without a complete proof, are unchanged, and an explicit discard
behaves as before.

**Durability risk you accept.** The proof is made against the published branch
as it is at that moment. After the archive expires early, uzi no longer
protects those commits: if the published branch (or the merge request's source
branch) is later deleted or force-rewritten, the commits may be lost. The
forge's own merge request refs may still hold them, but that is not
guaranteed. This is the same after-publication risk as the automatic custody
release above.

**Quota effect.** Early expiry returns the archive's bytes to your ready
payload and the instance byte quota, and, because an expired archive no longer
counts toward the per-owner capture limit (#2744), it also frees that slot. The
database may reuse the freed space, but its file size does not shrink at once.

When its existing outbox can journal the terminal report, the worker saves
the original completion before archive preparation. A valid receipt skips that preparation and must be persisted and read back in an
existing authenticated generation recovery record before protected report
retirement. Without a valid receipt, including a refusal, unknown ACK or a
mixed-version or excluded-kind response, the existing capture path remains
the fallback. If the API released custody but its ACK was lost, a later
capture refusal grants no cleanup authority and does not fail or reopen the
completed run; replaying its original completion recovers the receipt.

**Custody release and physical cleanup are separate.** Local cleanup still
requires process quiescence, credential isolation, exact owned paths and
source attribution under execution, adoption and repository locks. It may
discard eligible dirty or untracked leftovers of that completing source.
Sibling generations, shared pins, referenced metadata, foreign or unknown
inventory and quarantine remain protected. The receipt does not prove that
the worker's disk has already been cleaned.

`uzi run recovery <run-id>` shows the receipt's fixed final SHA, observed
branch head, branch and MR, separately from archive availability and physical
retirement. Open holds show a bounded completed-publication refusal reason.
JSON exposes additive `completed_publication_receipt` and
`completed_publication_reason` fields on hold records; older responses can
omit them. See [ADR-1296](../adr/1296-durable-run-recovery.md) and
[ADR-2417](../adr/2417-guarded-local-retention.md) for the identity and cleanup
boundaries.

### Completed sources after a worker restart

(Refs #3404, AI-synced 2026-10-27.) After a completed issue, MR-rework or
self-improvement run is released, the worker cleans up the completing source on
disk. After a worker **restart** it does so only on durable proof that the worker
itself recorded when the run ended. Everything else is kept, for both Claude and
Codex runs.

**Retired automatically after a restart.** A source whose flight ended with its
worker-owned tails joined and which was **published**: the worker sealed the Codex
executor (or, for Claude, classified the source) and wrote an authenticated
record, a fence in the bare repository's recovery journal and a per-source slot
under `<dataDir>/.uzi-authority`. On restart the worker checks that proof before it
looks at the clone, and only then removes the clone, the fence, its paired skills
directory, the bundles and the records, in that order. It writes a `retired` tombstone for the
path once the removal is confirmed. The existing receipt, custody, quarantine and
execution checks above still apply.

**Retained until a guarded operator discard:**

- sources written before this change, or with no authenticated record;
- sources the worker could not publish (a seal or cleanup that did not complete,
  a changed HEAD or root set, a cohort that no longer matches);
- mixed or partly rewritten records and a record that fails authentication;
- a source whose worker crashed before it published, or whose slot is still
  `active`.

The worker neither guesses at these nor scans for processes to prove them.
Retained sources keep their metadata and artifacts, with no time limit, size cap
or disk-pressure reclaim, so retained bytes can grow without bound. Free space on
the data volume yourself. The only way to remove one is the guarded
[retained-source discard](#retained-sources-with-no-open-hold-worker-local-inspect-and-discard)
and its checks. There is no force-clear: a source blocked by anything else
stays retained until compatible tooling or that discard can address it.

**What an operator must provide.**

1. **One worker per data directory.** The worker takes an exclusive lock on
   `<dataDir>/.uzi-authority/worker.lock` in `main.ts` before the runner tmpdir is
   prepared, the worker registers, or any sweep or admission runs (with
   `UZI_EPOCH_LOCK=1` the pod-epoch bootstrap runs first). A second current
   worker on the same data directory, a missing util-linux `flock`, a data volume
   that is not local ext4 or XFS, or a missing procfs descriptor path makes
   startup fail with an authority refusal. The `UZI_DATA_DIR` path must be
   absolute and normalized: acquiring the lock refuses a trailing slash, a `.` or
   `..` segment, and a symlink as the final path component. A symlinked parent
   directory or a bind mount is not caught there, because it reaches the same
   lock file. The authority store then refuses any spelling that is not its own
   canonical real path (and the enrollment's recorded data root), so a worker
   started through such an alias runs, but every protected source operation
   (admission, publication, retirement) is refused. Set `UZI_DATA_DIR` to the
   canonical real path.
2. **Indefinite blockers.** An operation that was in flight when a worker died
   (a deletion helper, a shared Git ref update) leaves a record that blocks
   reuse of its footprint, up to the whole repository's bare, until it is
   resolved. Neither a worker restart, a missing process nor an elapsed time
   clears it.
3. **Durability cost.** Publishing a completed source waits for `N + 7` disk
   flushes for a cohort of N records (N record files and the run directory, the
   fence's config file and bare directory, and the slot file and directory plus its
   head shard file and directory). Retirement writes the slot a fixed number of
   times whatever the cohort size; in the test fixture (three records with a
   skills directory) that was 32 slot flushes plus one run-directory flush. Nothing
   is flushed on ordinary command or model admission.
4. **Rollback and upgrade.** Cut over with the old workers quiesced. A bare
   repository whose completing journal carries the new fence is refused by an
   older worker: it will not attach, recover or discard that journal. Rolling a
   worker back past this change leaves those runs' sources unreachable until a
   current worker runs again.
5. **Join token.** The records are authenticated with a key derived from the
   worker join token. Changing the token on a reused data volume makes the
   existing records fail authentication, so they are retained and not trusted.
   No token-rotation path ships.
6. **Slow uploads delay other runs' authority waits.** The per-transaction authority
   lock (`<dataDir>/.uzi-authority/authority.lock`) is
   held across a recovery capture cycle, including its bundle upload (it must be
   taken before the per-record capture-cycle lock, so it cannot be released
   during the upload). One run's slow upload therefore holds up every other
   operation on the same worker that needs the lock. Those waits are bounded; for
   example, a flight boundary waits at most its Codex boundary deadline (or the
   remaining maintenance budget, if shorter), recovery capture cycles wait at most
   the remaining maintenance budget when one is running (otherwise the lock's
   default wait of 10 minutes), and the retained-source discard waits at most
   30 seconds. When the deadline expires the operation does not run and fails
   with an `authority lock timeout` refusal (the typed `AuthorityLockBusy`, an
   `AuthorityRefusal` whose message is unchanged); a wait ended earlier by its
   cancel, shutdown or maintenance signal rejects with that abort instead.
   Nothing guarded runs in either case, and nothing is changed by it. The discard then ends in `internal_error` and its claim gate is
   reopened; other callers handle the refusal at their own site (for example,
   owed-head reconciliation logs it and keeps the extra pins). Ensure uploads
   have enough bandwidth to finish within those bounds.

**Not covered.** Docker containers that bind the clone and other writers the
worker does not register are outside this proof (the join the worker records does
not include Docker teardown). Claude runs rely on the existing Claude process and
quiescence checks, not a terminal proof. Reclaim, custody and the
process-proof / daemon pending-create residual described above are unchanged.

### Task checkpoint recovery

Checkpoint keys identify the broker's recovery ref separately from the work
branch. The existing keys stay exactly `agent/issue-<iid>` for issue runs and
`uzi/self-improve/<run-id>` for self-improvement runs. A prompt run uses
`uzi/prompt-<run-id>`, derived server-side, so an owner pause parks it on a
published checkpoint like an issue or self-improvement run. Like a
self-improvement run, a prompt run that published committed work can no longer
finish report-only: it fails rather than orphan the checkpoint, so land the
work as a merge request.
An enrolled task uses
`uzi/task/<its-own-run-id>` as its key. A root task works on that same-named
branch; a review or then-fix descendant inherits the validated root's
`uzi/task/<root-run-id>` work branch while keeping its own checkpoint key.
Distinct descendants therefore do not share checkpoint refs.

Enrollment happens on a fresh claim by a compatible API and a worker advertising
`task_checkpoint_coordinates_v1`. The server freezes an immutable
`checkpoint_coordinates` snapshot of the authorized work branch, checkpoint
key and validated lineage. Legacy active tasks are not converted in place.
Invalid lineage remains unsupported; an old worker receives no descriptor and
cannot claim or readopt an enrolled task. A legacy, unenrolled task retains its
existing branch-based execution without gaining task checkpoint publication.
See [rollout and rollback](./configuration.md#task-checkpoint-rollout-and-rollback).

**The descriptor is an authorization marker, not evidence that work was saved.**
With verified no-write evidence, a task can continue from its inherited branch.
A confirmed checkpoint anchor that is unavailable or mismatched, or an unresolved
write without independently verified recovery evidence, fails closed and retains
custody. An owner stamp alone does not resolve an uncertain write.

Ordinary checkpoints preserve committed work. Dirty tracked and untracked work
requires the existing verified recovery-capture overlay path; task enrollment
does not add dirty-tree bytes to ordinary checkpoint publishes. Existing source,
generation, custody, retention and compare-and-swap checks remain in force.
Review-only runs push nothing, and task branch/MR finalization is unchanged.

### Published checkpoint refs

Here, `<checkpoint-key>` is the key described above, which may differ from the
work branch. Descendant tasks use distinct keys, so sharing a work branch does
not by itself require supersession.

A finished run that already published a checkpoint to your forge keeps that
ref, `refs/uzi-checkpoints/<checkpoint-key>`, for as long as any of its custody
holds is still open — a failed or cancelled run, but also a completed run
that still has an open hold from an older generation of the same run. It's
not deleted the moment the run ends, so the published copy stays reachable
even if the worker and its disk are gone. Once every hold on the run is
released or discarded, uzi removes the ref.

If you start a new run using the same checkpoint key while the old ref is still held,
uzi normally moves the old tip out of the way rather than blocking your
new run: it creates `refs/uzi-recovery/<run-id>` pointing at the old run's
tip, frees `refs/uzi-checkpoints/<checkpoint-key>` for the new run, and keeps the
old ref around under its own name until that run's holds are resolved. A
stuck supersession — for example, the checkpoint ref is not actually at the tip
its record names — is the exception: it can refuse your new run's
checkpoints until the old run's holds all release, rather than blocking
just the one publish that hit it.

`uzi run recovery <run-id>` shows which ref uzi's record names for a run's
checkpoint, its tip commit, and its retention state — so you usually know
whether to fetch the checkpoint ref or the recovery ref. It can lag briefly
during an in-progress supersession, or leave a stray ref untracked in a
narrow window described in
[ADR-1810](../adr/1810-checkpoint-retention-follows-custody.md#consequences);
when in doubt, check both refs on your forge. Fetch either directly from
your forge into a local branch; a bare fetch only sets `FETCH_HEAD`, which
the next fetch overwrites, so the commit could become unreachable once uzi
deletes the ref:

```sh
git fetch origin refs/uzi-checkpoints/<checkpoint-key>:refs/heads/recovered/<run-id>
git fetch origin refs/uzi-recovery/<run-id>:refs/heads/recovered/<run-id>
```

The ref disappears once the run's last hold is released (automatically, by
settlement) or discarded (`uzi run discard`) — the same custody lifecycle
that governs the recovery archives above.

## Automatic discard after the recorded PR merges

For a completed run at generation G, uzi can automatically discard earlier OPEN
custody holds (generation < G) after freshly verifying that the run's own recorded
PR/MR is merged. The server rechecks the exact owner, repository, connection,
project, forge, base URL, MR, run and G under locks. Open, closed-unmerged,
unknown, unreadable, wrong-IID or drifting evidence leaves custody retained.
Historical cached-merged and issue-less runs can qualify, but cached state alone
is insufficient. This policy includes prior recovery aggregates that are not
ancestors of the merged work; it does not prove their work was published.

The discarded holds leave the existing custody count and decision hotlist.
Preparing, uploading and needs-action captures are discarded with partial-byte
cleanup. **Available archives survive** with their prerequisites, expiry policy
and export eligibility. The audit records `merged_predecessor_discard`, not
ancestry proof, archive FINAL coverage or a publication receipt.

Hold discard grants no new worker source-deletion authority. Existing retention
guards and the [worker-local operator procedure](#retained-sources-with-no-open-hold-worker-local-inspect-and-discard)
remain; clearing custody has existing owner-discard lifecycle consequences and
adds no worker/PVC fence or retention guarantee. Physical local-source and
available-archive disposal previously promised by Option D remains **deferred**
to #2823 and #1373. This is partial, nonclosing #2506; see
[ADR-2506](../adr/2506-merged-predecessor-discard.md) for polling and rollout limits.

### Approved policy amendment: later same-issue merged run (2026-10-30)

The approved #3654 policy adds a narrow exception for failed/cancelled issue runs with a
positive own issue number, SQL-NULL recorded PR/MR and no `worker_active_runs`
claim at any generation; `run_timeout` failures do not qualify. A distinct completed issue run
of the same owner/repository/own issue, created strictly after the target's finite finish time,
may serve as witness when its exact recorded PR/MR is freshly verified merged.
Any eligible witness suffices; cached MR state does not.

Locked rechecks refuse identity drift, a nonterminal run matching that issue
(including continuations, pool-wait and task runs), uncertain/shared dependencies,
or a `prepared`, `invoked` or `create_unknown` publication on any target hold
at any generation.
A valid released ancestry transfer within the terminal target stays unchanged
and does not veto discard. Eligible OPEN holds through the target's terminal
generation may be discarded, intentionally losing unique nonancestor, untracked
or sibling work; this is not proof of preservation.

Available archives keep bytes, prerequisites and their existing expiry, without
a fresh retention window. A created, unacknowledged orphan with no receipt
reference may be deleted through existing cleanup once no OPEN hold remains;
acknowledged publications keep their existing TTL, and receipt-referenced publications keep their existing cleanup protection.
There is no new worker deletion authority or source/PVC guarantee. Same-run
Option D above, including issue-less runs, is unchanged.
Generations are independent across runs:
target A1 or A3 can qualify with witness B1. Non-ready capture settlement and
partial-chunk cleanup commit atomically with discard. See the
[ADR-2506 amendment](../adr/2506-merged-predecessor-discard.md#amendment-2026-10-30--same-issue-merged-witness-3654)
for complete eligibility, conservative residuals, accepted races and bounded
polling; immediate or eventual backlog convergence is not promised. Late MR
reconciliation or a new live run inserted after the locked recheck remain
accepted races; observed before that check, they refuse discard. Timeout targets
and stalled prepared publications remain protected. The shared 30-second phase
allows 100 repository visits and 100 transaction attempts, with five-second
fresh forge observations. Inventory limits bound fetched work, not all SQL scans
or production cost; forge response decoding has no new byte bound.

## Automatic settlement of an older held generation

The ancestry settlement below applies to legacy, unguarded holds. Outside the
[merged-PR server-discard exception](#automatic-discard-after-the-recorded-pr-merges), guarded
holds use the [final inventory disposition](#guarded-inventory-and-final-custody-transfer)
above; the completed-publication exception settles only the completing generation,
not an older adopted generation. Publishing one adopted head does not settle
that older generation's divergent inventory.

When a run is resumed on the same worker (after a rate-limit park, a
recovery restart, or a similar restart), the new generation may adopt an
older generation's committed work as its starting point. If that older
generation still has an open custody hold and the resumed run goes on to
publish, uzi can release the older hold automatically once it can *prove*
the older work is actually contained in what got published — you don't have
to notice and discard it by hand.

The worker never decides this itself. It reports the candidate commits — the
older generation's recorded source, the commit it adopted, and the head it
pushed — and the server checks them against what it has on record (an earlier
recovery capture of that hold, or the completed run's permitted head, when
either exists). The server then asks your forge whether each candidate is an
ancestor of the branch's current published head, using the forge's own
comparison API. Only a positive, unambiguous answer releases the hold. A
rate-limited, erroring, or inconclusive answer, or a run whose state changed
underneath the check, keeps the hold open and the worker retries later with
backoff (up to a bounded number of attempts); a definite "not contained", a
candidate that contradicts the server's record, or a branch that no longer
exists stops automatic settlement for that hold. Before reporting anything,
the worker also checks locally that the older generation's recorded source is
contained in the commit the resume adopted. When it isn't (for example, a
resume that restored uncommitted parked work from a `wip(park)` checkpoint),
that hold gets no settlement attempt from this resume, and a later resume
settles it only if the commit it adopts contains that source; otherwise it
stays open for `uzi run export` or `uzi run discard`. A hold that settlement can't clear behaves
exactly like any other open hold: it still shows up under **Recovery
archives**, and you can still resolve it yourself with `uzi run export` or
`uzi run discard`.

The resumed run doesn't have to finish first. While it is still running on the
same worker, each checkpoint the server confirms it published (or, for a task
run, its pushed branch) lets the worker ask for the same proof early. The
server checks the candidates against the checkpoint or branch it derives for that run,
not a ref the worker names, and releases the older hold only if the run is
still live on that worker at that generation. A run that was cancelled,
reclaimed, or moved in the meantime keeps the hold. An older generation taken
by a *different* worker is never settled this way; it waits for you or for the
completed-run check above.

**Known limits.** A retained re-claim, which starts a later generation while an
older generation's guarded (inventory) hold is still open, does not yet settle that
older hold in production. The code exists but is switched off until a proof that no
leftover command-user process can still write into the older clone is built, so
those holds stay open and counted toward the admission limit exactly as before.
To resolve one, first preserve its work with `uzi run export` (export saves the
evidence but does not settle the hold), then apply a separately authorized
disposition such as `uzi run discard`. The worker logs `command_uid_unproven` when
it skips. Enabling the pass will require a separately reviewed proof contract, not
just removing the switch. The quiescence check used before an ordinary terminal
inventory FINAL has the same blind spot for command-user processes; it is a known
gap, not yet closed.

Even once enabled, the pass carries an accepted residual: the scoped quiescence scan
does not see an unmarked process running outside the clone, so writes such a
process makes after the last proof can be missing from the archive even though the
hold is released. This is a disclosed limit, separate from the command-user gap that
keeps the pass switched off. See the
[ADR-1296 amendment](../adr/1296-durable-run-recovery.md#amendment-2969-predecessor-guarded-hold-settlement-is-built-and-disabled-in-production).

## Reviewing and resolving held work

Once the **admission units per owner** limit (the *Admission units per owner*
limit above: default 8, the admin setting `custody_hold_limit`)
is reached, uzi pauses admitting **new** runs subject to
custody admission for you. Hold-free Plan and Code checker children
(`kind = 'cross_check'`) in both harness families are exempt; judges and jobs
gain no exemption. Checker claims still require eligible owner identity,
current parent/generation/round, deadline, protocol, vault, credentials,
checker slots and workers (see [Cross-check](./cross-check.md)).
A run that was interrupted and requeued while it has 1 to limit-1 of its own open
holds keeps resuming; once that one run alone holds the limit, it is not started at all
(a per-run bound that applies even when you are below the owner limit; discard or settle
that run's own holds to free it).
The Overview's **Held work** card always shows your custody admission unit
use, how many held sources need a decision, and how many runs are blocked. When
the owner limit is reached, or when a queued run reaches its own hold limit,
the card shows the corresponding warning tone. When at least one hold needs a
decision, it also shows a **Review held work** link. If you connected Slack, then when the owner limit is
reached you also get one coalesced direct message per blocked episode (not one
per run) carrying your open-hold and blocked-run counts, a link to the surface,
and the exact discard command. A queued run that reaches its own bound instead gets
a threaded per-run run-health nudge on entry (subject to the nudge cooldown; see
[Slack](./slack.md)). In the per-run case the alert says a queued run has reached
its own custody hold limit and points to `uzi run recovery <run>` and
`uzi run discard <run> --hold <id>`; it does not mean the owner is at capacity, and only the
affected runs wait. The per-worker **retaining work** pills stay as
row context.

The **Workers** settings page is where you resolve them: the holds that need a
decision (and MAC-rejected terminal records) are grouped by worker with the run
it came from, its claim generation, and a state that separates them from normal
active protection. Each row offers the right action for its state:

- **Export archive** — download a ready archive (same bundle as `uzi run
  export`). Downloading does not itself release custody. Legacy holds can
  release automatically when an archive becomes ready; guarded holds await
  a verified final disposition even if an archive is available; prerequisites
  prevent archive-backed final custody release unless they are pinned and the API
  confirms the pin at release time. Eligible completed runs can
  instead release through the separate completed-publication proof below.
  An Export-only row is not proof that guarded custody has closed.
- **Discard held work** — for a hold whose source may be the only copy (no
  ready archive can restore it), permanently release custody so the worker
  and its disk can be torn down. The confirmation names the run, worker, and
  claim generation, and warns that this can destroy the work for good.

On the run page, the **Recovery archives** section offers **Export archive**
and, once you have a copy, **Delete archive** — archive-artifact cleanup that
is deliberately distinct from discarding a held source. Deleting an archive
while its hold is still open does not resolve custody; left untouched, a
non-final or legacy archive expires after its retention window. A selected
final guarded archive follows the worker-deletion retention rule above.

At or over the limit, the surface also shows an **Admission information**
section so you can see what is consuming capacity without needing a decision.
**Counting toward the limit** lists the non-decision holds the server confirms
it counts, each with its run link, claim generation, worker, and the reason it
counts (for example, no live claim backs it). A run's generations on the same
original worker (the current one included unless it backs a healthy live claim, which counts 0) count as one unit: one row is the counted representative and the others
are listed under "Counted with another hold" with the label "Counted once with this run's
other holds on the same worker" (`uzi run recovery` prints `not counted (same_run_group)`). These rows are read-only: this is
visibility only, and adds no new way to release or discard custody and changes
no accounting. **Admission membership not reported** lists holds from an older
server that does not report membership; uzi never infers it, so an unreported
hold is unknown rather than uncounted.

From the CLI, list a run's holds and captures with `uzi run recovery
<run-id>`, then discard one exact held source:

```sh
uzi run recovery <run-id>
uzi run discard <run-id> --hold <hold-id> --yes
```

`uzi run discard` targets one exact hold, prompts for confirmation
interactively, and requires `--yes` when there is no terminal. It never
touches a ready archive or any other hold. See
[the CLI reference](cli.md#recovering-unpublished-work-uzi-run-export) for the
`uzi run export` flag and exit-code contract.

### When a terminal record fails authentication after restart

Recovery shows the fixed diagnostic:

> terminal record rejected after restart (MAC failure); completion is unverified; see run recovery for source custody

A MAC-rejected terminal record supplies no trustworthy outcome: it cannot
authorize outcome replay, completion, a terminal lease renewal, or an extra
finalize-resume allowance. Ordinary requeue policy still applies; if that
policy reaches exhaustion with no recorded recovery evidence or unresolved
custody, its failure origin stays `worker_lost`, with the
rejection prose above. This is an unauthenticated record, distinct from a
trusted unsent outcome protected against a second execution.

The open hold for that originating worker and exact claim generation G
stays in custody. An OPEN hold for `recovery_wait` /
`worker_requeue_exhausted`, `retained_recovery_exhausted` (timed or held),
`retained_recovery_adoption_failed`, or `retained_continuation_unwitnessed` reports `source_only`, or `needs_action`
if its latest
capture failed, before archive readiness or capture progress is considered.
The same narrow OPEN-hold exception applies to `worker_memory_pressure` at
`recovery_wait`; this worker-loss example does not make a rejected record
memory-intervention evidence. Discarded/released precedence remains unchanged. An
available archive remains exportable; a latest preparing/uploading capture is not
yet downloadable, and an earlier archive may omit latest worker-local work. These
capture facts do not settle the owner decision or implicitly release custody.
Other terminal holds without a verified available capture report `source_only`,
rather than `active_protected`. An open inventory-guarded hold also reports `source_only` while an
archive is downloadable: coverage may be incomplete, or the archive may require
external commits even when it covers every root. Availability does not settle
custody. Recorded evidence or uncertainty at exhaustion holds the
run for owner Resume; the MAC rejection grants no extra allowance. Absence of
recorded evidence does not prove absence of unrecorded worker work:

> no recovery archive; custody of worker `<name>`'s local source is retained (export unavailable; it may be the only copy)

A rejected record cannot supply a source head or make an archive exportable.
Export is offered when a capture is available, including a thin capture; a
pin alone is not an archive. Export still requires a bound byte manifest and a
successful download. Export verifies bytes only;
verify Git dependencies in the destination clone before import or source discard.

The worker negotiates `terminal_rejection_report` through registration's
`protocol_features`. Without support it sends neither the diagnostic POST
nor the custody GET, retains local bytes, and logs the unsupported state
once per unsupported episode. A strict-decode rollback clears the shared
feature set, disabling these requests until support is negotiated again.

Hold discard changes database custody; it does not repair the worker journal.
The worker periodically checks custody with a fresh GET scoped to immutable
owner, originating worker, run, and generation provenance. Cleanup requires
a complete, nonempty exact-generation hold set, all released or discarded,
and no open sibling-generation holds on that worker. It also requires local
quiescence under admission and run locks: no admitted or active execution.
Together these checks permit deletion of only the exact observed bad-MAC
terminal files, rechecked for unchanged device, inode, hash, and MAC failure.
A diagnostic POST acknowledgment, missing hold, error, or elapsed timer
does not authorize deletion. This cleanup does not repair other journals
or delete source clones.

### When retained work blocks a new run on the same branch

A new run can be refused because the worker's recovery journal still names a
clone belonging to another run, with a message such as
`refusing to replace a retained clone owned by another run`.
Orphan reclaim checks that older owner before freeing the new run's path;
a terminal status alone does not make the older work disposable.

1. Use the diagnostic's `owner_id` to find the owning run's claim holds in
   **Workers** settings or `uzi run recovery <run-id>`. Check the originating
   worker and generation for each hold: a run that finished on another worker
   can still have an older hold here. The events contain no `hold_id`; use
   the existing recovery view to identify it. A `source_only` hold without an
   archive may be the only copy, including dirty or untracked files.
2. Confirm the owner is terminal and belongs to the same repository and branch
   lineage. The worker derives that branch from the owner's run identity;
   for merge-request rework (`mr_rework`), it uses `pipeline_ref` even when
   the stored branch is null. This comparison is not forge ancestry proof.
3. Rerun with a worker containing this fix so its existing verification can
   quarantine canonical residue, retain a proven attempt clone in place, or
   confirm the source is already absent. The path must match the owner's
   canonical clone or an attempt recorded for that owner in the worker ledger.
   Attempt-enabled workers also require their scoped capture quiescence check
   to pass; this does not promise process quiescence on unwired workers.
4. If reclaim still refuses, retain the source and custody hold and investigate
   the named guard below. Do not manually delete the clone, edit its journal,
   or discard the hold as a repair. Hold discard changes database custody;
   it does not repair the worker journal. Known commits pushed to the forge
   do not prove dirty or untracked bytes disposable during orphan reclaim.

This reclaim does not request custody release. The server-proof automatic
settlement described above governs eligible legacy holds. Guarded source
retirement requires final inventory acknowledgment or the separate exact-generation
completed-publication authority; orphan reclaim itself supplies neither.

#### Reading orphan-reclaim diagnostics

These worker events identify the failed guard or completed disposition:

| Event | Level | Meaning |
|---|---|---|
| `orphan_reclaim_refused` | warn | Reclaim stopped at `stage` for `reason`; keep the held work and investigate that guard. |
| `orphan_retirement_failed` | warn | Canonical retirement failed at an inner stage, with `canonical_retirement_failure`; inspect its safe `errno`. |
| `orphan_reclaim_succeeded` | info | `stage: complete`; `reason` is exactly `quarantined`, `retained-in-place`, `source-already-absent`, or `completion-retired` (the fenced owner source was retired through the certified completion chain and the successor re-admits). |

| Refusal stage | Reasons and investigation |
|---|---|
| `classification` | `http` (check `http_status`), `transport_unknown` (check connectivity), `nonterminal_owner` (owner is not terminal), or `repo_mismatch` (different repository). |
| `identity` | `malformed_identity`: owner identity cannot be derived, including an unknown run kind; reclaim fails closed. |
| `branch` | `branch_mismatch`: owner-derived branch does not match the blocked branch. |
| `path` | `path_error` or `path_mismatch`: owner path verification failed or ownership was not proven. |
| `quiescence` | `quiescence_blocked` or `quiescence_error`: the scoped capture check blocked or failed. |
| `attempt_ledger` / `attempt_journal` | `attempt_release_failure`: recording retained attempt state or clearing its journal failed. |
| `retirement` | `canonical_retirement_failure`, or `attempt_release_failure` when attempt validation falls through to this generic stage. |
| `completion_handoff` | The owner's journal carried a completion-source fence. `completion_retirement_pending`: the certified retirement is not ready, so the successor stops without failing (see the retained stop above); when its subreason is `pair_changed`, the successor stopped after exhausting its two allowed re-admissions. `completion_retirement_refused`: the outward refusal for an invalid or unsupported fenced source in retire mode (a retire-mode `not_completion` carries subreason `fenced_source`), or a journal that changed under the call (`pair_changed`, the successor re-admits). |

Inner retirement stages are `journal_read`, `journal_validation`, `containment`,
`holding_parent`, `rename`, `retained_copy`, `intra_device_rename`, and
`journal_clear`. The worker validates the old owner/path pair under the bare
repository lock and does not clear a successor's journal. For canonical
retirement, success describes retained quarantine or confirmed source absence
established under that lock,
not merely a retirement call returning. A completed quarantine stays retained
if a later journal clear fails; reclaimed attempt bytes stay in place and are
excluded from the former retention sweep. Since #1858, automatic retention
deletion is disabled for disposable-kind attempts, shared own-key residue and
orphaned skills on every worker. A refusal after a move or copy need not restore
the original layout.

The new events carry `event`, `stage`, `reason`, `claimant_id`, `owner_id`,
`repo_id`, `path_shape`, `path_fingerprint`, and `errno`, plus an optional
`retirement_subreason` from a closed set (anything else is written as `unknown`):
`fenced_source` (a fence refused an uncertified clear), `pair_changed` (the
owner/path pair changed or the re-admission bound of 2 was passed),
`completion_pending`, `completion_preflight_retained`, `completion_uncertain`,
`authority_busy` (the authority lock wait ran out), `published_source_retained`
(a fenced journal with retained sources was kept, never detached),
`remediation_retained` (the predecessor's source is held under secret-scan remediation; see below),
`completion_unverified`, `completion_unsupported`, or `unknown`. It carries no
error text or paths. IDs are UUID strings
or `invalid`; path shape is `canonical`, `attempt`, or `unknown`. The fingerprint
is a 64-hex SHA-256 digest of the path, with 64 zeroes if hashing is unavailable.
`errno` is allowlisted or `unknown`; optional `http_status` is an integer from
100 through 599 supplied for a classification `RequestError`, without its
response body. Logging and hashing are best effort; an event may be absent.

These new events omit raw branches, journals, paths, status/kind values, error
messages, stacks, HTTP bodies, and credentials. They do not rewrite historical
logs or apply to ordinary terminal discard cleanup. A recurrence supplies safe
IDs, a path digest, stage, and available HTTP status or errno for investigation;
it does not establish the cause of the historical refusal in
[issue #1848](https://github.com/vtmocanu/uzi/issues/1848): the supplied report
lacked the deployed worker revision, classification request status, and
underlying retirement error.

A successor run can reclaim an orphaned attempt whose predecessor is terminal (for example
cancelled) while the predecessor's source is held under secret-scan remediation. The worker then
does not start the agent and touches nothing of the predecessor. It emits `orphan_reclaim_refused`
with `remediation_retained`, sends a status message naming only the predecessor run id, and parks the
run for you at `recovery_wait` / `retained_recovery_adoption_failed`. The message says the agent did not
start and the source requires review. **Resume** on this worker holds again and adds at least one
open custody hold while this run's own open holds are below the custody hold limit (at the limit,
Resume creates no further claim or hold); **Cancel** ends the run and leaves its open holds for you to discard.
Run `uzi run recovery <predecessor-run-id>` to inspect the predecessor. Resume grants no remediation
authority, and this page names no route that disposes of the remediation. This
predecessor-remediation hold carries no `recovery_wait_detail` (#4177 classifies only the
adoption refusal, not this hold or the unsupported-predecessor hold below), so it also shows no
reason or finding evidence (#4918 covers only the two classified details). While held or queued, the
run's holds count toward your [custody admission limit](admin-settings.md) (`custody_hold_limit`; its generations on one worker count as one unit), and a
held run blocks its worker's upgrade or drain. If the api does not support the park, the worker does not
park and the message says so; the run is then handled by the ordinary requeue paths. A worker restart
consumes a requeue, so repeated restarts end at `recovery_wait` / `worker_requeue_exhausted`,
unless the run's own open holds reach the custody hold limit first; it then stays queued (not an owner park) with the per-run reason
"this run has reached its own custody hold limit; retained holds still protect its work; resolve or discard this run's own retained holds to let it start".
Resume does not bypass that bound and creates no further claim or hold; discard or settle the run's own holds to free it.

### When a restarted worker continues from a saved pin (independent restore)

If a worker process dies and the run is claimed again, the earlier attempt (the
predecessor) can still be owned by the dead process, so the new claim cannot take
its clone over. On a Docker Compose worker uzi can then start a **fresh attempt**
from the run's verified saved work instead of stopping. It does not fence, read or
reuse the predecessor.

**When it happens.** Only for an eligible attempt-path predecessor,
normally Docker-wired, or an unwired key already in the supported persisted attempt
mode, and only when all of these hold: the worker is a Compose worker (a hosted
Kubernetes worker is not supported); the run is an issue, MR-rework or self-improvement
run with guarded recovery; the dead worker was started by a build that wrote a
per-process boundary record (a worker started by an older build has none, so its
predecessor is never restored); and the run has exactly one saved pin for the
generation that died, whose checks all pass. Any other case is a refusal. A fresh
unwired (no Docker-in-Docker) key keeps canonical clone paths, so its predecessor is
the canonical unsupported class below.

**Unsupported predecessors are held for you.** Three classes are positively
recognised and refused before any source effect, and are parked when the earlier checks
pass: a **canonical** predecessor (its journal names only the run and the canonical
clone path, with no attempt id, and its slot is active under another worker process with
no pending footprint or publication; a journal that carries an attempt id at the
canonical path is still refused as `predecessor_path` and not parked), a predecessor
seen from a **hosted** worker (this worker is a hosted pod with a valid boundary record
of its own; a hosted predecessor reached from a Compose worker is refused as
`hosted_restore_not_delivered` and not parked), and a predecessor of a worker process
with **no boundary record** (started by an older build; parked only once the saved-pin,
attribution and own-record checks pass, so with no pin or several pins it is refused as
`no_eligible_pin` or `pin_ambiguous` and not parked). If the api supports it (it advertises
`recovery_cause_retained_recovery_adoption_failed`), the run parks for you at
`recovery_wait` / `retained_recovery_adoption_failed` instead of requeueing into the
same refusal: Resume claims again and holds again unchanged on this release and adds at
least one open custody hold while this run's own open holds are below the custody hold limit (at the
limit, Resume creates no further claim or hold), and Cancel ends the run. Without that
capability the refusal is the ordinary nonterminal stop described below. Like the predecessor-remediation hold, this
hold is unclassified: its `recovery_wait_detail` is NULL. The park
changes no predecessor bytes (journal, slot, clone, HOME and provision directories stay
as they were) and reaps nothing. Here the cause has a third meaning: continuation was
refused because this release does not support the predecessor, not because an adoption
was attempted, so no `adoption_failed` blocker is persisted and no quiescence is
proven. The feed shows `Independent continuation was refused before any source effect:
this release does not support this predecessor (<class>).` The worker log records
`restore unsupported predecessor held`. An owner-held hosted run blocks its worker's
ordinary image roll until you cancel or discard it. The CLI and web descriptions of this
hold name this third meaning; in this release the watcher skill's description still covers
only the cause's earlier two meanings (presentation deferred,
[#4000](https://github.com/vtmocanu/uzi/issues/4000)).

This is a behaviour change for hosted workers, canonical predecessors and predecessors
started by an older build. Before this release, a claim that found its predecessor still
owned by a dead process failed with `preservation_failed`. Now, on the normal running
path with active-run snapshots, those classes are parked for you as described
above when the qualifying checks pass (and the api supports it). Every other refusal, and those classes on an api
without the capability, keeps the ordinary accounting: the claim stops without failing
and its cost depends on the path (see "What it costs"; details in
[ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md#amendment-2026-11-08--3644-independent-restore)).
Without active-run snapshots, a first foreign-active predecessor refusal with no restore entry keeps the old `preservation_failed` outcome. An existing restore entry still stops the claim nonterminally; turning snapshots off after a restore does not enable legacy recovery (known limitation [#3999](https://github.com/vtmocanu/uzi/issues/3999)).

**What you see.** The run feed can show one of two worker lines (some stops put
nothing on the feed, see below):

- `independent restore: a fresh attempt was seeded from the verified pin`, followed by
  `continues from verified saved work at pin <id> (generation <n>, sha <sha>); later
  unpinned edits may remain only in the retained predecessor on the worker (not
  measured); merging closes only the server custody holds; the retained predecessor's
  worker-side copy stays until the owner's guarded discard`.
- `independent restore refused (<reason>); the retained predecessor is kept and the
  run is not failed`.

A refusal is not a failure. Nothing is written to the predecessor and its work is
kept. The worker log records `independent restore refused; predecessor retained` with
the reason. The composite stop (`restore entry present; claim stopped`), the
seeding-disabled stop and a post-seed handoff failure put nothing on the feed; they
are in the worker log only. Back the work up first when a run is held for you. A Cancel you already issued is honored before anything is written. That
check is a bounded best-effort read: if the read fails, the worker logs that it stops
without cancel and stops nonterminally.

**What it costs.**

- Edits the predecessor made after the pin are not carried into the new attempt, and
  how much that is has not been measured.
- Every refusal other than the parked unsupported classes is a nonterminal stop with
  server-side charging, and its per-crash cost is conditional. On the running path a
  claim is charged a requeue, up to `RUN_MAX_REQUEUES`, then the run parks at
  `recovery_wait` / `worker_requeue_exhausted` when custody is uncertain; only you can
  then Resume or Cancel it. A claimed-but-never-started continuation can consume
  uncharged generations, up to the run's own hold-admission bound, or park at the
  server-only `retained_continuation_unwitnessed`. A custody-blocked queued run on a
  live worker can stay queued even at the cap: there is no universal hold at the cap.
  Each accepted generation opens a custody hold that counts toward `custody_hold_limit`.
  A parked unsupported run holds the predecessor's hold and the current generation's,
  and an owner Resume adds a claim and a hold (except at the run's own custody bound, where Resume requeues the run but creates no claim and no hold).
- The restore uses the single ordinary pin record of the dead generation. Several
  records refuse with `pin_ambiguous` and none with `no_eligible_pin`. Choosing among
  several records, and preferring a finalization pin, are not implemented.
- The predecessor's hold stays open and counts toward your
  [custody admission limit](admin-settings.md) (`custody_hold_limit`, as part of one admission unit with the run's other generations on the same worker) until you
  discard it. The generation's final acknowledgment, settlement and report retirement
  all refuse while it is open. Merging the PR closes only the server custody holds; it
  never deletes the predecessor's copy on the worker. The server's verified-merge
  discard closes only server holds, and also discards those holds' non-ready captures.
- The restore keeps the new attempt's HOME separate (`agent-home/<run-id>.g<n>`), so
  the predecessor's HOME is never touched.
- A retained predecessor also blocks other restores on the same repository. Before it
  restores, the worker checks every attributed source in the run's bare repository,
  and a source still marked active under another worker incarnation refuses with
  `census_foreign_active`. Only the predecessor being restored is excluded. So until
  you discard a retained predecessor, even one whose new attempt has already finished,
  no other run on that repository can be restored independently; those runs are
  refused instead. Ordinary fresh claims do not run this check.

**How to release it.** Discard the new attempt's retained source first, then the
predecessor's. Both guarded discards require the run to be terminal
(`run_state_not_terminal` otherwise). Use the guarded worker-local inspect and discard described in
[Retained sources with no open hold](#retained-sources-with-no-open-hold-worker-local-inspect-and-discard)
and `uzi run discard <run-id> --hold <hold-id> --yes` for the server hold (see
[the CLI reference](cli.md)). Run `inspect` first and read its disposition; never delete a clone by
hand. Inspect, discard and `run discard` stay owner-guarded; nothing here is automatic.

**Limits.** Rolling back to any build before the restore-enabling release after a
restore is unsupported (v0.87.0-rc.3 to rc.5 lack the restore code too; the
compatibility proof executed the rc.2 sources specifically). rc.2 can write a reservation and a `preservation_failed` blocker into the predecessor's
journal and delete the predecessor's legacy HOME and provision directories once the run
is terminal; it does not delete the new attempt's clone, the predecessor's clone
bytes, owed refs or pins. If rc.2 has reclaimed the predecessor for another run, rolling
forward recognises it and the guarded discards still finish. In the holding-root mode
the predecessor's holding copy is reported and kept and still needs an owner. The
exception is when rc.2's ledger compaction dropped the evidence (a second rollback, or,
in the attempt-path mode only, the new attempt already retired before the rollback): the
roll-forward then refuses and the predecessor's bytes stay (issue #3981 is open). In the
holding-root mode a retired new attempt does not cause that refusal; it still completes. The crash model is process and
container crashes and injected faults only; no storage or power-loss guarantee is claimed.
The boundary record is its own file, published with a non-replacing link, synced and read
back. The seed's ledger append, the seeding and ready entry writes and the retirement
tombstone are Git config renames followed by a sync; the entry writes and the tombstone
are also read back, while the seed's ledger append is only checked indirectly when the
next `seeding` write re-reads the config. Later live successor journal rewrites have no
following sync. The restore exit's atomic config rewrite syncs its temporary file but not
the directory, then the exit syncs. Design and
evidence: [ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md#amendment-2026-11-08--3644-independent-restore).

### Retained sources with no open hold (worker-local inspect and discard)

A retained source can outlive its server hold: the hold was released or discarded,
but a worker-local record (attempt ledger, recovery journal, marker) still names the
clone, so it keeps blocking reclaim or occupying disk. The server views above cannot
show or discard it. The worker exposes a small operator channel for exactly this case:
a read-only **inspect** and a guarded **discard**, run on the worker itself.

Automatic retention reclaim is disabled on every worker (Refs #1858,
retention-only and non-closing); the gated verified-epoch deletion of PRD #3431
is the one coded exception and is off in production (see
[Verified-epoch reclaim](#verified-epoch-reclaim-prd-3431)). Attributed attempts and their paired skills may
use this existing retained-source discard route, subject to all its checks.
Shared residue (`.uzi-residue-*`) and orphaned skills have **no supported generic
reclaim route**. API custody discard alone is not local writer-exclusion proof.
Do not fall back to deleting a source or volume without independent preservation
of protected work and writer exclusion.

The former 3-attempt / 5-residue caps and any-orphan trigger are diagnostic
thresholds only. Known excess (>3 attempts, >5 residue, >0 orphaned skills) can
log `runner clone retention: automatic reclaim disabled`, with a sanitized,
truncated key and observed lower-bound counts/completeness. Observation validates
the parent and is limited to 4096 direct siblings; it does no recursive byte walk.
Overflow or read failure gives partial/unknown evidence. Protection predicates
fail closed; protected-or-unreadable custody makes attempt classification partial
without a second probe. Warning rate is one per hour per full canonical key in a
128-key LRU; restart or eviction may warn again. These are diagnostic bounds,
not storage, identity-metadata or safety-inventory bounds.

No process scan, daemon listing (including repeated clean listings), time, age,
count or disk pressure authorizes retention deletion. Existing canonical
`beforeFree` / `freeCanonicalClonePath` and quarantine are unchanged and retain
the **process-proof / daemon pending-create residual**: a create already accepted
by the daemon can complete after process proof and clean listings. #1860 is the
separate daemon-mediation follow-up; C's registered-process strengthening does
not fix #2852's Docker/unregistered-writer remainder. Current unwired status is
not durable proof that a path was never exposed to a daemon. No new proxy, marker, ledger, API, schema,
configuration flag or infrastructure is added.

- **Socket.** The worker listens on `<dataDir>/ops/retained-source.sock` (a
  worker-owned `0700` directory holding a `0600` socket). There is no TCP listener. If
  the channel cannot be set up the worker logs it and keeps running; the channel is
  then unavailable, not the worker.
- **Invocation.** Run the helper as the `worker` user, with a scrubbed environment and
  the image-owned node binary. `/usr/bin/env -i` plus that binary is why a planted `NODE_OPTIONS`,
  `NODE_PATH` or tsx cache cannot influence it. **Never run the client as root:** the
  client file is owned by the worker uid (the image runs `chown -R worker:worker /app`),
  so running it as root would execute a worker-writable script with root privileges.
  Plain `docker exec` runs as root on compose, and `kubectl exec` has no user flag, so
  under the uid split (the container itself runs as root) you must drop to the worker uid
  first:

  ```sh
  # Docker Compose
  docker exec -u worker <agent container> \
    /usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/node /app/src/ops/retained-source.mjs \
    inspect --run <run-id> --generation <n|none> --attempt <attempt-id|canonical>

  # Kubernetes, single-UID workers (the default, workers.uidSplit.enabled: false):
  # the container already runs as the worker uid
  kubectl exec -c worker <pod> -- \
    /usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/node /app/src/ops/retained-source.mjs \
    inspect --run <run-id> --generation <n|none> --attempt <attempt-id|canonical>

  # Kubernetes, split-UID workers: drop to the worker uid (10001) first;
  # /bin/setpriv is the util-linux binary in the image
  kubectl exec -c worker <pod> -- \
    /bin/setpriv --reuid=10001 --regid=10001 --init-groups \
    --inh-caps=-all --ambient-caps=-all --bounding-set=-all --no-new-privs \
    /usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/node /app/src/ops/retained-source.mjs \
    inspect --run <run-id> --generation <n|none> --attempt <attempt-id|canonical>
  ```

  Every binary in these commands is named by an absolute, root-owned path because the
  image `PATH` includes runner-writable directories (`/opt/uzi-toolchain/bin` and the nix
  profile `bin`) ahead of `/bin`; a bare `env` or `setpriv` could run a runner-planted
  program as root or as the worker uid.

  Under `/usr/bin/env -i` the client cannot read `UZI_DATA_DIR` and defaults to `/data`; for a
  non-default data directory pass `--socket <path>` naming the socket. As defense in
  depth, the run's Bash guardrail denies commands that name the installed client or the
  socket path from inside a run; the uid split, not that guardrail, is the real boundary.

**Inspect** is read-only and content-free. It reports the generation (or `none`), the
attempt or `canonical`, the ledger, journal and marker state, a descriptor digest,
whether the source is present, and its size in bytes. A size that hit the scan budget is
reported as partial or unknown, never as `0`. Server hold state comes from the worker
API (this worker's open holds); an empty list means the hold is absent or released,
never something inferred from local files. When a source is selected
(`--run`/`--generation`/`--attempt`) it names one disposition; an aggregate inspect (no
selector) only lists sources, without holds or a disposition. Aggregate output
is capped at 64 descriptors (`RETAINED_MAX_DESCRIPTORS`); excess descriptors make
it partial. Use selector-scoped inspection for a specific run even when aggregate
output is partial; that inspection still has its existing time/read budgets.
Aggregate output is not a complete inventory or disk-growth accounting, and
unknown measurement does not mean zero.

| Disposition | Meaning and next step |
|---|---|
| `owner_hold_discard <hold-id>` | A server hold still owns the source. Use `uzi run discard <run-id> --hold <hold-id> --yes`. |
| `resolve_local_record` | A local recovery, settlement or terminal record still protects the source. A guarded recovery record whose closed hold was released with a receipt matching the saved FINAL request (whether or not its FINAL ACK is already saved) can be resolved with the [local-record commands](#resolving-guarded-local-records) below (Case A). A discarded hold, a release without the matching receipt, or a generation with no saved FINAL (Case B) can be resolved only by an explicit `--case-b` request, which retires the local records alone ([Case B](#case-b-operator-confirmed-record-disposition)). An acknowledged generation with a discarded or mismatched hold stays refused (`ack_evidence_inconsistent`), and a merged-predecessor discard stays refused (`policy_discard_retained`). Settlement and terminal records and unbound files remain blocked and need owner handling. An empty open-hold list never makes deletion safe. |
| `local_discard` / `local_protected_discard` | Nothing else holds the source; it may be discarded with the command below (protected for episode or protected sources). |
| `refused` | Named consumers still use the source. The output lists them. |

A canonical clone kept under its plain journal by a park or terminal exit (marker
state `none`, journal state `plain`) has no marker, so the worker cannot tell locally
whether the run is still parked. An absent or released hold does not prove the run is
terminal: a hold can be released (claim released, capture available) or never opened
(`paused` and `limit_wait` parks, workers with recovery disabled) while the run is
still parked. Discard therefore needs positive lifecycle evidence: for a selected
source inspect and discard read the run's status through the worker's existing
ownership probe (`GET /api/worker/runs/{id}/ownership`), and it must be `completed`,
`failed` or `cancelled`. Inspect shows the result as the consumer
`run_state:terminal:<status>`, `run_state:<status>` (a non-terminal status) or
`run_state:unknown`, and `lifecycleRead` (`terminal`, `not_terminal` or `unknown`). An
aggregate inspect reads no lifecycle and shows `run_state:not_read`, with no blocker.
The disposition follows what the worker can see:

- An open server hold gives `owner_hold_discard` (the refusal for an actively parked
  run), a local record gives `resolve_local_record` and keeps the source blocked,
  and a live flight refuses.
- A status the probe cannot establish (a 404, an error, a timeout or a malformed body)
  refuses with the blocker `run_state_unknown`; any other status refuses with
  `run_state_not_terminal`. Nothing is deleted.
- Otherwise it is `local_discard`, which loses every byte not already in a capture,
  published checkpoint or the tracking ref and clears that plain journal, so a later
  resume seeds fresh.

The same read-only ownership probe returns `cancellation_requested` alongside
the run status, `claim_generation` and `claim_released`. It is true only when
`stop_kind` is `cancelled` and at least one unapplied cancel input remains
deliverable (neither superseded nor covered by a milestone-reconciliation cutoff).
A NULL stop kind yields false. Reading the probe neither consumes nor applies
inputs; an absent signal from an older API is unknown, never cancellation
authority. The retained-recovery refusal uses this positive signal together with
its local outcome-safety checks, independently of the lifecycle evidence needed
for source discard.

The probe is scoped to the worker: once the run's `worker_id` moves off this worker (a
requeue after a released claim, or a claim elsewhere) it reads 404, so the leftover is
refused. It stays kept, its bytes retained. An open hold of this worker on the run
gives `owner_hold_discard` (the owner's server-side hold discard) even when the
lifecycle read is unknown, and a cross-worker predecessor's hold can stay open; a local
record gives `resolve_local_record` and keeps the source blocked. With neither, the
lifecycle read decides. Its only
automatic reclaim is a later run of that branch's terminal-orphan handling on this
worker, which moves the clone to `<dataDir>/runner-quarantine/` (retained, never deleted
automatically; automatic retention deletion is disabled) and frees
the canonical path; a protected source or an attempt clone is kept in place instead.
Cross-worker reclaim needs a lifecycle read that is not worker-scoped (new API); it is
an open follow-up and is not shipped.

A kept canonical clone with a `uzi-stopped` marker is listed with marker state
`detached` (no active journal names it), or `bound` while its plain journal is
still pending. Marker state `mismatch` means an active journal names the path but
no longer matches the marker's digest; it is always refused (blocker
`marker_mismatch`). A source with mismatched or malformed marker evidence is kept
and is not reclaimable through this channel (fail closed): it needs manual
investigation by the maintainer.

**Discard** is the same invocation with `discard` in place of `inspect` and
`--confirm <descriptor digest from inspect>` added; pass `--protected` as well for an
episode or protected source. It closes new claims briefly, waits at most 5 s for
in-flight claims, requires the worker to be idle, reserves the run, then deletes the
exact source under one lock. It never cancels a run or stops the worker.
Existing fresh server-hold reads, digest confirmation, journal, live-flight,
quarantine, process, Docker and owned-path checks still apply. These checks
do not guarantee that all writers are fenced; the Docker pending-create residual
remains.

- On a Docker-wired worker, discard itself runs the Docker teardown, which
  force-removes containers that bind-mount the clone (with their anonymous
  volumes), and is refused unless that teardown reported `docker_unconfirmed` (a bounded
  observation: two consecutive listings found no known container mounting the clone;
  a container create the Docker daemon had already accepted could still complete afterwards). A `docker_error` or any other state
  refuses the request. Discard clears a journal
  only when it still names that source, never a successor's.
- A busy channel, a drain timeout (claims did not drain in 5 s), a non-idle worker, a
  reserved run, a wrong digest or an unreadable holds read is **refused**, and nothing is
  deleted. If the lookup that locates the source ran out of its budget or could not read a
  repository, the refusal says `inspect_partial` rather than `not_found`; retry the inspect.
- Running out the 30 s operation deadline reports `unknown`; a partial delete reports
  `incomplete`.
- Per-source results are `removed`, `retained`, `missing` or `unknown`. Metadata is
  retired only when every path is verified gone.
- The client exits non-zero on anything other than a successful result.

> **Discard destroys possibly unique work.** Inspect first, and export or back up
> anything you may want before confirming (the `uzi-watcher` skill's `backup-runs.sh`
> is the existing backup procedure). `backup-runs.sh` attributes a detached kept
> canonical clone through its exact `uzi-stopped.<runId>.entry` marker (the
> canonical path only, never an attempt clone). For an active or failed run it captures every
> attributed source on every running worker pod: the primary as `<stem>.tgz` (selection
> unchanged) and each other source as `<stem>.source-N.tgz` (N from 2, members prefixed
> `<stem>.source-N.`, `meta.txt` naming `clone=<path>`). Attributed sources are the journal
> or protected-descriptor sources, the marker canonical, and attempt clones whose last
> ledger entry for the run is `live` or `reclaimed` (an unreadable one counts as attributed
> only on that evidence, or when a journal names it); completed and cancelled runs capture
> protected-descriptor or marker sources and the same `live`/`reclaimed` attempt clones (the
> plain journal is ignored for them, and a retired or abandoned attempt is never a source: a
> terminal status does not prove a predecessor's unique work is preserved). If an attributed source is listed but
> unreadable, any capture is not verified, or a probe of the search failed (a kubectl
> listing or exec, an unreadable bare repository), it logs
> `FAIL <run> (<label>): incomplete coverage: <k> of <m> attributed sources captured (<reasons>)`,
> where `<m>` counts the sources found (clones or the tracking ref the run tried to
> capture) plus attributed unreadable ones, exits 1 and does not advance `latest`; any
> archive that did verify is kept. When nothing is captured at all (no readable clone and
> no owned tracking ref), a failed search instead logs
> `FAIL <run> (<label>) status=<st>: status saved, but the source search was inconclusive (<reasons>); retry`
> (still exit 1, `latest` not advanced); each reason names the failing pod or namespace
> for a kubectl listing or exec failure (`exec into pod <ns>/<pod> failed`, `listing Running pods in
> namespace <ns> failed`), an errored probe, an unreadable `.git` (`a candidate's .git on pod
> <ns>/<pod> could not be read`) and an attributed source listed but unreadable (`attributed source
> <path> on pod <ns>/<pod> is listed but unreadable`); capture failures name the source path. A
> same-stem directory without `.git` is skipped only when it is positively empty; a nonempty
> or unlistable one that the journal (active and failed runs only), a protected descriptor, a `live`/`reclaimed` ledger entry or the stopped marker names is an
> attributed source that is listed but unreadable: incomplete coverage when another source was
> captured, else the no-capture inconclusive FAIL line above; either way exit 1 and `latest`
> not advanced. A directory none of those name is not an attributed source. Cost: every cycle execs into every Running pod in `UZI_WORKER_NS` for each
> bound run, and one pod that cannot be exec'd into fails every bound run's cycle until it
> is fixed (the FAIL line names it and verified artifacts are kept). Do not drop its
> namespace from `UZI_WORKER_NS` (which lists namespaces, not pods) unless you have verified
> that namespace holds no source a tracked run needs: excluding it hides those sources from
> the search, so their work is no longer backed up and the backup could read green without it.

#### Verified-epoch reclaim (PRD #3431)

On a hosted Docker worker, a fresh pod can evaluate retained attempt trees at a
verified pod epoch, under the exclusive epoch lock and before it admits runs
(see [Pod-epoch shadow reclaim](./worker-docker.md#pod-epoch-shadow-reclaim)).
The evaluation is reported in the `pod_epoch_reclaim` log line. The worker image
also contains a deletion phase that reclaims through the same discard core as the
operator channel above. **That phase is off unless an operator opts in on exactly
one worker: attempt deletion settles no records and deletes no attempt trees by default.**
The worker reads `UZI_EPOCH_RECLAIM_DELETION` once at startup, before it creates
its pod epoch: unset, empty or `0` is off; `1` is on only for an epoch-locked,
Docker-wired worker (`UZI_EPOCH_LOCK=1` and `DOCKER_HOST` or `UZI_DIND_SOCKET`),
and any other value, or `1` on a worker without those, refuses startup. The opt-in
only permits attempting the phase described below; it supplies no evidence, and
every gate below stays required. Every epoch worker logs one startup line,
`pod_epoch_reclaim_activation`, with `deletion_requested: true|false`; an image
without the opt-in never emits it. In a hosted deployment the controller sets the
variable for one selected worker only, from the chart value
`workers.epochReclaim.deletionCanaryWorkerId` (default `""`, off everywhere; see
[configuration](./configuration.md#controller)). There is no fleet-wide enable, hot
kill switch, synthetic epoch reset or forced roll. Live enablement waits on the
[one-worker deletion canary checklist](#one-worker-deletion-canary-checklist).
Hosted deletion acceptance, the later idle-gated roll (#3329) and the Compose and
plain lanes (#3709, #3710) are not shipped.

When the phase is attempted, it runs only for an `eligible` and `attested` pass, one
source at a time, and keeps everything else:

- It needs a fresh positive terminal lifecycle and a recovery-holds response with
  a run-wide `run_open_holds` count of 0 for the exact run. A worker advertises
  `recovery_run_open_holds_v1` for this; an absent, mismatched or non-zero count
  keeps the source. The server reads the predecessor's capabilities, so the first
  roll onto an image that advertises it keeps every tree. A definitive ownership
  404 keeps only that run's sources.
- Only an attempt source is admitted, in one of three shapes: the exact strict
  three-key journal (`runId`, `clonePath`, `attemptId`) with the ledger live;
  the same journal with the ledger `retired` and the footprint missing; or the
  explicitly valued empty journal (`[""]`) with the ledger `retired` and the
  footprint missing (the exact repair, metadata only). A canonical source, a
  source with no journal keys and a protected source are kept
  (`kept_unrecoverable_shape`, `kept_protected`). The ledger `reclaimed` and
  `abandoned` states are not admitted; only an operator discard disposes of
  them.
- Automatic content proof has finite budgets (metadata 16 MiB, worktree content
  512 MiB, 4 GiB per object-store snapshot, 131,072 metadata records, 16,384
  directory entries). A positively observed content or post-classification
  worktree overflow keeps only that source (`epoch_content_unproven`). A limit
  reached while classifying object topology or another indirection-bearing input
  is unknown; during admitted deletion it stops the epoch scope, retains the
  exclusive lock and refuses run admission. An unreadable store, an alternate
  outside the clone's own or managed bare object stores, a promisor remote, a
  config include, or a redirected `.git` stops the epoch scope as unknown instead. The managed
  bare alternate used by a shared clone is admitted when it is worker-owned and neither
  group- nor world-writable; a world-writable store is always unknown. A group-writable managed bare (`2775` on a setgid data volume under the uid
  split) is admitted only when the worker's startup runner-group trust probe passed and the
  per-store ownership, ancestor, `core.sharedRepository`, filesystem and ACL checks all hold;
  otherwise it is unknown, as before. The ACL check runs `getfacl`, which the worker images
  ship (`acl`); a worker on an older image has none, so group-writable bares stay unknown.
  See ADR-1783, amendment #4486.
- The `pod_epoch_reclaim` verdict adds `deleted`, `deleted_bytes`, `settled`,
  `kept_after_refusal`, `kept_residue`, `kept_protected`,
  `kept_unrecoverable_shape`, `source_use_not_ended` and `reclaim_bytes_state`,
  and the reasons `reclaim_complete` and `reclaim_partial`. `deleted_bytes` sums
  only trees positively removed; a missing tree is counted in `settled` with no
  bytes.
- An unknown outcome, a pending child, the stop latch, an unsettled delete or a
  throwing finish keeps the epoch lock and exits non-zero rather than admitting.

Crash scope is process crashes only; no storage or power-loss durability is
claimed. A residue failure leaves the slot `retiring` with a `settled_failed`
pending record, which the next epoch retakes. A crash inside or after the
destructive-record save and before its settle leaves the slot `retiring` with a
`running` pending record. That source is kept and not recovered automatically:
this is a stated residual, and no automatic path clears it. The other interrupted
states (takeover saved, delete settled before the retired append, retired append
before the clear, clear barrier uncertain) are rediscovered by the next epoch and
either finished exactly or kept; the exact `[""]` repair repeats only the barriers.
Authority-store slot and head write windows follow the existing store recovery: a
transactional load finishes a slot exactly one ahead, and a read-only peek refuses.
The full crash table, including these states, is in
[ADR-1783](../adr/1783-run-quiescence-and-attempt-clone-paths.md); [PRD #3431](../prds/3431-pod-epoch-reclaim.md)
carries three rows.

A verified epoch is not proof that every historical writer is gone. Its evidence
covers the immediately preceding pod and intervening pod use, while the epoch lock
excludes concurrent participating workers during reclaim. A process from an older
pod could have survived termination, for example after a runtime dead-shim cleanup
failure, and write to a settled tree after a later evidenced epoch. The owner
accepted this historical-writer residual on 2026-10-24 in
[PRD #3430](../prds/3430-pod-epoch-lock-shadow.md). It does not authorize bypassing
a current source-use, custody, process, Docker, or epoch-lock refusal. A known or
unverified current writer keeps the source.

#### Runner TMPDIR scratch reclaim: startup disable and observation

Scratch reclaim is requested by default through chart
`workers.epochReclaim.scratchDeletion: true` (#4182), independently of the
attempt-deletion selector below. It requires a fresh `eligible` + `attested`
verdict; the default empty runtime declaration supplies no attestation and keeps
scratch. The deployed worker image must contain #4171 (`7cd46526`, merged).
No hosted proof is claimed here.

To disable scratch reclaim operationally:

1. Set `workers.epochReclaim.scratchDeletion: false` and keep
   `workers.forceRoll: false`. Reconcile the updated controller configuration
   (`UZI_WORKER_EPOCH_SCRATCH_DELETION="false"`). Global ForceRoll bypasses
   pacing and busy deferral and can interrupt a run; keep it off.
2. Inspect the desired, reconciled worker Deployment pod template and confirm
   `UZI_EPOCH_SCRATCH_DELETION` is omitted. A values file or Helm render alone
   does not prove the controller has reconciled that template.
3. Wait for safe worker replacement through ordinary pacing, busy and custody
   guards; a busy worker may defer indefinitely. A same-pod restart or eviction
   from an old template can still carry `1`. Do not force replacement to obtain
   disable evidence.
4. Inspect the new pod, actual worker image and epoch. Record its
   `pod_epoch_reclaim_activation` startup line with `scratch_requested: false`
   and inspect the actual `pod_epoch_reclaim.scratch` result before claiming
   disabled. An old worker ignoring the env is not equivalent evidence.

This is a startup switch, not a hot switch: changing it cannot stop an active
pass or restore deleted bytes. Old controllers and outside-chart deployments
with absent env leave the phase off; rendered `1` on an old worker proves
neither activation nor deletion.

Post-release owner observation is separate from operational disable evidence,
not a pre-enable canary or approval gate. Record the actual image, pod, epoch,
requested state and scratch result (deleted counts, kept reasons, or fatal
settlement). Report three separate figures: the deleted allocated-byte estimate
(`scratch.deleted_allocated_bytes_estimate`), the unattributed statfs free delta
(`scratch.statfs_free_delta_unattributed`), and independently measured physical reclaim.
Neither of the first two proves the third. Hosted before/after-byte acceptance
and the owner's keep-default decision remain pending on #4043; the PRD stays
open pending hosted acceptance. Existing mechanism protections and residuals
are recorded in [ADR-3153](../adr/3153-runner-shared-pvc-subpath.md).

#### Per-run TMPDIR leaves (#4420)

A Claude run flight in the main run lane (issue, task, prompt, CI-fix, self-improve
and MR-rework runs) launches with its own `TMPDIR`, `<scratch root>/run-<runId>`
(`agent/src/run-tmpdir.ts`), under the split root `/data/runner/.tmp/uzi-runner` or the
single-UID root `/data/runner/.tmp`. The leaf is created by a runner-uid helper in split
mode and by the worker in single-UID mode. The leaf
is mode exactly `0700`; an existing leaf is reused only when it is exactly `0700` and
has the right owner. Any failure falls back to the shared `TMPDIR` and logs a warning
with a fixed reason token. The Claude SDK env, the pre-plan JS dependency install,
self-improve checks and devbox provisioning use it; Codex, chat, job, isolated,
advice, judge, review and cross-check lanes are unchanged.

The startup scratch phase above stays the only deleter. Non-run leaves take the 512
admission slots first and are processed first, in name order, so run leaves cannot
starve them. A `run-<uuid>` leaf is additionally deleted only when all of these hold:

- the server lifecycle is terminal (`completed`, `failed` or `cancelled`);
- the run has zero open recovery holds (the deletion-side zero-hold rule);
- every local retention source for the run has ended: bare-repository config
  records, retained-source groups, authority slots, custody, run data-dir records
  and the outbox (`classifyEpochScratchRunRetention` in `agent/src/git.ts`,
  `agent/src/pod-epoch-run-retention.ts`, and the outbox check in
  `agent/src/pod-epoch-reclaim.ts`).

Each server read is bounded at 30 s; a failed read keeps the leaf. Owner decisions
(#4420): the `uzi-trackowner.<branch>.owner` stamp is seed provenance for
`refs/uzi-runner/<branch>`, not retention of the leaf, so it neither keeps nor
releases it; an authority slot in state `ineligible` or `retired` with no pending,
retiring or publication record counts as ended only together with the verified
missing footprint, and any other slot keeps. The worker-wide slot inventory is
checked against the authenticated heads (a head-recorded slot whose file or `slots`
directory is gone refuses the inventory, which keeps the leaf), and an inventory slot
with no publication record keeps the leaf as unknown unless the run's own ledger
entry attributed it and judged it ended and the inventory copy is itself still an
ended tombstone. An outbox manifest or finalize record that the outbox could not
load at startup (unreadable, malformed, unauthenticated, cross-run or a non-canonical
name, including a finalize temp file a crash left behind), or a run directory it could
not list, keeps the leaf as unknown for the life of that process. Undrained outbox
messages kept under a case alias of the run id keep the leaf.

Further cases that keep a leaf as unknown (`run_local_unknown`):

- **The run's refs** (`run_refs`): the listing is read with stderr, so any git warning
  or failure is unknown. After a clean empty listing, the loose ref storage under the
  run's ref prefixes (`refs/uzi-owed/`, `refs/uzi-recovery-episode/`,
  `refs/uzi-recovery-pin/`, `refs/uzi-coverage/`, `refs/uzi-settle/`, `refs/uzi-archive/`
  and `refs/uzi-cross-check/<runId>`) and
  `packed-refs` are checked directly. Any non-directory entry under them (a broken or
  dangling ref, symlink, FIFO or stale lock file), a symlinked or non-directory
  ancestor, any `packed-refs` line naming the run, or a ref storage extension
  (`extensions.refstorage`, or a `reftable` directory) keeps the
  leaf as unknown. A stale `*.lock` left under a run's ref directory therefore keeps
  that leaf until it is removed.
- **A retired ledger row** (`attempt_ledger`) whose clone path is not this bare's
  canonical attempt clone for its attempt id (the census's identity contract), or whose
  generation is unreadable, gives unknown.
- **Conflicting ledger rows** (`attempt_ledger`): if a bare's attempt ledger holds two
  rows for one attempt id whose branch, run id or clone path differ, the bare's ledger is
  unknown for every run classified against it. Successive rows of one identical identity
  are state changes, and the last one wins.
- **Interrupted reads:** the authority slot reads and the authenticated
  recovery-maintenance inspection each stop starting new reads once the pass's abort
  signal fires or its read deadline passes; a read already started is awaited, except
  that when the pass cannot settle within its settlement bound (about 5 s after an
  abort), the pass fails fatally. A read that detects expiry before the pass aborts leaves the classification
  unknown: the leaf is kept and counted as `run_local_unknown` with source `classifier`.
  A pass abort, or the pass deadline stopping the phase while a read is in flight, makes
  the scratch phase report `stopped` (reason `pass_deadline` on the deadline); the leaf is
  untouched and is not counted under `classifier` (no kept count).

New `scratch.kept` reasons for run leaves:

| Reason | Meaning |
|---|---|
| `run_active` | the run is not terminal on the server |
| `run_retained` | the run still has open recovery holds |
| `run_unknown` | the server reports the run as not this worker's (ownership 404), e.g. a run reassigned to another worker |
| `run_unreadable` | a server read failed, timed out or was malformed |
| `run_local_active` | a local retention source is still active |
| `run_local_unknown` | a local retention source could not be read or classified |

For the two `run_local_*` reasons, `scratch.run_local_sources` counts leaves by the
fixed source token that kept them (never a path or run id).

Known consequences and not shipped:

- The hibernation census reports `run-<uuid>` leaves as protected (`run_scratch`),
  so the hibernation retirement dry-run records a `protected_source` blocker for such
  a worker until a later pod start's scratch phase reclaims them, if it does (reclaim
  needs the scratch phase to run, deletion requested, an eligible and attested epoch,
  and an ended run).
- Deletion at run end is deferred: after the listing there is no fence against
  sibling runner-uid writers or Docker-created mounts (the #4043 deferral).
- Startup throughput, run-procs and cache-cap attribution of the leaf are deferred.
- When retained discovery overflows, all run leaves are kept for that pass.
- A run reassigned to another worker is kept (`run_unknown`) on the old worker.
- Authority slots are never removed, and the inventory spans the whole worker. The keep
  rule covers every unattributed publication-null slot, not only retired tombstones.
  That includes a settled bare-mutation slot: after a successful bare mutation the
  slot's pending is cleared and its publication stays null, and a completed mutation
  alone does not establish source settlement or a missing footprint. One such slot
  therefore keeps any candidate run leaf whose ledger cannot attribute it, as
  `run_local_unknown` (`authority_inventory`); since other runs' ledgers do not
  attribute it, in practice reclaim stops once another run has retired a source or
  settled a bare mutation there.
- A retire-scratch binding (`uzi-retire-scratch.<uuid>.binding`, issue #4263) names its
  run, so the leaf classifier reads it as bare-config retention and keeps that run's
  leaf (`run_local_active`, `bare_config`) for as long as the binding exists. On a
  uid-split pod a non-completion retire's binding stays `intent` and the epoch never
  clears it, so that run's leaf is kept with it. A completion retire that succeeds unsets
  its binding in-process; a failed one, or one whose unset fails, leaves its binding
  (`intent` if it failed before disposal began, `removing` after), and the leaf is kept
  with it; a binding of an already-gone parent is cleared by the retire phase, which
  runs after the scratch phase, so the leaf is reclaimed at the earliest on a later
  start. This fails closed; an exemption backed by settled-binding evidence is open on
  #4453.
- The retire phase gets no reserved share of the pass: it runs last and is deferred
  (`budget_deferred`) when less than 30 s of the pass budget remains after its 5 s reserve. Many run leaves, each costing up to
  two 30 s server reads plus the local classifier, can use the pass budget before the
  attempt and retire phases run; everything not reached is kept.

#### One-worker deletion canary checklist

Setting `workers.epochReclaim.deletionCanaryWorkerId` is an owner-run, evidence
gated step. It lets one worker attempt the deletion phase above; every existing
gate (eligible verdict, attested authority, intact pass, native reclaim scope,
fresh per-source reads, reservation and authority transaction, journal and
descriptor equality, quiescence, durable settlement) stays conjunctive, and the
setting supplies no evidence. Nothing here is accepted or verified by shipping
the chart value: hosted deletion acceptance is owner-owned and pending.

**Prerequisites, before setting the selector:**

- (a) The deployed worker image contains the reviewed #3851 implementation.
- (b) Refreshed R9 measurements from that image exist.

**Steps:**

1. Ship with the chart default empty. Deploy the new controller and an image with
   the opt-in, activation off. Finish any global worker image rollout first; the
   selector never changes the image pin.
2. Pick ONE persistent, genuinely idle Docker worker from fresh inventory, with a
   supported runtime and layout, headroom and normal pool replacement coverage.
   Record the worker, image digest, pod, data-PVC identities and the
   before-inventory. Do not discard holds or edit protected records to manufacture
   a deletion. Keep ForceRoll off.
3. Set the selector through normal GitOps. Verify:
   - the replacement's identity (worker, pod and PVC);
   - its `UZI_EPOCH_RECLAIM_DELETION=1` env;
   - the `pod_epoch_reclaim_activation` line with `deletion_requested: true`. This
     is mandatory: an old image ignores the variable and emits no line. The line
     shows only that the opt-in was read; it is also logged on same-pod restarts
     where no pass runs. Execution evidence is the `pod_epoch_reclaim` result of
     a fresh epoch;
   - that unselected workers' templates are unchanged.

   Registration alone is not proof. Collect at least three distinct complete,
   attested startup epochs on the SAME worker, including at least one
   independently verified physical deletion. Zero-candidate or metadata-only epochs
   count toward the three but not toward the deletion. Same-pod restarts,
   partial or deferred passes and unresolved outcomes do not count.
4. Preserve each epoch's full `pod_epoch_reclaim` result: counts, `deleted_bytes`,
   every `kept_*` and the partial/authority fields, plus duration, resource
   observations, before/after exact paths and preserved refs, and the epoch's
   admission/shutdown outcome. For every epoch, verify that each removed source had
   no live reference and that its preserved roots remain intact. No memory-pressure
   park may be attributable to it. Keep the earlier unexplained proof failure and
   its public tracking evidence: a later passing epoch does not explain it.
5. Lead and buddy review the evidence before any further rollout. Any anomaly stops
   the canary: preserve the evidence and clear the selector. There is no automatic
   promotion, and fleet expansion needs a separate owner decision.

**Disabling.** Clear the selector. It takes effect at the next safe replacement or
startup of that worker: the controller drops the env from the template and the
worker rolls through the same pacing, idle and custody guards as any other roll. It
does not stop a pass already running and cannot restore deleted bytes; in-flight
effects follow the existing graceful cancellation and settlement rules, and unknown
effects keep exclusion and refuse admission.

**Never move the selector to another UUID until the prior enabled incarnation is
proven gone or off.** Moving it from worker A to worker B renders B's env
immediately, but A keeps its env until its own replacement. A busy A is only
cordoned. While A's current pod has not finished its first pass, or a new pod for
A starts (for example after an eviction or reschedule), A can still attempt
deletion, so A and B can both be enabled at once. A same-pod container restart
does not re-run a pass whose pod UID was already durably consumed; it re-runs
only if the first process died before that consumption. This is an accepted
limit of the design, not a bug to work around:
clear the selector, confirm A's Deployment template no longer contains
`UZI_EPOCH_RECLAIM_DELETION=1`, confirm every pod that started with it is gone,
and confirm A's current pod logged `pod_epoch_reclaim_activation` with
`deletion_requested: false`. Only then set the new ID. A replacement that
started before the template changed (for example after an eviction) still
carries the env, so "A was replaced" alone is not proof.

**Settlement contract (unchanged).** Crash scope is process crashes only: a crash
after a `running` pending record leaves the source KEPT and not recovered
automatically, and `settled_failed` residue is retaken by the next epoch (see the
crash paragraph above). No storage or power-loss durability is claimed.

#### Resolving guarded local records

When inspect reports `resolve_local_record` for a guarded recovery record, two more
commands on the same channel classify and retire it. Use the same invocation form as
above (Compose, single-UID or split-UID), with the subcommand and flags changed:

```sh
# 1. Classify every local-record generation of the run (read-only)
/usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/node /app/src/ops/retained-source.mjs \
  local-records --run <run-id>

# 2. Retire one generation, confirming the digest step 1 printed
#    (add --case-b only for a generation step 1 classified case_b_*)
/usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/node /app/src/ops/retained-source.mjs \
  resolve-local-record --run <run-id> --generation <n> --confirm <digest> [--case-b]

# 3. Re-inspect the source
/usr/bin/env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/node /app/src/ops/retained-source.mjs \
  inspect --run <run-id> --generation <n> --attempt <attempt-id|canonical>
```

1. `local-records` prints one classification per generation. `case_a_ack` means the
   FINAL acknowledgement is already saved and the closed hold was released with the
   matching receipt. `case_a_replay` means the saved FINAL's
   closed hold carries a matching receipt but the local acknowledgement never landed.
   `case_b_owner_discard` means the hold was discarded with release evidence
   `owner_discard`; `case_b_released_mismatch` means it was released without a receipt
   matching the saved FINAL, or no FINAL was saved. Each comes with a `digest`; a Case B
   entry also prints `action: "case_b"` and `laterCleanup: [{generation, before, after}]`
   (see [Case B consequences](#case-b-consequences-and-follow-on-disposal)).
   Any other value is a named blocker (below), and run-level
   blockers (`inventory_incomplete`, `record_unverified`, `generation_missing`) appear in `blockers`.
2. `resolve-local-record` recomputes the digest under the journal lock and refuses
   `descriptor_changed` if anything drifted. For `case_a_ack` it runs the existing
   local cleanup. For `case_a_replay` it first sends **one** release replay of the
   identical saved request (no replacement request, no new decision, no new upload), then
   the acknowledgement that makes the generation `case_a_ack`, then the same cleanup.
   For a Case B class it removes the generation's local records and bundles only
   ([Case B](#case-b-operator-confirmed-record-disposition)). `--case-b` is required for
   Case B and refused for Case A: a Case B digest without it is
   `case_b_disposition_required`, and `--case-b` on a Case A generation is
   `case_b_action_mismatch`. A worker that predates this change answers `invalid_request`.
3. When inspect then reports `local_protected_discard`, finish with `discard … --protected`
   as above. Resolution retires only that generation's local recovery records and bundles
   (Case A also its refs); it does not discard the retained source.

Outcomes that reach the remember step appear in inspect's `lastDiscards` with attempt
`local-record`. Admission refusals (`shutting_down`, `busy`, `no_claim_gate`) return before it
and are not recorded, and the list is in-process and bounded, so it does not survive a worker restart.

**Outcomes.** `retired` (the generation's records are gone; `remaining` counts the
record files left for the run), `refused` (nothing was touched) and `partial` (the point of
no return was crossed and the end state is not known to be complete, for example a
deadline, shutdown or `acknowledged_cleanup_refused:<reason>` after the replay's
acknowledgement). After `partial`, run `local-records` again before doing anything else.
A client that disconnects before the first mutation (the cleanup, the replay's
release POST, or the Case B first unlink) ends the request `client_disconnected` with nothing touched; afterwards the
request runs to completion or to its deadline.

**Cleanup diagnostics.** A `local-records` generation classified `cleanup_pending`
may also carry `cleanupPendingReason`. The classification is unchanged; the optional
field explains the pending check and is outside the confirmation digest. Pending
views have no digest. The closed set of tokens is:

| `cleanupPendingReason` | Meaning |
|---|---|
| `missing_ack` | No guarded record has an acknowledgement paired with a saved FINAL and coverage digest. |
| `ack_quiescence_breach` | The acknowledged record reports an inventory quiescence breach. |
| `ack_snapshot_changed` | The acknowledged record reports an inventory snapshot change. |
| `unacknowledged_sibling_final` | Another source record in the coverage check has an unacknowledged FINAL. |
| `missing_frozen_source_heads` | A frozen source lacks its original or current source head. |
| `source_coverage_bare_unavailable` | The bare repository needed for source coverage cannot be resolved. |
| `source_coverage_bare_mismatch` | The resolved bare repository differs from the acknowledged coverage context. |
| `source_coverage_proof_unavailable` | The ancestry proof operation is unavailable. |
| `source_coverage_unverified` | Ancestry does not prove a source head is covered by the acknowledged source. |
| `multiple_saved_finals` | Operator assessment found more than one guarded saved FINAL with a coverage digest. |
| `unpaired_final_evidence` | Operator assessment found FINAL evidence without a paired coverage digest. |
| `missing_frozen_anchor` | Operator assessment found no guarded frozen anchor when no saved FINAL was available. |
| `multiple_frozen_anchors` | Operator assessment found multiple guarded frozen anchors when no saved FINAL was available. |

The first failing check supplies the detail. Ordinary Case A cleanup can report
`missing_ack` while operator assessment instead selects `case_a_replay` or a Case B
classification from the saved FINAL and hold evidence. A cleanup diagnostic does
not itself determine the operator classification.

**Retirement re-drive diagnostics.** The structured info event
`recovery: re-drive exit` reports retirement results with `path` (`boot`, `live` or `terminal_source`)
and the existing `run_id`, `generation` and `capture_id` fields:

- `reason: completion_retirement`: `outcome` is the existing completion-retirement
  kind: `retired`, `pending`, `invalid`, `uncertain` or `unsupported`. `why` is
  included where that outcome defines it; `retired` has no `why`.
- `reason: case_a_retirement`: `outcome` is the existing `ForgetOutcome`:
  `forgotten`, `legacy_removed`, `no_records`, `cleanup_pending`,
  `cleanup_unavailable`, `source_protected`, `ack_incomplete`, `bare_mismatch`,
  `bundle_path_unknown`, `pending_generation_report`, `cleanup_retained`,
  `not_guarded` or `operator_refused`. The last two belong only to the operator
  forget path and are not emitted by this automatic re-drive call.
  A `cleanup_pending` outcome includes `cleanupPendingReason` when available.

A bounded map (256 entries) remembers the last diagnostic tuple per
run/generation/capture. An identical tuple is suppressed; a changed outcome kind,
`why` or reason is emitted, as is a changed cleanup detail. The map is pruned
against the live journal snapshot and is process-local: a crash loses its memory,
so a later process can emit the same tuple again. These fields are diagnostic only;
they add no authority, eligibility, disposition, retries or deletion behavior.

**Refusals and blockers.**

| Group | Names |
|---|---|
| Channel admission | `busy`, `shutting_down`, `no_claim_gate`, `claims_not_drained`, `worker_not_idle`, `client_disconnected` |
| Request and coordinator | `invalid_request`, `recovery_disabled`, `authority_busy`, `cycle_busy`, `executing`, `worker_quarantined`, `deadline_exhausted`, `descriptor_changed`, `cleanup_failed`, `case_b_disposition_required`, `case_b_action_mismatch` |
| Journal and records | `not_found`, `inventory_incomplete`, `record_unverified`, `unbound_artifact:<name>`, `settlement_record_unsupported`, `terminal_protection`, `not_guarded`, `non_ordinary_origin`, `completion_receipt_generation`, `cleanup_pending`, `final_ack_unknown`, `replay_refused_persisted`, `binding_missing`, `binding_inconsistent`, `bare_mismatch`, `bundle_path_unknown` |
| Server evidence | `holds_unknown`, `hold_open`, `run_hold_open`, `pending_generation_report`, `exact_evidence_unavailable`, `evidence_deadline`, `run_state_not_terminal`, `ack_evidence_inconsistent`, `settlement_evidence_inconsistent`, `policy_discard_retained`, `case_b_discard_evidence_unsupported` |
| Source evidence (Case B) | `source_evidence_unavailable`, `source_evidence_incomplete`, `source_evidence_empty`, `source_missing`, `source_enumeration_mismatch`, `source_not_exclusive:<blocker>`, `inventory_source_not_quiescent:<check>` |
| Source proof and replay | `source_identity_unavailable`, `bare_mutation_unresolved`, `replay_failed_before_post`, `replay_precondition_unmet:<reason>`, `replay_failed`, `internal_error` |

`run_hold_open`, `settlement_evidence_inconsistent`, `policy_discard_retained`,
`case_b_discard_evidence_unsupported` and the source-evidence rows
are raised on the Case B path only (Case A keeps its own-generation `hold_open` check).
`holds_unknown` is shared; for Case B it also covers a holds response whose run-wide
`run_open_holds` count is absent or malformed, because an absent count is never read as
zero. `case_b_pending_owner_review` no longer exists: an acknowledged generation whose
exact hold is discarded or released without the matching receipt is now
`ack_evidence_inconsistent`.

The table is not exhaustive. Other replay and cleanup reasons can appear, for example
`source_boundary_retained`, `no_saved_final`, `replay_ack_mismatch`, `replay_failed:<reason>`,
`held_fallback_required:<why>`, `dispose_failed` and `dispose_failed_before_mutation`
(a Case B failure after, and before, the first unlink), `rmdir_failed` and
`remaining_unreadable` (a Case B `partial` when removing the empty run directory or
counting the remaining records fails unexpectedly after the records were retired), and cleanup outcomes such as
`cleanup_retained` and `source_protected`. Re-run `local-records` or `inspect` before retrying.

An unbound `*.tmp` file or orphan bundle in the run's record directory is retained and
refuses the whole run's generations as `unbound_artifact:<name>`; a
crash between a record's temp write and its rename leaves exactly such a file. Resolution
deletes only artifacts bound to the retired authenticated generation, and never the pins
of other generations or runs.

**Timeout and unknown outcome.** The request deadline (60 s) is cooperative: it is
checked between operations, and owned filesystem work and child processes are awaited.
The worker's locks and the closed claim gate can therefore outlast both the deadline
and the client's 120 s idle timeout. The client then prints `timed out waiting for the
worker; the resolution outcome is unknown: re-inspect (local-records / inspect) before
retrying` and exits non-zero. The worker still finishes, logs
`retained-source: local record resolution finished` with the outcome, and remembers it
for inspect even though the client left. The claim gate reopens only once that work has
settled. Re-inspect before retrying: the digest changes after any mutation, so a stale
`--confirm` is refused with `descriptor_changed`.

##### Case B: operator-confirmed record disposition

Case B is a generation where no record has its FINAL acknowledged and the closed hold
is no preservation proof for the record. The `--case-b` request retires that
generation's **local records and canonical bundles only**. Decision and rationale:
[ADR-2417, Case B amendment](../adr/2417-guarded-local-retention.md#amendment-2026-11-10-case-b-local-record-disposition-3885).

**Eligibility.** Only a generation where no record has `finalAcknowledged`, in one of
three shapes:

- one saved FINAL with a persisted settlement that does not match it;
- one saved FINAL whose fresh exact hold read is discarded (release evidence
  `owner_discard`) or released with a non-matching receipt;
- no saved FINAL and exactly one guarded frozen aggregate.

A replay-refused anchor (`final_retry_refused`, `credential_rejected`) qualifies only
with a persisted non-matching settlement; otherwise it stays `replay_refused_persisted`.
The first failing check wins, so an earlier blocker such as `cleanup_pending`,
`binding_missing` or `holds_unknown` can be reported instead of a Case B class.

**Retained even when confirmed.**

- A merged-predecessor discard (`policy_discard_retained`).
- Any generation (including a released mismatch) whose anchor has no persisted hold
  binding, or whose saved FINAL has an archive disposition with a missing or mismatched
  server capture id (`binding_missing`).
- A run with no clone and no retained source (`source_evidence_empty`).
- A replay-refused anchor without a persisted settlement (`replay_refused_persisted`).

**Source evidence.** The request reads the clone inventory (each clone's path, branch,
HEAD and `dev:ino`) and a worker-wide retained-source inspection. It refuses
`source_evidence_unavailable` when either cannot be read, and `source_evidence_incomplete`
when the inventory is not verified or the inspection is partial or has any unreadable
source. The inspection's `partialCauses` are diagnostic only and never decide
eligibility. The run's own sources must be present (`source_missing`), the two reads must
name the same clones (`source_enumeration_mismatch`), and no other consumer may use the
source (`source_not_exclusive:<blocker>`; the run's own local records are not a blocker).
The evidence is part of the digest.

**Sequence.** Claim gate, authority lock, capture cycle (skip), journal pre-check
(released), the inventory source boundary in record-disposition mode, the journal again
with a fresh full re-assessment and digest equality, the source proof, then the first
unlink. The proof keeps the execution tail and reservation, the live-attempt path check,
quiescence before and after, and the clone identity (path, branch, HEAD, `dev:ino`) equal
to what describe printed. It skips only the worktree cleanliness check, because the tree
is left in place. A writer the proof cannot rule out refuses
`inventory_source_not_quiescent:<check>` and nothing is touched (the checks
are listed in [ADR-2507](../adr/2507-inventory-source-diagnostics.md)).

**Deletion.** Canonical bundles first, then records without a hold binding, then other
binding-carrying records, then the anchor record last, then the run directory if empty.
Quarantine and executing state, a pending generation report and terminal protection are
re-read before every unlink. An unexpected bundle path is refused `bundle_path_unknown`
before anything is removed. After the first unlink a failure is `partial`, never a
refusal. There is no autonomous retry: run `local-records` again and confirm the new
digest with `--case-b`.

**What it never does.** It never deletes tree bytes, refs, pins, server archives, other
generations' data or unbound files, and never releases, uploads or acknowledges anything
(no API write). It does not implement automatic reclamation (#4007) and does not clear Git
journals or recovery-owner metadata. Settlement-root entries and terminal protection still
refuse (`settlement_record_unsupported`, `terminal_protection`).

**Failure model.** Tested for an abrupt process kill only: a real `SIGKILL` at each unlink
step of three Case B scenarios, each followed by a fresh process that re-describes the
generation as the same class; the digest changes once any file was removed (the old digest
is then refused `descriptor_changed`) and is unchanged if nothing was removed; `not_found`
once the anchor is gone. Storage or
power-loss behaviour is unspecified (record writes are rename-atomic, not fsynced).

**Trust model.** The local socket proves access to the pod, not the owner's identity.
The owner binding is the run id plus the server's owner- and run-authorized,
original-worker-scoped exact read of the hold; the deployment operator confirms each
request for the owner. A server `owner_discard` event alone, or a stale digest, never
authorizes the request. For an owner-discarded source the owner accepted abandonment of
dirty or unpublished local work. For a released mismatch no bytes are treated as
abandoned. Either way Case B removes no tree bytes.

##### Case B consequences and follow-on disposal

- **Later generations.** Retiring generation N can change a later generation M's
  ACK-cleanup state (for example `pending` to `acknowledged`); `local-records` lists it in
  `laterCleanup`. The request never retires M. The existing autonomous ACK cleanup, or a
  Case A resolve, may retire M afterwards.
- **Pins stay.** Each later maintenance pass may therefore spend one holds-list call on
  generation N's leftover owed contexts. This follows from the design and has not been measured.
- **Source disposal is separate.** After retirement `inspect` may show `local_discard`;
  the existing [epoch reclaim](#verified-epoch-reclaim-prd-3431) then acts only if its own
  strict-plain shape, byte measurement, custody and writer predicates pass (and that
  deletion phase runs only on the one opted-in canary worker, if any). It may instead show `local_protected_discard`,
  which the epoch deletion recheck refuses; the ordinary operator `discard --protected`
  runs its own checks. Record retirement guarantees neither outcome and grants no source
  disposal.
- **Known limit.** The completeness inspection covers every repository on the worker within
  the inspect budget. A large or unreadable unrelated retained source can make every Case B
  request refuse `source_evidence_incomplete`, even when the run's own source is fine.
  Repair that source, or leave the records in place.

The tested failure model for all resolutions is an abrupt process kill; storage or
power-loss behaviour is unspecified.

What the channel does not promise:

- **Not a model boundary.** On single-UID workers (the default hosted Kubernetes
  deployment, `uidSplit.enabled: false`) the model's shell runs as the worker's own uid
  and can reach the socket and modify `/app`. The channel adds no capability beyond that
  uid's existing write access to `/data/runner`. Under the uid split the runner uids
  cannot connect.
- **Durability follows the clone's storage.** A same-pod worker process restart keeps
  the clone. Pod replacement keeps the clone on a Docker-tier worker with the
  runner-shared layout (#3153); on an old-layout worker it loses the `emptyDir` clone
  (`/data/runner`) even though the bare-config ledger and marker survive; inspect reports
  such a source as missing, never as empty work. PVC teardown loses both.
- **Gitignored files are not covered.** No capture covers them; coverage is `HEAD` plus
  tracked and untracked non-ignored bytes.

## What this is not: the threat model

This is **server-side encryption at rest**, not end-to-end encryption. The
API encrypts every archive under its own master key before storing it, and
only the API ever holds that key — the worker that produced the archive
never sees it. That protects a stolen database dump or a stray backup. It
does **not** protect against an operator who already holds that key: this
system is not designed to hide your history from whoever administers the
uzi instance you're running on, only to keep it from anyone else and from
casual exposure in logs, previews, or other run data.

## Mixed fleets

Durable recovery needs a worker and an API that both support it. A run that
executed on an older worker, or against an older server, is honestly
reported as **unsupported** rather than silently promised a recovery that
was never captured. Upgrading your fleet only protects runs going forward.

V1 held publication needs `recovery_held_publication_v1` and
`UZI_HELD_PUBLICATION` on. Widening to cancelled/completed runs and earlier
generations requires both the server feature and worker capability
`recovery_held_publication_v2`. A new worker with an old API retains V1's
failed-current-generation scope; an old worker with a new API keeps its existing
behavior. Without supported held publication, the archive path remains.

If the API lacks `recovery_inventory_v1` or the claim is not guarded, the
worker emits an **UNGUARDED legacy generation** notice. Local pins may still
retain commits, but complete inventory protection at terminal release and
worker reclamation is unsupported. Once a generation's guard has latched,
later feature loss retains custody rather than falling back to legacy release.

## Publishing terminal held work

Eligible failed and cancelled runs try to put held work on your forge before
deferred archive capture. The work goes to
`refs/uzi-held/<run-id>/<generation>`; custody releases against the verified ref.
The archive is the fallback on the same frozen record. If neither route proves
complete coverage, the source stays protected. The ref is yours to fetch with
plain `git`.

Completed runs without an applicable completed-publication receipt stay
**archive-first**. A valid self-contained archive FINAL or fully verified empty
inventory still qualifies, including for `ci_fix`, prompt and task runs. Only a
prerequisite-bearing thin archive or a structured typed oversize/quota refusal
allows a held alternative on the same frozen record. A success report or
unverified head is not publication proof. A completed-publication receipt covers
its own generation, never a predecessor's work.

This is on by default. An operator turns it off with `UZI_HELD_PUBLICATION`
(see [Configuration](configuration.md)); the knob, its default and its
interaction with `UZI_RECOVERY_READY_RETENTION` are documented there and not
repeated here.

### What is eligible

A run qualifies when all of these hold:

- The server run is terminal: **`failed`, `cancelled` or `completed`** under
  mutually negotiated V2, with failure origin neither `push_secret_blocked` nor
  `worker_residue_blocked`. Parked runs and excluded origins keep their existing
  paths. V1 remains failed-current-generation only.
- It is a run kind that opens a custody hold: issue, MR-rework,
  self-improvement, `ci_fix`, prompt and task runs.
- Its exact positive generation has ended and is no later than the current
  claim generation. The inventory-guarded hold is open and live on its original
  calling custodian, with matching run, user and repository. Under V2 the run's
  current worker need not be that custodian. This permits neither adoption nor
  impersonation, nor settlement of a live predecessor. See
  [Mixed fleets](#mixed-fleets). Earlier-generation work is preserved normally;
  there is no new automatic discard policy.

### What gets published

The ref points at the run's final tip: the commits made since the last
checkpoint or published branch tip uzi could confirm on the forge, plus a
work-in-progress commit holding the clone's uncommitted and untracked changes
when the clone had any.
Gitignored files are never included. Fetching the ref brings the full history
that leads to it, not only the new commits.

### How it happens

1. **The worker scans and uploads.** After terminal custody is proved,
   the worker secret-scans the run's new commits and work-in-progress (commits
   this flight already published can ride along unscanned; see
   [ADR-2545](../adr/2545-failed-run-held-publication.md)), and
   applies the same remembered-finding gate as checkpoints (a commit flagged
   earlier in the run is held back). It rejects a range that changes a
   workflow file, because the stored credential may lack workflow scope, and
   it refuses a pack over **64 MiB**. It then uploads the pack to the API,
   with a per-request cap of 330 seconds, further limited by any remaining
   cancellation-attempt budget. The worker never holds a forge credential.
2. **The API creates the ref.** The API pushes the pack with your stored
   forge connection, **create-only**: an existing ref is refused, never moved
   or overwritten. It records a "may have invoked" marker before the push, so
   the create is sent at most once per run and generation. An outcome that
   cannot be confirmed is only reconciled afterwards (the ref is listed), never
   re-sent.
3. **The worker releases custody.** Once the API answers that the ref was
   created at the expected tip, the worker journals a final
   `held_publication` disposition. The API re-checks the forge, and if the
   ref is advertised at that exact tip it releases the one custody hold the
   publication was made for. A replay of the same request is answered from the
   stored receipt first. The worker, its clone and its disk can then be torn
   down as for any released hold.

The retention clock starts when the release is **acknowledged**, not when the
ref was created. The persisted expiry uses `UZI_RECOVERY_READY_RETENTION`
(default 168 hours / 7 days); reuse and replay do not renew it. The owner can
expire it earlier. Retention below one second refuses new held release; without
a qualifying fallback, custody stays protected.

### When it falls back to the archive

Any of these permits the archive path instead, on the same frozen record.
Custody stays open until a qualifying complete archive FINAL is acknowledged;
committed-only coverage cannot discharge unproven residue:

- the fresh scan finds a secret, or cannot be trusted or completed;
- a finding remembered earlier in the run still holds the range;
- the range cannot be resolved against what the forge already has;
- the range changes a workflow file, or the check cannot tell;
- the pack is over 64 MiB;
- the API reports a definitive create refusal; V1 also retains its existing
  archive fallback for unproved create answers;
- the server predates held publication (no `recovery_held_publication_v1`),
  or `UZI_HELD_PUBLICATION` is off;
- the release step gives a definitive refusal: `held_publication_unsupported`,
  `held_publication_ref_missing`, `held_publication_ref_mismatch` or
  `held_publication_not_eligible`, or a 400 (from an older API that does not know
  the held release, or a request the API rejects as malformed).

A V2 unknown create/upload outcome keeps its invocation and journal for
read-back, without starting an archive or retrying the create. Known settlement
stops fallback entirely; unavailable hold status keeps protection.

A transient answer to the release step (`held_publication_unavailable`, a
transport error or a lost ACK) does not archive: the journaled release is kept
for exact replay. The hold stays protected unless the server has already
accepted that FINAL; cleanup still needs its actual replay ACK. A later pass can
retry within a fresh bounded attempt.

The worker logs a short notice naming the reason code (never file contents or
finding text), for example
`Held publication of <sha> skipped: secret_found; archiving instead.` By the
time a run has failed its feed is closed, so the notice normally lands in the
worker log rather than on the run page.

### Reconciliation and the cancellation deadline

The worker can read its exact original-custodian hold with the optional
`generation=G` query on `GET /api/worker/runs/{id}/recovery-holds` under V2.
The read is scoped to the user, repository and original worker. New publication
requires open guarded live custody for the ended generation of a terminal run.
Closed persisted evidence or observing a receipt is **not** a FINAL ACK.
Unknown, missing, foreign or malformed evidence keeps the source protected.

A saved immutable FINAL replays before mutable checks, including after a lost
ACK; cleanup requires the actual ACK to posting the original receipt. A known
settled or policy-discarded concurrent close permits neither a new FINAL nor
archive fallback. An executing flight can defer FINAL until its tail closes;
existing boot and live recovery retry saved FINALs. Turning publication off
keeps exact reconciliation, saved FINAL replay and cleanup available.

Once cancellation is observed, one **600,000 ms (10 minute)** attempt budget,
measured with `performance.now()`, covers lock waits, freezing, scans, packing,
create/read-back, FINAL and cleanup. Retries and fallback share the remaining
budget, and operation caps cannot extend it. Late results grant no new
authority. On expiry the model stays stopped and custody/source stay protected.
A later existing recovery pass may start a fresh bounded attempt.

The create-marker transaction serializes admission with hold settlement.
Settlement prevents new authorization; it cannot revoke an already admitted
forge mutation, which may finish later. Unknown outcomes are reconciled rather
than resent.

### Accepted limit: terminal late writers

The maintainer accepted on 2026-10-14 that an undetected terminal late writer
can lose bytes written after immutable capture under existing cleanup, matching
failed-run held publication. Detected or unproven writers fail closed; this is
not proof that writers are excluded. No new post-release retention keeps
cancelled source or pins through hosted GC, controller teardown or recycling.
A reviewing peer preferred durable post-release retention across that lifecycle;
that alternative was rejected because of its size and because it would recreate
custody after release. See [ADR-2545](../adr/2545-failed-run-held-publication.md).
Subsequent #2852 C adds exact post-disposal registered-process proof for positively bound Codex
sources; the accepted limit still applies to writers outside that boundary.

This extension adds no model-free blocked/orphan producer (#3031),
live-predecessor widening (#2969, built but disabled in production), writer design (#2852), plan-rejection
producer/discard policy (#2884), zero-write fast path or workflow-file editing
authority. Full-root/WIP coverage, non-ignored untracked work, secret and
workflow guards remain required; it adds no holdless kinds or model reopening.

Held-ref visibility follows the repository. Copies fetched from a public
repository before ref deletion cannot be revoked.

### Finding and fetching the ref

On the run page, a run with a held publication shows a **Held work**
panel: one badge per publication (for example **Published**, **Publishing**,
**Removing**, **Removed**, **Not published**), the ref and short tip, when it
expires, and a copyable fetch command. It refreshes on its own while a
publication is still settling, then stops after about ten minutes; reload the
page to refresh. On an older server the panel does not appear.

From the CLI:

```sh
uzi run held <run-id>
```

prints one row per generation: `GEN`, `STATE`, `REF`, `TIP`, `EXPIRES`.
`uzi run recovery <run-id>` also names the ref on a hold that was released
against a held publication (`hold <id> held: <ref> @ <tip>`). See
[the CLI reference](cli.md#fetching-and-expiring-terminal-held-refs-uzi-run-held)
for the flags, output and JSON form.

Fetch it from a clone of the repository, naming a local branch so a later
fetch cannot overwrite it and the commit stays reachable after the ref is
deleted:

```sh
git fetch origin refs/uzi-held/<run-id>/<generation>:refs/heads/recovered/<run-id>
```

The bare `git fetch origin refs/uzi-held/<run-id>/<generation>` is fine to
inspect the commit, but it only sets `FETCH_HEAD`.

The publication states are `prepared`, `invoked`, `created`, `create_unknown`,
`refused`, `acknowledged`, `delete_unknown`, `deleted` and `abandoned`. Only
`created`, `acknowledged` and `delete_unknown` (the delete is unconfirmed, so the
ref may still be on the forge) have a ref worth fetching. `refused`
means the forge rejected the create and no ref of uzi's exists (a ref at another
commit may); `create_unknown` and
`delete_unknown` are outcomes uzi has not been able to confirm yet and will
reconcile; `abandoned` means the ref now points at a commit uzi did not
publish, which uzi leaves untouched.

### Expiry and early expiry

Cleanup runs in the server's sweeper, and is always on, even with
`UZI_HELD_PUBLICATION` off, so turning the feature off never strands a ref
that was already published. It deletes:

- **acknowledged** refs once their retention has passed; and
- refs that were **created but never acknowledged**, once the run has no open
  hold.

Every delete is a compare-and-swap on the tip uzi recorded, taken under the
run's database row lock, and never runs while any hold of that run is open. A
ref that has moved to a different commit is left alone and the publication is
marked `abandoned`. A create or delete whose outcome was unknown is reconciled
by listing the ref.

To end the retention early:

```sh
uzi run held expire <run-id>
```

This makes the run's **acknowledged** publications due now; the sweeper
deletes each ref shortly after, and the command itself deletes nothing. A
publication that is not acknowledged is never touched, so work still protected
by an open hold keeps its ref. Fetch the ref first: once it is deleted, the
work survives only in a clone you fetched it into.

### Removing a repo or forge connection

While a held ref may still exist, removing its repo or its forge connection is
refused with a 409 that names the refs (see
[the CLI reference](cli.md#fetching-and-expiring-terminal-held-refs-uzi-run-held)
for the body). The block lifts once each ref is deleted or settled. An
acknowledged ref clears at its retention expiry, or sooner with
`uzi run held expire`.

## Terminal preservation refs (slice A, inactive)

A **terminal preservation ref** is a forge ref, `refs/uzi-terminal/<run-id>`,
meant to keep a finished run's final work for as long as the run's issue or
merge request is open. It is separate from held-work refs and checkpoint refs,
and neither touches it.

**Nothing creates one yet.** This release adds only the API groundwork. No
worker asks the API to publish a terminal ref, so no such ref exists on your
forge and the background sweep for them finds nothing to do. Capturing and
publishing the work, and turning the feature on, are still to come.

When refs do exist, they are **retained**: automatic retirement is built but
switched off, so uzi does not delete a terminal ref on its own.

### Removing a repo or forge connection

While a terminal ref of one of its runs may still be on the forge, removing the
repo or the forge connection is refused with a 409. It reads like this:

```text
this repo has 2 terminal-preservation ref(s) of finished runs still on the forge (refs/uzi-terminal/<run-id> (live); refs/uzi-terminal/<run-id> (live)); a ref clears when its retirement completes against the forge, so remove the repo after the block lifts
```

For a connection it says `this connection`. The body also carries
`terminal_refs` (up to five refs) and `terminal_count` (the total). Because
retirement is switched off, a live ref's block does not lift on its own, and an owner
escape for it is not built yet. Nothing creates these refs in this release, so
you should not see this 409 from them.

### Two new completion refusal reasons

A completion-publication release for a run can now be refused with one of two
reasons, only when that run's completing generation has a terminal preservation
record:

- `terminal_preservation_pending`: the terminal push for that generation has
  not finished or its outcome is not known yet.
- `terminal_preservation_refused`: the terminal push for that generation was
  refused.

With no such record, completion behaves as before, and your own discard is
never blocked. Since nothing creates a record yet, you should not see either
reason today.

### Retirement waits for run starts in the same repo

Starting a run that could depend on a finished run's terminal ref (an issue,
self-improve, continued task, review, fix, MR rework, CI fix or judge run) now
coordinates with terminal-ref retirement in the same repo, so the two can never
both act on stale facts. Retirement is still switched off, so in this release
none of this is visible.

Once retirement is on, you may see:

- **A short 503.** If a retirement is deciding for the repo at that moment, a
  start may wait up to about 6 seconds and, in the rare case it still cannot
  proceed, answers `503` with `Retry-After: 1`. Nothing was created; retry. The
  pollers and issue schedules treat it the same way: the trigger is not used up
  and is tried again on the next pass. A sweep schedule that has started no run
  in that fire is retried the same way. A recurring sweep that already started
  runs stops, records the busy issue with the visible `consumer_gate_busy`
  reason ("repository busy") and advances; it considers that issue at its next
  fire. A scheduled one-time sweep that already started runs is not advanced:
  it stays due and the next tick resumes the same fire from a durable per-fire
  ledger, so it never re-starts an issue it already started and never exceeds
  its original cap. The same holds after a crash or a failed advance. Later
  candidates were not attempted in the interrupted tick. Run-now is a separate
  manual fire that records no progress. See
  [ADR-4007](../adr/4007-terminal-preservation.md) (T3a, #4512).
- **`retire kept: consumer_gate_busy`** on a terminal-preservation record: a
  run start was in progress, so retirement kept the ref and tries again later.
- **A potentially longer worker report.** Each shared-gate acquisition has a
  six-second lock-wait timeout (at most two acquisitions per report). This does
  not bound the report: after acquiring the gate, MR row-lock and follow-up
  advisory-lock waits have no added deadline. They continue after the worker
  disconnects so the reported MR and follow-ups are not dropped, but can retain
  the handler and a database connection until the lock holder ends. A held
  shared gate makes retirement keep the ref; other shared admissions remain
  compatible with it.
  If a step's gate wait ends busy, that step is skipped: MR metadata may remain
  unwritten, or a follow-up hook may create no child. The run's status is already
  committed and later steps can still run. Failed steps have no durable retry.

### The worker side is built but switched off

The worker code that captures a finished run's work and calls the terminal
route is built, but it is behind a compile-time switch that is off. No shipped
worker runs it or advertises the capability, so nothing changes for you today.
Workers do already understand the two refusal reasons above, so a later
activation needs no matching worker upgrade for that part.

Once it is enabled in a later release, you may see the following on the worker.
It applies to branch-based runs only (issue, rework and self-improve runs
without an egress profile); other kinds are kept unchanged.

- **Operation records.** A small record per run under a `terminal-preservation`
  directory next to the recovery root in the worker's data directory. Each
  records what was captured, prepared and sent. They are not deleted
  automatically.
- **Retained private refs.** A `refs/uzi-terminal-local/<run-id>/g<generation>`
  ref in the run's bare repository, and sometimes a short-lived
  `refs/uzi-incoming/<id>` staging ref. If a worker restarts mid-capture, the
  record is marked incomplete and its refs are kept. Nothing removes them yet;
  that is a later slice. A capture never deletes the staging ref past a short
  fixed cleanup bound (2 seconds, or the caller's earlier bound); a staging ref
  or private index file it could not confirm removed is reported on the
  capture's result as a remnant and is not retried.
- **The clean verdict does not trust the clone's own index.** The capture
  rebuilds a private index from HEAD and compares it with the work tree; an
  edit hidden by a forged real index is refused (`index_mismatch`) before any
  content is written to the object store, and a clean tree writes nothing.
- **The work is kept, not published, when proof is missing.** A run whose
  local sources cannot be fully accounted for (for example an extra attempt
  clone, a stash, or an unreachable local ref) is kept as it is.

Failed, cancelled and rate-limited terminal sends are not covered by this work.

## Resuming an approved run in a fresh attempt

When a run whose plan was already approved loses its session (for example a worker is replaced during a usage-limit wait) and continues in a fresh attempt, uzi can skip the plan gate for a plan that was already approved at the gate (by you, or automatically on an autopilot run). The new session is told what happened, so it does not mistake the plan for its own:

- **An approval statement.** The first implement prompt says the current plan was approved at the plan gate in an earlier session. Approval of the plan does not prove that any step the plan describes as happening before the gate actually took place.
- **The plan.** The persisted plan is carried over unchanged. No gate revision number is shown.
- **Your earlier follow-ups.** Follow-ups you sent in the earlier session are included once, oldest first, ahead of any new follow-ups, as clearly fenced historical context. The model is told to treat them as untrusted background, not as new instructions. A follow-up you send after the resume is delivered normally and is never duplicated as history.

The earlier follow-ups are bounded: at most 40000 characters of follow-up text and 100 entries in total. uzi never shortens a follow-up to fit.

If uzi cannot restore your earlier follow-ups in full (the lookup failed or was unavailable, or the history is over either bound), the run does not use the reviewed resume. It plans again and waits for your approval at the plan gate, even on an autopilot run. The run's activity shows a status line saying the earlier follow-ups could not be restored. Autopilot is switched off for the run when it parks, so a later recovery of a lost working tree also asks for your approval.

Notes:

- On a deployment whose API predates the follow-up lookup, every such resume waits for your approval. Upgrade the API before the workers.
- A run that started from a supplied plan (seeded) resumes as before: no history, no forced approval.
- If a resume with earlier follow-ups cannot deliver its pending input, the run fails when the failure is definitive and parks when it is transient.
- A Codex run whose resume attempt is rejected mid-claim and falls back to a fresh thread is not covered by this carry-over.

## Fresh resume on a separate hosted worker

A run held at a worker-exhaustion `recovery_wait` normally waits for the worker that held its source. **Fresh resume** (issue #4628) lets you, the owner, Resume that run on a *different* persistent hosted worker, seeded from durable evidence uzi already holds: a recovery capture or the run's published checkpoint ref. It is owner-initiated only. Nothing starts one automatically, and the original worker's source and custody are never deleted by it. Design record: [ADR-4628](../adr/4628-fresh-resume-durable-evidence.md). CLI: [`uzi run fresh-resume`](cli.md#fresh-resume-uzi-run-fresh-resume). The web run page shows the same preview and confirmation in the worker decision panel of an eligible held run.

The feature is off by default. An operator turns it on with `UZI_FRESH_RESUME` (see [Configuration](configuration.md)); while it is off the preview reports `disabled` and a start is refused.

### When it applies

A fresh resume can start only when all of these hold:

- The run is at `recovery_wait` with cause `worker_requeue_exhausted`, `retained_recovery_exhausted`, `retained_recovery_adoption_failed` or `retained_continuation_unwitnessed`, and no automatic retry is stamped (the hold is waiting for you).
- The park is not a secret remediation (`secret_remediation_active`) or a declined source end (`source_end_declined`).
- The run kind is `issue`, `mr_rework` or `self_improve`.
- The run is not a Codex run that has already been claimed once (a Codex run stays with the worker that last ran it, [ADR-4476](../adr/4476-codex-claim-provenance.md)).
- It has no active publication resume, no pending policy change, no `codex_policy_hold` and no pending weekly-reserve pause, and its wall budget is not already spent.
- No other fresh resume of the run is pending or claimed.
- A destination exists: an online, persistent (not run-bound) hosted worker of yours that advertises `fresh_resume_v1` and `recovery_inventory_v1`, is accepting new work (not draining or maintenance-fenced), is not the worker the run is or was bound to, and holds no open custody hold on the run. The preview and start do not check one more requirement: a run resuming from a Claude planning time-limit park in a fresh conversation can be taken only by a destination that also advertises `planning_wall_fresh_v1` (see [Claude planning at the time limit](run-health.md#claude-planning-at-the-time-limit)), so a transfer with only older destinations waits and is refused at its deadline.
- You have custody headroom for the extra hold ([Custody and admission](#custody-and-admission-the-extra-unit)).

The preview names the first failing condition as its status (`disabled`, `in_progress`, `ineligible`, `no_destination`, `custody_limit`, then the evidence statuses below). It never writes.

### How the evidence is chosen

Each claim of the run has a **generation**, and each generation keeps its own custody hold. The **evidence generation** `Ge` is the highest generation, up to the run's latest, that saved anything: a recovery capture under that generation's hold, or a checkpoint tip stamped with that generation. A generation that saved nothing is **uncovered**; a later uncovered generation never falls back to older evidence silently, and the preview lists the uncovered generations (up to 64) so you can see which edits are not included.

At `Ge` the candidates are:

- **A capture** that is available, bound to its manifest, not expired and with more than 30 minutes of retention left at the start, under that generation's hold and the run's repo. Each commit it depends on must be proven by the forge to be an ancestor of the default branch head (or be the run's stamped checkpoint tip).
- **The checkpoint ref**, only when the run's tip is stamped with `Ge`, the run still has an open hold, and the ref on the forge still points at that tip.

A candidate is chosen only if it **dominates** every other: it is the same commit as, or contains (by its prerequisites and forge ancestry), each of the others, so nothing another candidate saved is lost. If several dominate, a checkpoint ref beats a capture, then the lowest capture id wins. If none dominates, the selection is `ambiguous`.

When nothing can be chosen, the status says why:

| Status | Meaning |
| --- | --- |
| `no_evidence` | No generation saved a capture or a stamped checkpoint tip. |
| `expired` | The only candidates have expired, are about to, or the checkpoint ref moved or is gone. |
| `unbound` | The run's checkpoint tip is not tied to a generation, so it might hold newer work than any candidate, and the chosen candidate cannot be proven to contain it. |
| `prereq_unproven` | The forge could not prove a capture's base commits (unreachable, over the bounded number of forge calls or 20 second budget, or not an ancestor). Unproven is never assumed. |
| `ambiguous` | Several candidates exist and none contains the others. |

The preview returns a **selection token** that binds your confirmation to the exact run state, claim generation, hold version, `Ge` and chosen evidence. If any of them changes before you confirm, the start is refused as `stale_selection` and you review a new preview.

### What you see before confirming

The CLI and the web panel show the evidence (generation, kind, commit, ref or capture) and this cutoff text before every confirmation:

- Edits made after the saved evidence may be missing from the resumed run.
- The original worker's source and custody are kept; starting a fresh resume does not delete them.
- Unsaved edits may be lost if the original worker's volume is gone.
- Each attempt keeps its own custody hold, and a healthy seeded run counts one extra admission unit until its new hold is released or the run ends.
- While the original worker and the new worker both hold custody, only a third eligible hosted worker can take a repeat fresh resume. After seeding, the original worker never takes this run again, so an owner with only two workers whose new worker is lost must add a worker or cancel the run.
- If generations saved no evidence: "No saved evidence exists for generation N; any edits made in it are not included."

### What happens after you confirm

1. **Start.** uzi records a *pending* transfer. The run itself is untouched and stays at `recovery_wait`. Each confirm uses one request id; a retry with the same id returns the same transfer instead of creating another. A pending transfer that is not claimed within 24 hours is refused.
2. **Claim.** An eligible destination, on its next claim poll, takes the transfer. The run is queued for that worker and the transfer is *claimed*. The destination has 2 hours to seed.
3. **Seed.** The destination fetches the evidence, verifies it (a capture's bundle is verified by git; the checkpoint ref must equal the commit uzi named), refuses if its repository already holds any local state for that branch, seeds a new attempt, and reports a *seeded* receipt. The run continues on the new worker only when the receipt confirms that worker still holds the run's live claim.
4. **Refusal.** If anything fails before the receipt (the destination gives the transfer back, loses contact, has no room, the credential is disabled, or the deadline passes), the transfer is closed and the run returns to its held `recovery_wait` exactly as it was. The destination never reports the run `failed` from this window.

While a transfer is pending or claimed, owner writes such as pause, extend and set-token are refused with `fresh_resume_in_progress`, and so is a Resume of a *claimed* transfer. Cancel always works. An owner Resume of a run with a *pending* transfer refuses that transfer first and then takes the ordinary Resume path. Turning the feature off drains pending transfers on the next sweep tick; a claimed transfer still finishes or is refused on loss evidence (stale or re-registered destination, missing from its worker's snapshot, or past its deadline).

After seeding, the original worker and any worker holding an older open hold of the run are excluded from taking the run again. This holds even if the new worker is later lost.

### Custody and admission: the extra unit

A fresh resume reserves one admission unit for you while its transfer is pending, claimed, seeded or superseded and its new hold is not already counted. A healthy seeded run therefore counts one **extra** unit against `custody_hold_limit` until the new hold is released or the run ends. The preview refuses with `custody_limit` when the reservation or the extra hold would take you past the limit. The recovery admission summary reports how many counted units are fresh reservations as `fresh_reserved_units`, and the per-hold membership list shows each as a counted `fresh_reservation` member. See [Admin settings](admin-settings.md#custody-hold-limit).

### Backups

Fresh resume does not move or delete the original worker's source. `.agents/skills/uzi-watcher/scripts/backup-runs.sh` (the watcher skill's backup procedure) still snapshots the original worker's PVC: it searches every running hosted worker pod for the run's attributed sources by journal and ledger identity, so it reaches the original worker's source and the new worker's. It has no fresh-resume-specific handling; read its output as usual.

### Recovering from a stale `config.lock`

The destination changes the worker's repository configuration under git's own `config.lock`. The agent never removes or retries past an existing lock; what happens next depends on whether the receipt was already seeded.

- **Before the seeded receipt** (while the destination is still seeding the branch): the destination stops without touching the lock, abandons the transfer (the run returns to its hold) and does not retry.
- **After the seeded receipt** (the final step that commits the receipt into the configuration finds the lock): the transfer is not abandoned. The first flight stops nonterminally and keeps the seeded work and its custody on the new worker. After a worker restart, the reconciler repeats that step; if the lock is still there it requests an owner hold (`recovery_wait`, cause `retained_recovery_adoption_failed`) on the new worker, with the work and custody preserved.

**The agent never removes a stale `config.lock`.** An operator removes it only after confirming no git process is running against that repository (a live git owns the lock); then Resume again.

### Failure model

The design survives a **process or container crash**. It claims no power-loss durability: the configuration rewrite is not fsynced beyond what the existing rewrite already does.

### Not covered

- No automatic fresh resume: no record proves a lossless cutoff, so a human decides ([ADR-4628](../adr/4628-fresh-resume-durable-evidence.md)).
- Compose and non-hosted workers are never destinations, and a Codex hand-off is not provided (follow-up #4651).
- Rolling the API back needs a precondition; see [Configuration](configuration.md#fresh-resume-rollback).

## Salvage copies

Separate from the archive above, a **salvage copy** is a bounded, run-scoped
copy of a failed run's *last published checkpoint* — the state uzi already
pushed to origin before the run failed, which may be behind the run's final
local work. Every surface calls this "checkpointed commits saved," never
"recovered," because it can be stale.

Salvage is **off by default**. An operator turns it on per forge kind with
`UZI_SALVAGE_FORGES`, a comma list of `github`, `gitlab`, `forgejo`; a forge
should be added only after the maintainer's real-forge check for that forge
has passed. With the setting empty, or for an unlisted forge, nothing about
a failed run's checkpoint changes. Only runs with a checkpoint key are
eligible: issue, self-improvement, prompt (`uzi/prompt-<run-id>`, since
#4116) and enrolled task runs.

On an enabled forge, a periodic sweep verifies the tip is still current —
still at the run's checkpoint ref, `refs/uzi-checkpoints/<checkpoint-key>`,
or at its recovery ref, `refs/uzi-recovery/<run-id>` (see
[Where the work is kept](#where-the-work-is-kept)) — and, only then, copies
it into a run-scoped `refs/uzi-salvage/<run-id>`. A promoted copy expires
after `UZI_RECOVERY_READY_RETENTION` (the same window as the archive
retention above), by CAS-deleting the salvage ref; if that delete keeps failing, uzi
gives up after a bounded number of attempts and the last error names the ref that may
remain. Salvage never deletes or
moves any other ref: the checkpoint ref and any recovery ref stay
[custody retention](#where-the-work-is-kept)'s, never salvage's, to manage
— salvage only ever reads them as a source, and only ever creates or deletes
its own ref.

States shown on the run page and by `uzi run get`:

- **Saving** (`pending`) — a copy is being made.
- **Saved** (`promoted`) — the copy exists; the run page shows its ref, tip,
  expiry, and a copyable fetch command.
- **Not saved** — `unavailable` (the published checkpoint no longer matched
  its recorded tip on the forge), `refused` (the salvage ref already pointed
  at a different commit), `failed` (salvage stopped after repeated attempts; the last error names any
  ref that may remain), or
  `skipped_secret` (the run failed on a secret-scan block: never saved).
- **Expired** — the salvage copy's retention ended; uzi CAS-deleted it (or found it
  already gone or moved). If the delete kept failing (hourly after the first few
  tries), uzi stops after a bounded number of attempts; the last error names the ref
  that may remain on the forge for you to delete by hand.
- **Off** (`disabled`) — salvage was turned off for this forge before a copy
  was made.

Fetch a saved copy:

```sh
git fetch origin refs/uzi-salvage/<run-id>
```

That bare form is what the run page and `uzi run get` print, and it is fine to inspect
the commit right away, but it only sets `FETCH_HEAD`, which the next fetch in the same
clone overwrites — so the commit can become unreachable once the salvage ref expires and
is deleted. To keep it, name a local branch instead, the same way as the checkpoint and
recovery refs above:

```sh
git fetch origin refs/uzi-salvage/<run-id>:refs/heads/recovered/<run-id>
```

While a failed run has a live salvage copy — made, or still being made —
removing its repo or its forge connection is refused with a 409 naming the
salvage refs and the runs still pending; the block lifts once each copy
expires, or a pending one settles without being kept.

**A run with no open custody hold usually gets no salvage copy at all.**
Once such a run goes terminal, [custody retention](#where-the-work-is-kept)
usually deletes its checkpoint ref on its own before the next salvage sweep
looks, so salvage almost always settles that run `unavailable` — there is nothing
left for it to verify and copy. Salvage produces a copy only for a run whose
custody hold is still open when the sweep runs (or, occasionally, an older
run whose ref happened to survive from before this feature existed, or a run
failed by auto-stop or a Codex account wait, whose
ref custody retention deletes a little later). If you
need a run's checkpoint and no salvage copy exists, check whether a
[retained checkpoint or recovery ref](#where-the-work-is-kept) is still
open first — that is usually where it is.

### Recovery order

When you're recovering a failed run's work, check in this order: first its
[held ref](#publishing-terminal-held-work), if the run has one (find it with
`uzi run held <run-id>`, then `git fetch origin refs/uzi-held/<run-id>/<generation>`).
It is published from the run's final frozen tip, so it holds the run's last committed
and uncommitted work as of the failure, unlike the salvage copy. Then check whether a
salvage copy exists, and compare its tip against any available
[recovery archive](#downloading-an-archive), the run's
[retained checkpoint or recovery ref](#where-the-work-is-kept), a live
worker clone, and the worker's own tracking ref. Restore whichever verified
source is freshest. Never prefer an older salvage checkpoint merely because
it happens to be the one that's remotely reachable — any of the other
sources may hold newer work the salvage copy never saw.

Related: [Recovering from a transient interruption](run-recovery-wait.md) (a different,
earlier mechanism — a transient in-place retry, not a byte archive) ·
[Hosted workers](hosted-workers.md) · [CLI](cli.md)
