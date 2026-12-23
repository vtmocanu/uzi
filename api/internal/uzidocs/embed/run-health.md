---
title: Run health
order: 35
audience: user
---

# Run health

uzi watches every active run and can flag one that looks stuck, looping, or
close to its timeout — a **⚠** badge on the board, dashboard, runs list, and
run view, and (if you've set up [Slack](./slack.md)) a DM, except for a
cross-check run, which never gets a DM of its own, and for
[publication withheld](#publication-withheld), which sends no per-run DM. The badge's
elapsed time counts from when the flag was raised, not from when the run
started — except **near timeout**, whose badge instead counts down the time
left to the deadline (e.g. `1h 5m left`).

## What the flags mean

| Flag | Shows up when | What to do |
|---|---|---|
| ⚠ looping | The agent has repeated the exact same tool call with the same result and success/error status 4+ times recently — or its updates can't be saved, so it keeps resending them. | Open the run view and check what it's stuck repeating (or whether it's stuck retrying a save); it may need a nudge or a cancel. |
| ⚠ stalled | No new activity for a while, and nothing is currently running (a long build or test suite in progress does **not** count as stalled) — or one tool call has been running far longer than a normal build or test suite would, or the run has sent no updates for that long while a subagent is delegated to (see [Long tool calls](#long-tool-calls)). | Open the run view — it's either quietly working on something the flag doesn't see, or genuinely wedged. |
| ⚠ near timeout | Has used most (default 85%) of its wall-clock budget while running, gate time excluded; it will park and wait for you at the timeout, not fail — see [Running out of time](#running-out-of-time). | Let it finish if it is on its last milestone, `uzi run scope --through N` / `run stop` to finalize what is committed, or [give it more time](#giving-a-run-more-time) instead. Raising `RUN_TIMEOUT` only helps a run whose budget isn't already frozen — a milestone-scaled run freezes its `budget_wall_seconds` at plan approval, so a later `RUN_TIMEOUT` bump won't extend it. |
| ⚠ waiting for worker | Queued longer than expected with no worker claiming it — or, for a repo the Docker worker allowlist blocks, as soon as the next health sweep detects it (see below). | The reason names why, if you own the run: no worker online, your protected vault is locked, or just a wait — start a worker or unlock your vault as needed. A judge or self-improve run instead reads **deprioritized** (yielding to interactive work on purpose, not stuck) or, once it's waited past the grace window, **priority restored** — see [Queue priority](#queue-priority). |
| waiting for account cooldown | Required new Codex subscription work is blocked by a current account cooldown in `claimed`, `running` or `awaiting_approval`; this is an expected wait, not a fault. | Wait for a fresh admission check, or use the existing run controls. Earliest eligibility does not promise dispatch; see [Account cooldown waits](#account-cooldown-waits). |
| ⚠ needs approval | Sitting at `awaiting_approval` longer than expected (never shown for autopilot runs, which approve themselves). | Approve, reject, or request changes to the plan — see [Plan approval gate](./run-activity.md#plan-approval-gate). |
| ⚠ publication withheld | A running run's checkpoint publication is withheld by a secret-scan restriction; new work stays on the worker until it is resolved. See [Publication withheld](#publication-withheld). | Read the hint on the run view or in `uzi run get` (`HEALTH_HINT`); `uzi run follow-up` can give the agent guidance. |

Tool-loop detection considers the newest 12 tool uses within 40 fetched tool-use/result rows. Only valid calls with a unique ID and one matching later result count; unmatched or malformed uses occupy a slot without being counted or replaced by older calls. Repeated calls with varying results can still be stuck, but this detector does not flag them.

When suitable persistent workers are finishing runs before an upgrade, the reason is
**your workers are finishing their current runs before an upgrade; this run starts after**.
Every static requirement must be satisfied by the same fresh online worker; occupied
slots do not prevent this diagnosis. A suitable draining worker already assigned to the
run vetoes it, because that worker can resume its own work. Incompatible own workers do
not veto it. Account, vault, custody and isolated-profile guards keep precedence.

One **waiting for worker** reason worth calling out is the Docker-worker
repo allowlist. When the owner has workers online but every one of them is a
Docker worker and the run's repo isn't on the Docker worker repo allowlist,
no worker is eligible to claim it, so the run stays `queued` and the reason
names it specifically, distinct from "no worker online" or "all workers busy".
Like the stale-requeue pin reason, and unlike the other waiting reasons, it is flagged as soon as the next health
sweep detects the block, without waiting for **Stuck queued after**
(`health_queued_seconds`); a higher-precedence block (locked vault, custody
limit, and so on) still hides it, and setting `health_queued_seconds` to `0`
still turns it off with every other queued flag. The wording depends on
whether the run's owner is an admin, because only an admin can change the
allowlist (**Admin → Workers → Docker worker repo allowlist**, at
`/admin/workers`). An admin viewing someone else's run sees the owner's
variant.

- Owner is an admin: _"this repo isn't on the Docker worker repo allowlist, so
  your Docker workers can't run it; add it under Admin → Workers → Docker
  worker repo allowlist"_
- Owner is not an admin: _"this repo isn't on the Docker worker repo
  allowlist, so your Docker workers can't run it; ask an admin to add it under
  Admin → Workers → Docker worker repo allowlist"_

A run flagged by an older server may still show the previous wording, which
named Admin → Instance, until the next health sweep rewrites it.

The fix is to add the repo to the allowlist, not to start another worker. The
owner's Slack nudge for this flag arrives sooner too, still subject to the
[Slack nudge cooldown](./admin-settings.md).

One **stalled** reason worth calling out is an undelivered outcome. When a
worker has a running or awaiting-approval run's outcome journaled but not yet
delivered to the api (a _pending outcome_; the worker keeps renewing the
run's lease protection meanwhile), the api records when it first saw that
entry. Once it has been pending on the run's current worker, at its current
claim generation, under an unexpired lease, for 4 heartbeat intervals (60
seconds with the api's default `WORKER_HEARTBEAT_INTERVAL` of 15s), the run is
flagged ⚠ stalled and the owner's reason reads _"the run's outcome is
journaled on its worker but has not been delivered"_. The clock survives
heartbeat renewals and a worker re-register, and resets when the entry clears
or the claim generation changes. A worker holding more pending outcomes than
its cap lists only some of them on each heartbeat; the ones it rotates in and
out restart their clock each time, so they are not flagged. This is a warning only: it never expires the
lease or reclaims, fails or discards the run. The outcome is held on the
worker, so check the worker — [`uzi worker list`](./cli.md#disk-usage-and-checkpoint-durability)
shows its pending outcomes. A plain cancel is refused while the outcome is held;
it must be confirmed as discarding that outcome.

### Long tool calls

A long build or test suite sends one tool call and then nothing until it
finishes, so ordinary **stalled** detection leaves a run alone while a call
is in flight. That would let a hung command hide a run for hours. So a
running run is also flagged ⚠ stalled, with the owner's reason _"a tool call
has been in progress longer than the configured threshold"_, when both hold:

- the oldest tool call the run's main agent still has open has been running
  for at least **Long tool call after** (default 20 minutes), and
- nothing at all has arrived from the run, on any agent, for at least the
  **Stalled after** window (or for the long-tool-call threshold itself, if
  **Stalled after** is `0`).

A call to a subagent (a delegation) is never aged by the check above, and
while one is open among the run's recent tool calls the check above is
skipped entirely. A separate silent-delegation check applies instead: when
the main agent has a delegation open among the run's recent tool calls and
the run has sent no updates for at least the larger of **Long tool call after** and **Stalled
after** (just **Long tool call after** if **Stalled after** is `0`), the run is
flagged ⚠ stalled with the owner's reason _"a delegated subagent has sent no
updates for longer than the configured threshold"_. Silence is measured from
the run's last activity, or from when it started if that is later. It fires
whether or not an ordinary call of the main agent is also open. The age of an
ordinary call is measured from when uzi received it. During an api outage, when
the run's worker reports its updates queued, the reason says so instead. A
long-tool-call flag clears on the next check once no open call is past the
threshold or new activity has arrived; a silent-delegation flag clears once
new activity arrives. Setting **Long tool call after** to `0` turns off both
signals. Like every flag, it is advisory and never cancels or changes the run.

The silent-delegation flag is deliberately blunt:

- A subagent running one long command past the threshold (for example a
  20-minute-plus test suite) is flagged on purpose.
- Batches made only of progress notes or usage summaries do not count as
  activity.
- Silence is measured for the whole run, so a still-streaming sibling delegation
  masks a silent one.
- Periodic status frames that do count as activity keep the run unflagged.
- The Codex harness's 15-minute subagent budget (below) means a Codex subagent
  usually ends before the 20-minute default threshold.
- A delegation old enough to have dropped out of the recent tool calls is not
  seen by this check. The plain **stalled** flag catches it once the run goes
  quiet if no other call is open (and **Stalled after** is not `0`); behind
  another open ordinary call it is caught once that call reaches **Long tool
  call after**; behind another open delegation, by this check.

Separately from these flags, which never stop anything: on the Codex harness
each subagent has a 15-minute turn budget of its own (raised from 10 minutes).
The subagent's setup and commands count against it, and it is independent of a
command's own time limit and of the run's wall-clock budget. When a subagent
reaches it, uzi requests an interrupt if the subagent is running and tells the lead the subagent timed out
(`child_timeout`), which is distinct from a cancellation (`child_aborted`). If the
subagent had started and the lead's turn is still running, the run view shows the
same timeout on that delegation; if the lead's turn ended or the run stopped first,
the run view shows the delegation as still open at turn end, stopped by the run or
ended by a provider stream failure instead. Owner cancel, the end of the lead's turn or the run's wall-clock budget can
stop a subagent earlier. There is no setting to change the budget.

Only the run's owner (and admins) see the reason text behind a flag; everyone
else viewing a shared board sees just the ⚠ badge.

## Provider recovery and owner attention

A typed `recovery_wait` / `provider_outage` park shows its provider park
count, streak start and next retry. After the configured elapsed streak
bound (default 24h), the next qualifying provider park becomes `paused` /
`provider_unavailable`, an owner-attention hold rather than a running
stalled/looping warning. There is no maximum detection overshoot promise.
Positive completed model turns on the park report start a new streak.

The owner can **Resume** a fresh attempt or **Cancel**. Eligible **Stop**
sets the scope ceiling, then requires **Resume** after success; it is not
an atomic endpoint. Stop requires a non-interactive milestone issue run
with at least one completed milestone. Claim, worker affinity and the
issue lock for issue runs remain held. Clone/HOME and verified captures
depend on surviving storage or an available verified recovery copy, not
a guarantee that every latest edit is recoverable elsewhere.
See [Provider outage streaks](./run-recovery-wait.md#provider-outage-streaks)
for resets, the `0` off switch and mixed-fleet limits.

## Giving a run more time

A run that can time out shows its wall-clock budget in the header, right
next to the elapsed time — `3h 48m / 8h`, or `3h 48m / 8h+2h` once it's been
extended. When it crosses **near timeout**, the run's owner gets an
**Extend time…** button in the header and a panel explaining what will
happen: a chooser offering +1h / +2h / +4h / +8h or a custom duration (`2h`,
`90m`, `1h30m`), with the used time, the maximum per extension and the
resulting deadline shown before you confirm. The extension adds to the
run's existing budget — it never replaces it, and the underlying frozen
budget described in [Milestone-scaled
budgets](configuration.md#milestone-scaled-budgets-prd-122-m2) never moves.
From the CLI, the same action is `uzi run extend <run-id> --by 2h`
(see [the CLI reference](./cli.md#commands) for the accepted duration
formats and what a refusal looks like).

With [Slack linked](./slack.md), the owner has a third channel: the run's
[live card](./slack.md#using-it) shows **Extend** next to **Cancel run** while
the run is running and within 15 minutes of its wall-clock deadline, and
**Extend … and resume** while it is parked at its time limit. Slack has no
duration chooser: one press adds exactly one step, the smallest of 1 hour,
the maximum per extension (below) and the [room left under the run's total
limit](#how-much-time-a-run-can-have-in-total), so the button reads, for
example, **Extend 1 h** or **Extend 25 min 59 s**. A press resumes a parked
run. If the run's time budget changed after the card was drawn, the press is
refused and the card redrawn. The web chooser and the CLI are unchanged. See
**Card controls** in [Slack notifications](./slack.md#using-it) for who can
press it and every refusal.

Only the run's owner can extend it; everyone else sees inert text in the
same spot. Extending a run clears its near-timeout flag on the next health
sweep, though a long-enough run can cross 85% of the new, larger budget
later and get flagged again — that's expected, not a bug. An admin-set
maximum per extension (default 16h) limits how much time one request can
add; it is not a lifetime total, so the owner may extend the same run again
and again. Each extension is an explicit, owner-authorized, audited action:
repeated grants permit longer resource use, and nothing extends a run
automatically. When an admin has turned extending off entirely, the web
button, the Slack card's **Extend** and the CLI command all stop working —
see [Admin
settings](admin-settings.md#run-health) for that setting.

An [eval](./evals.md) trial run is the exception: its time limit belongs to its
eval, and the owner extends it with `uzi eval extend` or **Extend time limit…**
on the eval page ([Extending the time limit](./evals.md#extending-the-time-limit)),
never with the run's own Extend. An eval extension moves only the trial's eval
deadline. The run's own deadline and health, including the run page, its
near-timeout flag, the board and the health DM, keep using the run's frozen
budget, so the eval page is the authority for a trial's deadline.

### How much time a run can have in total

Extension admission retains a 2147483-second limit (24d 20h 31m 23s).
The room left for extensions is that limit, minus the larger of the run's
frozen wall budget (`budget_wall_seconds`), current `RUN_TIMEOUT`, current
`RUN_WALL_CEILING` and 72h (the largest `RUN_WALL_CEILING` the configuration
accepts), minus the 30-minute finalize allowance that Stop grants (or the
larger finalize allowance already granted), minus what is already extended.
A request past that room is refused with a 409 naming the limit and the
room left. The 72h reserve covers later plan scaling or a ceiling increase,
including a run with no frozen wall yet. With a frozen wall and current
configuration no larger than 72h, and the standard finalize reserve, a run
starts with 1886483 s (about 21d 20h) of extension room.

This is an admission limit, not an absolute cap on the wall total served to
the worker. A later `RUN_TIMEOUT` increase above 72h can raise the served
total for a run with no frozen wall; that larger total is honored without
clamping. The worker schedules long relative deadlines in chunks within the
native timer range, so exceeding that range no longer fires the timer at
once. A chat or judge run, or an interactive task's session, has no server
wall deadline, so extending one is refused, and a job is never extended.
The one exception: the worker bounds each follow-up of an interactive task
with its wall budget and parks a follow-up that uses it up (`hold_reason:
budget_exhausted`), and extending such a parked task adds the time and
resumes it, from the web or the CLI, like any [run that ran out of
time](#running-out-of-time). No server deadline is reported for an
interactive run, so none is shown or printed afterwards.

## Running out of time

An eligible run that reaches its wall-clock deadline before its first
completion attempt parks as `paused` with `hold_reason: budget_exhausted`.
The park is always enabled for eligible runs and has no expiry. API jobs
fail at their wall. Cross-checks and eval trials have separate deadlines.
**Extend** it with `uzi run extend <run-id> --by 2h` to add time and queue it,
or **Resume** if it already has time left. **Stop** finalizes completed
milestones into a merge request on eligible milestone issue runs. **Cancel**
ends the run. After an earlier completion attempt, a live interlocked
run can enter `completion_blocked` at the deadline. Extend the budget
before choosing **Continue** to resume from that hold. See
[Deciding on a held run](run-completion-hold.md#deciding-on-a-held-run)
for the available decisions.

### Claude planning at the time limit

Claude can park during planning. If a wall request is already pending when
the worker reclaims a run, it attempts the park before the next planning turn.
If the API refuses the park because you extended in time and the guarded
command lane settled, the worker retries the same prompt in the same
conversation and counts the extension once. If the lane did not settle,
the worker stops.

After a confirmed planning park, **Extend** or **Resume** with time left
starts a fresh Claude conversation on the next claim for an unapproved
run. The run log says the earlier conversation was dropped. With no
submitted plan, planning restarts from the run's source. After a park during an owner revision,
the submitted plan can be shown again in the new conversation or revised
using pending feedback. An approval already applied before resuming
preserves the session for normal implementation recovery.

A claim that starts the fresh conversation goes only to a worker that
advertises `planning_wall_fresh_v1`. An older worker is refused before any
claim change: the run stays `queued`, and its claim generation and custody
do not change. An older destination likewise does not take a pending
[fresh-resume transfer](run-recovery.md#fresh-resume-on-a-separate-hosted-worker)
for such a run, which stays in `recovery_wait`. A current worker claims the
run once the usual affinity and custody rules allow it.

Here an eligible online worker is an online worker of yours that is not on
an isolated lane, not maintenance-fenced and not hibernating, hibernated or
waking, and that either accepts new work or is the run's own assigned
worker. So a cordoned or draining worker, or one in an unfenced maintenance
phase, counts only when it is the assigned one. An ephemeral worker counts
only when it is bound to this run or its lease admits the run. When no eligible online worker advertises the capability,
the run shows **⚠ waiting for worker** with this reason:

> no eligible online worker advertises planning_wall_fresh_v1, which this fresh-context planning resume requires; update or provision a current worker

The reason says only that. While an eligible online worker advertises the
capability, it is withheld, even if that worker cannot take the run yet
(pinned elsewhere, held or full), and the run shows its usual reason. It
appears only after the run passes **Stuck queued after**, and only when no
earlier reason explains the wait, for example a hold, a pin, a cordon, a
hibernation wake, a forge-origin wait, a roll or drain wait, or no worker
online. A run bound to an isolated lane keeps its lane reasons.

The rollout leaves these limits:

- **Placement and wake are unchanged.** An idle older worker can still
  suppress ephemeral provisioning and hibernation wake for such a run. The
  marker alone creates no provisioning or wake demand. An older worker that
  is provisioned or woken for the run is refused. A woken worker's wake
  request blocks further wakes for the run until the run leaves `queued` or
  that worker hibernates again. An ephemeral worker provisioned from an
  older pinned image is refused and is not replaced.
- **Image rollout can stall.** A queued run still assigned to an older
  hosted worker keeps that worker busy, and the refusal stops it from
  claiming the run, so the worker does not roll to the new image on its
  own. `WORKER_AFFINITY_CEILING` (default 2h) releases the pin, which helps
  only when a different current worker exists. While the run stays
  assigned, the busy worker is not deleted and is not rolled short of the
  force-roll override. The owner can cancel the run; otherwise add a current
  worker and let `WORKER_AFFINITY_CEILING` release the pin, or set
  `UZI_WORKER_FORCE_ROLL` (chart `workers.forceRoll`), the global emergency
  override. It may interrupt runs and lose all capacity; it is neither
  targeted nor a recovery guarantee. Updating or replacing that worker in
  place therefore waits until the run is cancelled or another worker claims
  it, unless the force-roll override rolls it. See
  [Draining and cordoned](hosted-workers.md#draining-and-cordoned).
- **A publication run needs its custodian.** A run waiting on publication
  resume with no handoff can be claimed only by its custodian worker, so
  that worker must gain the capability. The reason above is withheld for
  it while any other eligible online worker advertises the capability.
- **Other wait reasons ignore the capability.** The worker counts behind
  the other waiting reasons, including the cordon, hold, roll and drain
  waits, the forge-origin wait and the restart-worker hint ("waiting for
  another worker, or restart worker …", shown when a park released a
  worker's previous process), still treat an older worker as able to claim
  the run. So an older worker can hide one of those reasons: the run can
  then show the reason above if no eligible online worker advertises the
  capability (for example when the only current worker is cordoned), and
  otherwise a later reason, usually **waiting for a worker to pick up this
  run** or **all your workers are busy; this run is waiting for a free
  slot**. An older worker can also make one of them show when it does not
  apply. For example, the cordon wait can be shown when the cordoned
  workers are older ones that would still be refused once uncordoned, the
  forge-origin wait can be shown for an older worker that would still be
  refused once the wait ends, and the restart hint can name an older worker
  that would still be refused after a restart on the same version.
- **Fresh-resume transfers.** A pending transfer for such a run can be taken
  only by a current hosted destination. If none takes it before its
  admission deadline, the existing sweep refuses it and the run stays at its
  held `recovery_wait`.
- **Readoption is unchanged.** The capability does not gate it: it only
  restores the status of a run at the same claim generation for the worker
  that still lists it, and it seeds no checkpoint. Readoption from the
  parked flight stays refused while the resumed run is queued.
- An older API handling resume or claim can still miss the conversation
  reset, and an API without this gate (for example after a rollback) can
  still hand such a claim to an older worker, which can set the checkpoint
  aside if `main` advanced. That remains a rollout gap.

### Claude implementation at the time limit

If the guarded command lane did not settle when a Claude run hits its time
limit during implementation, the worker attempts the wall park without
capturing the work. For an interlocked run with an earlier completion
attempt, it attempts the completion hold instead, also without capture. If
the API refuses the park (for example, because you extended in time), the
run stops instead of running another turn.

### Wall time for owner plan revisions

Claude and Codex suspend the worker's local run wall for owner-requested
revisions, including admitted model turns. Cancel and pause controls still
apply. Initial planning and automatic checker revisions spend wall time.
The server credits time from plan presentation to approval while the run
stays at the gate or in a clarification wait, including a cross-check
clarification that returns to the gate.

An ordinary clarification answer returns the run to `running`. A reclaimed
revision can also enter `running`. The server wall runs in that state. An
exit to a completion or unsettled credential-switch hold can leave the
preceding wait uncredited. If the answer's state report is lost, the row
can stay at the question and a later
presentation can credit the extra time in your favor. Displayed time used
includes the open gate interval until the next banking write, so it can
drop when a revised plan is shown. The server deadline is suspended
while the run waits at the gate or at a clarification. Each crediting write rounds its
interval to whole seconds. A pending wall request carried across a gate
can still stop the flight with recovery retained.

Codex gives silent revision recovery a separate 60-minute budget and
each new revision dispatch a 60-minute deadline for admission. These
limits can stop an attempt with work kept and the run still non-terminal.
See [Temporary account admission waits](rate-limits.md#temporary-account-admission-waits).

## Queue priority

Interactive runs (issue, ci_fix, anything you start by hand) are claimed
ahead of background judge and self-improve runs on the same worker. A
background run yields but never starves: past a grace window (about 15
minutes, an operator setting, not per-run) it's restored to normal priority.

**Expedite** any queued run you own — bumping it to the front — from the
Runs list, the run page, or [`uzi run expedite <run-id>`](./cli.md)
(`--clear` to undo). It only matters while `queued`; a claimed run's
ordering is fixed.

Expedite also orders new ephemeral worker provisioning by priority within
each eligible trigger class. Class precedence stays **isolated lane → capability
gap → saturation**, regardless of priority. Saturation debounce, placement
eligibility and per-user caps still apply; expedite does not guarantee global
priority precedence or immediate provisioning.

**A run parked at `limit_wait` on a Claude or Codex usage window is excluded
from these running-state flags, even after hours.** It isn't stuck — see
[Paused on a usage limit](run-limit-wait.md) for that state.

## Publication withheld

**publication withheld** shows on a `running` run when a secret-scan restriction
stops the worker from publishing its checkpoints. The run keeps working, but new
work stays on the worker until the restriction is resolved. The flag is a warning
only; it never stops, fails or requeues the run.

- **Reason and hint.** The reason reads _"checkpoint publication is withheld by a
  secret-scan restriction; new work stays on the worker until it is resolved"_ and
  is shown to the run's owner (and admins). The hint reads _"an eligible finding reaches the
  lead at its next work-turn boundary, subject to the existing safety checks and the
  shared attempt cap; the done-point fallback remains subject to its safety checks
  and the same cap; `uzi run follow-up` can give the agent owner guidance"_. Both are
  fixed text: neither names a finding, path, rule or secret. The CLI prints the hint
  as `HEALTH_HINT` in `uzi run get`, the TUI crew rail shows the reason and the opening of the hint
  (cut to fit the rail; the full hint is in `uzi run get` and the web run view), and
  the run view shows the hint beside the reason.
- **The activity feed names the cause.** The flag and its text stay content-free (an
  owner-accepted limit), but when the worker holds a checkpoint publish under secret-scan
  remediation it also posts a status line to the run's activity feed, such as
  `checkpoint publish skipped: secret_remediation_pending (finding_on_source: exact-value match of run variable API_TOKEN, commit 1a2b3c4d5e6f, scanned tip, introducing commit unknown)`.
  The parenthesis holds one reason class and, for a finding, one redacted record:
  `finding_on_source` (the scan of the source being published found a secret),
  `finding_on_related_tip` (the same, for another tip the worker had to prove; feed
  only, never a park reason), `restricted_root_reachable` and
  `restricted_root_on_related_tip` (a restricted commit, one an earlier scan flagged, is
  reachable from the source or from a related tip), or `proof_unavailable` (the proof was
  missing, untrusted, unknown or stale). A hold the worker could not classify reads
  `(reason unavailable)`; one with no usable finding reads just `(<class>)`.
  - A finding reads `<class>: <detector>, commit <commit>[, <qualifier>][; and N more]`:
    the detector is `Gitleaks rule <rule id>`, `exact-value match of the provider key` or
    `exact-value match of run variable <NAME>` (a name, only when it is one of this run's
    secret variables), the commit is 12 hex characters, and the qualifier says when the
    commit may not be the one that introduced the value (`commit returned by
    object-history lookup`, `scanned tip, introducing commit unknown` or `commit changes
    this path, introducing commit unknown`). `N` counts the other findings (at most 999).
  - A restricted commit reads `<class>: restricted commit <commit>[, earlier finding:
    <detector>[, <qualifier>]]`.
  - **A path is never shown**, nor a matched value or a scanner message. A hold the worker can
    explain only by findings restored from a saved publication intent has no recorded scan
    tip, so it reads `(proof_unavailable)`.
  - A repeated hold of the same shape is posted once until the next confirmed publish (a
    hold whose error a later failure replaced is tracked separately, so the same shape can
    appear once more that way). A routine publish (tick, milestone or iteration) posts at
    most 16 distinct hold lines between confirmed publishes, then one `(further routine
    holds not shown until the next publish)` line; the rest reach only the worker's log. On
    a routine publish, a replaced hold has its own budget of 16 lines and no notice; past
    it, nothing is posted. A park, pause, capture, credential switch or shutdown publish is
    never capped.
  - When a run parks at `retained_recovery_adoption_failed` for the same reason, the owner
    sees the same kind of evidence on the run itself; see
    [What held the adoption](run-recovery-wait.md#retained-recovery-adoption-failed).
- **Precedence.** It ranks below looping (both causes), the plan and code
  cross-check waits, an account cooldown wait, stalled, a long tool call and a
  silent delegation, and above only the final near-timeout check.
- **No per-run Slack DM.** The Slack root status line reads _"checkpoint
  publication withheld"_, but the owner gets no per-run nudge for this flag.
- **Clearing.** It clears only after a later checkpoint publication is admitted and
  accepted, and only if no newer trusted finding arrived after that admission. A scan
  finding alone, or the passage of time, does not clear it.

### Closing directive in a commit message

On an issue run, before a routine checkpoint publish of new work (a tick, an iteration
boundary or a milestone), the worker reads the new commit messages above the checkpoint
floor, using the same fail-closed reader as the publication-time guard. If any commit
carries a closing keyword for the source issue (for example `Fixes #N`; `Refs #N` is
fine), it posts one `worker` feed line, once per set of commits:

`new commit messages in the checkpoint candidate carry a closing keyword for the source
issue: N commit(s): <full SHAs, at most 10, then "and K more">; the publication-time
guard refuses a non-closing delivery whose outgoing history contains a closing
directive`

- **Observability only.** The notice does not hold or delay the publish beyond the
  bounded read (capped by the 60 s checkpoint scan timeout), does not ask the lead to do
  anything, and does not say anything was uploaded. It does not raise the _publication
  withheld_ flag.
- **Where it runs.** Tick, iteration-boundary and milestone publishes. It does not run
  on the done checkpoint, on sinks (park, pause, capture, credential switch, shutdown,
  retained-recovery uploads), on a publish already withheld for a secret finding, or
  inside a Codex permit.
- **Unreadable messages.** If the read fails, nothing is posted and the checkpoint
  proceeds.
- **Unchanged.** The publication-time guard still refuses a non-closing delivery whose
  outgoing history contains a closing directive. Checkpoint refs do not close issues.
- **Known limit.** A Codex milestone published inside a permit (GitHub, with an overlay,
  no secret variables and within the scan budget) is not checked, and its commits fall below the floor once
  published, so no notice appears for them; the guard still applies at delivery.
  Worker-owned rewording is tracked in [#5055](https://github.com/vtmocanu/uzi/issues/5055).

## This is an early-warning aid, not a guardrail

A flag never stops, kills, or requeues a run — the idle and iteration caps
remain the only things that actually end a run outright; reaching
`RUN_TIMEOUT` no longer does (see [Running out of
time](#running-out-of-time) above) — it parks and waits for you instead. Run
health exists so you notice a sick run sooner than a hard deadline would
tell you, nothing more. Treat the badge as a hint to go look, not as proof
something is wrong (or that nothing is).

## Account cooldown waits

Owner surfaces show `waiting for account cooldown` with
`account_cooldown_class` (`rate_limit` or `overload`) and
`account_cooldown_eligible_at`, including finite per-run recovery spread.
Health `waiting_account_cooldown` changes neither lifecycle nor worker queue
reason. Required blocked work can explain the wait; optional background advice
cannot label an otherwise working root blocked. Ordinary waits use existing
wall or whole-call deadlines. Owner revision dispatches use their own
admission deadline. Waiting records no model processing, progress or productivity.

Current ownership, positive claim generation, credential binding and revision
source must match an accepted active snapshot with a 45-second lease.
Omission, expiry or source/status changes clear specialized metadata on an
accepted fresh read. Foreign shared/admin summaries omit class and time.
Missing, disabled or unsupported optional snapshots (including an old API)
leave specialized visibility unknown; operation enforcement remains independent.
Absence proves neither cooldown nor a hung model.

Independent faults, freshness and near-spent wall warnings retain precedence.
Entry, extension, refresh, expiry and exit do not send per-run Slack nudges.
Identical root renders are deduplicated for cooldown churn; unknown/faulted roots
can still need edits and later genuine faults can notify normally.
See [Temporary account admission waits](rate-limits.md#temporary-account-admission-waits).

## Timing

Threshold flags are (re-)computed on a periodic sweep, so one can appear a
little after its raw threshold — never before. This is most visible on **waiting for
worker**: the clock starts when the run enters the queue, so a run queued
right at the threshold may take one more sweep before the badge shows up.
The account-cooldown owner overlay also validates evidence at read time and can
appear before that sweep; operation admission does not immediately recompute
every health signal. The wait stays quiet until a fresh health read: reaching
the earliest eligibility time triggers no fake activity or progress event.

## Tuning or turning a flag off

An admin can change a threshold, or disable its threshold-based signal by
setting it to `0`, from **Admin → Instance → Run health** — see
[Admin settings](./admin-settings.md#run-health). The loop-detection window
itself (how many repeats, over how large a window) isn't tunable; the other
thresholds are — the plain seconds thresholds, and **near timeout**'s share of the
run's wall-clock budget (a percent, not a duration, so it means the same
thing regardless of the run's timeout or frozen budget). The undelivered-outcome
**stalled** reason is the other exception: its threshold is fixed at 4 of the
api's heartbeat intervals and setting **stalled** to `0` does not disable it;
only turning run health off entirely does. Setting **Long tool call after**
to `0` turns off only the [long tool call](#long-tool-calls) reason.

Related: [Paused on a usage limit](run-limit-wait.md) · [Why was my run stopped automatically?](run-auto-stopped.md) · [Configuration](configuration.md)
