# ADR-4809: Eval trials pin their inputs and freeze artifacts without forge writes

**Status**: Accepted and implemented. Landing verification and deployment activation are pending.

**Date**: 2026-11-28

**PRD**: [#4809, Evals core](../prds/done/4809-evals-core.md)
**Umbrella**: [#4808, Evals shared contract](../prds/4808-evals.md)

## Decision (summary)

> Use a repo-scoped, issue-less, report-only `eval_trial` run kind on the
> ordinary worker lane. Gate claims on `eval_trial_v1`, keep delivery credentials
> out of trial claims, and freeze the first accepted artifact on the API.
> Admit trials sequentially against one frozen input and consent revision.

## Context

Ordinary issue runs share forge state and may start at different commits.
A separate kind avoids the issue-run uniqueness constraint, branch naming,
lifecycle notifications, and delivery reactors. `evals.issue_iid` records the
source issue and `runs.issue_iid` is null. The worker will use a run-ID-derived
local branch at the pinned commit. The core covers open issues, local artifacts,
and owner-scoped CLI and API access. Grading, draft publication, holdouts,
statistics, and the web tab belong to later umbrella PRDs.

## Decisions

### I1 — Structural forge silence

A trial claim will leave `secrets.forge_pat` empty. A separate fetch credential
will be scoped to the worker's clone and fetch seam through per-process Git
configuration. It stays out of repository config, the agent environment, and
the workspace. The worker will take the artifact delivery path and bypass pushes,
checkpoint refs, held and terminal publication, and salvage, including on
shutdown and recovery. Direct delivery paths that require `forge_pat` fail
closed. Independently, the API will refuse trials on worker routes for
publication and preservation, MR threads and descriptions, live issue reads,
cross-run memory, and decisions memos. API-local archives remain allowed.

The fetch credential can still write at the forge. The worker/agent UID split
protects the worker's private process state and files within the existing
hardening boundary. On a same-UID worker, agent code can potentially read them
and recover the credential. Structural forge silence covers uzi's supported
execution paths. Same-UID deployments retain the credential exposure described
in [process hardening](../docs/proc-hardening.md).

Future [#4811](../prds/done/4811-evals-draft-prs.md) publication will be an authorized
API operation after every trial is terminal. Its exception is limited to
creating an absent eval branch at the neutral commit, opening and labeling the
draft PR, and custody-checked cleanup with an exact-old-tip branch delete.
The cleanup will re-read draft and merge state before closing. A concurrent
forge change between that read and close remains a risk for #4811 to record.
Remote checkpoints stay disabled in both modes.

### I2–I3 — Frozen inputs, sequential admission, and artifact settlement

Create will freeze the issue text and digest, exact base commit, and candidate
configuration, including any custom provider revision and key binding. Trials
share the prompt, tools, budgets, and plan auto-approval. In-run cross-check
and cross-trial memory are disabled. The next trial can be admitted after the
previous run is terminal and its final usage fold is recorded. Questions or
blocked approvals end the trial as needing a human. Usage-limit waits count
against the trial wall. Wall expiry fails the trial and worker loss before
settlement records `infra_failure: worker_lost`. Trials have no resume or requeue
path. Grading and holdouts will consume frozen output after settlement without
altering, resuming, or gating the trial.

The worker will snapshot the final tracked changes and eligible untracked
files, excluding ignored untracked files and worker scratch. The local capture
commit identifies `head_sha` and its tree identifies `tree_sha`. The binary
patch must reconstruct `tree_sha` from `base_sha`. The thin pack will carry one
neutral commit with that tree, `base_sha` as its sole parent, and fixed author,
committer, date, and message. Only that neutral commit is in scope for future
publication. Its ID may equal `head_sha` when the local capture has the same
parent and metadata. Candidate history is outside the publication contract.

The API ingest will cap the patch and thin pack at 2 MiB each and accept a
size-only outcome for `diff_too_large`. The API validator checks bounded pack
framing and binds the canonical neutral commit to the declared parent and tree.
It treats the patch as opaque and leaves thin-pack deltas unresolved. The worker
checks patch reconstruction before upload, and consumers must recheck it before use.

The first accepted upload will freeze the artifact and settle the trial and
run atomically. The receipt is scoped to the trial's run, authenticated worker,
claim generation, and server-computed digest of the accepted payload. A matching
retry returns the original receipt after a lost response. A stale or foreign
claim or a conflicting digest cannot replace the result. The receipt attests to
acceptance for that claim and payload. Forge authorization, reconstruction, and
grading have separate boundaries. Retention will purge bytes 30 days after eval
end, subject to earlier eviction under the 200 MiB owner cap for patch and pack
bytes together, while preserving summary fields.

### I4–I7 — Downstream input boundaries, consent, and reporting

- **I4, blinding.** A future grader gets the frozen task, rubric, and anonymous
  diff. Harness, model, provider, branch, commit metadata, PR URL, and cost
  stay outside that input. Eval-generated commits omit co-author trailers.
- **I5, holdout secrecy.** [#4812](../prds/4812-evals-hidden-tests.md) will keep
  the hidden bundle out of trial workspaces, traces, prompts, PRs, and grader
  inputs. Any aggregate pass/fail counts belong to that later decision.
- **I6, ownership and consent.** Owner-scoped `/api/evals` will serve cookie
  sessions with CSRF on writes and CLI bearer tokens. Idempotent create returns
  a draft and admission summary covering the planned trial count, expected spend
  or missing estimate, and ordinary worker slot usage. The design caps admission
  at six trials per eval and two non-terminal evals per owner. Confirm binds
  consent to the draft revision.
  An edit invalidates prior consent. Repo access and candidate credentials or
  providers are owner-scoped. Future reviewer runs and diff disclosure to
  reviewer endpoints require consent in that summary. The spend threshold is
  an admission check against folded prior usage. Estimates and missing usage
  preclude a hard cost ceiling.
- **I7, interpretation.** Results compare harness-plus-model configurations.
  Reports carry queue, elapsed and active time, usage-limit wait count, and
  cost provenance. Active time includes usage-limit waits. Custom-provider
  duration reflects the endpoint. Missing cost stays unknown. Until grading,
  pass means completion with a non-empty diff. Infrastructure failures are
  reported separately and excluded from pass denominators.

### Eval settings and failure state

`evals.trial_settings` accepts a JSON object with numeric version 1. SQL NULL
is reserved for legacy evals with `max_trials = 1`.
`evals.failure_reason` is optional and can be set only when the eval is failed.

## Rollout and rollback

The published eval branch initially used migration 00560. Default-branch 00560
belongs to module user data. Before upgrading any persistent database that
applied the branch's eval migration as 00560, require a tested reconciliation
reviewed by a DBA.

The [core migration](../api/internal/store/migrations/00562_evals_core.sql)
widens both `runs_kind_check` and `runs_kind_shape` in one transactional
`ALTER TABLE`. PostgreSQL `NOT VALID` skips the scan of existing rows while
enforcing the replacement checks on new inserts and updates. The previous
validated domain is contained in the new one. The catalog still records the
new checks as unvalidated. An explicit later `VALIDATE CONSTRAINT` would scan
historical rows. The change still takes an `ACCESS EXCLUSIVE` lock on `runs`.

`SET LOCAL lock_timeout = '5s'` limits each lock wait. On timeout the
transaction rolls back and API startup surfaces the migration error. Retry
startup with the same eval-aware binary after contention clears. The migration
runner retries the initial connection and propagates DDL errors.

Down takes exclusive locks on `runs` and the eval tables before checking for
any `runs.kind = 'eval_trial'` row. It refuses before dropping tables or
narrowing the checks if a trial run remains. Deleting an eval cascades through
its candidates, trials, and artifacts while preserving the run history, so it
does not clear the run-history guard. A separate guard refuses Down while any
eval row remains, including a draft with no runs. Reserve Down for pre-use
schema reversal.

Deploy the eval-aware API before trial admission. The protocol gate applies at
claim, placement, health, hibernation wake, and
ephemeral provisioning. Old workers can coexist behind that gate. Before
admitting trials, confirm the configured ephemeral worker image advertises
`eval_trial_v1` on registration. The reaper replaces a registered
incompatible worker bound to a never-claimed trial. An old image pin can
keep producing incompatible replacements at the existing provision and reap rates. Before trial
rows can exist, bring every API replica to a version that enforces both the
claim and route boundaries and the repeated-trial settings snapshot. Keep
eval ingress closed during the API rollout. An older
binary can run older claim and lifecycle queries against the widened schema.
After activation, recover by rolling forward with an eval-aware API, even if
admission has stopped and eval records have been deleted.

## Grading rollout

Keep eval ingress closed during a mixed-version API rollout. Upgrade every API
replica serving eval or worker traffic and stop or fence legacy maintenance
processes sharing the database, even if they are already drained from ingress.
Upgrade or fence all owner and shared provider edit and pruning paths, and let
their in-flight writes finish before permitting reviewer-bearing drafts.
Before reopening eval ingress, confirm every remaining process is running the
complete #4810 release. Check claim, credential release and route fences, and
verify worker registration on the provisioned image.

After the cutover, enable grade admission using `UZI_EVAL_GRADING_ENABLED`.
It defaults to false. With it off, the progression worker leaves expected
grades pending without creating a run or starting the grade clock. Grade
workers must advertise `eval_grade_v1`. A provider-bound reviewer also
requires `eval_grade_provider_v1` and the engine's provider protocol together
with `claude_provider_judge_v1` or `codex_provider_checker_v1`. Verify the
provisioned workers advertise the Codex checker capability with the configured
live checker lane before enabling provider grades on Codex. Grades use ordinary run slots, including when
the live checker pool is busy. A provider binding that becomes unusable
settles as reviewer unavailable without sending the diff to another endpoint.

From the first reviewer-bearing draft onward, the complete #4810 release is
the API rollback floor, including when admission is disabled or evals have
been deleted. Roll forward within that floor. The migration Down guard
refuses reversal while reviewer configuration or grade run history remains.
Use Down only before first use.

Pairwise grading starts only after all single grades settle. A new pairwise
draft requires revision-specific consent and a database acknowledgement
before the API can confirm it. Pairwise claims require `eval_grade_pairwise_v1`
in addition to the single-grade and corresponding provider capabilities.
Verify this capability on the provisioned worker image before activation.

Record the full-release floor in deployment history as soon as the first
reviewer-bearing draft is persisted. A rollback rehearsal must refuse binaries
from before M1, M1 and M2 when that draft exists with zero grade runs. Repeat
after activation, after switching admission off and deleting the eval. The
recorded floor still applies. Drain or fence each old maintenance process,
including replicas with no eval listener, before reopening eval ingress.

Each paired claim verifies both artifacts in independently disposable trees
before releasing a native Codex credential or calling the reviewer. Its
model pass has no repository or worker tools. Native Codex refresh is
disabled. The owner's report reads both orders, grades, and eval status in
one snapshot.

Grade work reuses the worker-owned exact-SHA cache. Artifact input,
reconstruction, tree export and rendered prompts have their own size limits.
An in-flight cold fetch has no hard byte ceiling. Worker admission headroom,
time limits, redirect refusal and scoped credentials still apply.

## Owner decision on cold Git disk use

Trial count, wall time, upload limits, and retention bound different parts of
the workload. They supply no byte ceiling for a cold clone or fetch, Git pack
ingestion and temporary files, checkout expansion, or capture-time Git objects
while the operation is running. A pinned SHA fixes content identity and leaves
the bytes required to obtain or materialize it unbounded by the eval. Pressure
checks, admission headroom, timeouts, and cleanup mitigate growth. An in-flight
operation can fill shared storage before those controls respond.

Hosted workers have provisioned volumes and pressure mitigation. The hosted
`ephemeral-storage` request is scheduling capacity and the worker data PVC
is shared by worker activity. Compose mounts a worker data volume and relies
on Docker host storage. Neither deployment supplies a per-trial in-flight Git
disk bound or protects sibling work from a trial exhausting shared storage.
See the [worker disk architecture](../ARCHITECTURE.md#worker-disk-observed-on-the-heartbeat-self-healed-by-the-controller-prd-837).

The owner accepted this residual risk for core evals using plain Git fetch.
A cache hit can reuse the pinned commit. On a miss, the worker requests that
commit without fetching tags, recursing into submodules, or refreshing the
usual remote-tracking refs. A single requested commit can still require a large
pack and checkout. Core evals have no hard per-trial disk quota or aggregate
eval-specific disk budget. Trials run sequentially within one eval and use
ordinary worker slots. Concurrent evals across owners, and ordinary runs on
the same storage, can add up to more than the available capacity.

Keep the pinned-fetch and forge-silence regression coverage. A regression that
exercises a dedicated disk guard applies if that guard is added. The accepted
plain-fetch path has no dedicated disk guard to exercise, and its tests provide
no proof of a disk ceiling. This decision resolves the storage-risk question.
The PostgreSQL 18 integration tests cover creation, one-at-a-time claims,
frozen artifact download and a spend stop after two metered trials. A
registered legacy ephemeral worker cannot claim. Reaping it releases the
bound-worker slot and a capable replacement can claim. The deployment
image and strict packaged Codex run require exact-head verification.

## Addendum (issue #5136, 2026-12-12): opt-in paired admission

An eval can opt in at create to admit both candidates of an ordinal together
(`evals.paired`, default false). Sequential admission, one trial at a time, stays
the default and is unchanged. The decision summary above describes that default.
See [Paired admission](../docs/evals.md#paired-admission) for the user contract.

**Disk and slots.** Two concurrent checkouts per eval double that eval's disk and
run-slot use while a round runs. The owner accepted this for the opt-in mode and
added no new disk guard, restating the premise of the cold-Git-disk decision
above: the pinned-fetch path has no per-trial or aggregate eval byte ceiling.
Pairing makes both trials of a round eligible together and worker capacity
decides when each starts. Both may share one worker's CPU and disk, which can
skew active time. Placement is unchanged. This skew is a residual risk.

**Rounds.** A round is the not-started trials at the lowest pending ordinal. It
opens only when no trial of the eval is running and every earlier admitted
trial's run is terminal with finalized usage, and its trials are admitted in one
transaction, all or none. The spend threshold is checked before a round opens
(and, on graded or holdout evals, on each progression pass) and never cancels an admitted trial, so a started round can exceed it.

**Database gate.** A unique index allows one running trial per candidate for every
eval. A running-gate trigger replaces the old one-running-per-eval index: a
sequential eval still admits one running trial, a paired eval the trials of one
ordinal. The trigger's no-op eval-row `UPDATE` serializes every transition into
running for that eval. A trigger freezes `evals.paired` after create.

**Rollout flag.** `UZI_EVAL_PAIRED_ADMISSION_ENABLED` (default off) gates only
creation of a paired eval, refused with 409 `paired_admission_disabled`. Enable
it after every admission writer runs this release: an older writer admits one
trial of a paired round at a time and the round gate then waits.

**Compatibility, scoped.** Product writers use `READ COMMITTED` and keep the
sequential behavior. Raw SQL at `REPEATABLE READ` or `SERIALIZABLE` can get
`40001` on a legal first transition to running when a concurrent transaction
updates the eval row, which the old index did not do. The claim is not wider.

**Stopped paired eval.** A claim refusal can fail a paired eval while the other
trial of its round runs. Maintenance cancels that peer on a later pass, and the
owner's cancel does so at once and revokes publication authority; a peer cleanup
error normally still lets the revoke commit before the error is returned, while
an ended request or an earlier failure can leave it undone, so a failed cancel is
simply retried (the revoke is idempotent). Delete is refused while the
peer runs. Rollback is ordered: flag off, no two running trials, no stopped eval
with a running peer and no unconfirmed paired draft (its reviewed revision would
silently change meaning), API stopped, then goose down through the paired mode
migration (00616) and its concurrent index migration (00615) to the older
release's head before starting the older binaries. The mode migration's Down
refuses with a named message if the paired state is unsafe to roll back.

## Addendum (issue #5142, 2026-12-15): the owner extends a running eval's trial time limit

The owner of a running eval can add time to its trials' wall limit, and a near-limit
warning shows how much of it each running trial has used. I2–I3 above are kept (the
base limit is frozen at create, a trial's wall starts at its first claim and usage-limit
waits count against it) with one change to I3: "wall expiry fails the trial" gains an
exception. A trial that stops at an earlier deadline because its worker did not apply a
later extension settles as the infrastructure failure `wall_extension_unapplied`,
outside the comparison denominator, instead of failing its candidate (D7). Extensions
are recorded on top of the base, and an extension that would take the limit over
`RUN_WALL_CEILING` is refused; an unextended base can already be above it when
`RUN_TIMEOUT` is above 72 hours. Landing verification and deployment activation are
pending, and the flag ships off. See
[Extending the time limit](../docs/evals.md#extending-the-time-limit) for the user
contract.

**D2: the deadline is a ledger fact.** Migration 00617 adds an append-only ledger of
extensions, a per-trial counter and a delivery table, and replaces the deadline
trigger. A deadline moves only forward, and only when a ledger row that the same
transaction appended pays for exactly that move. The first stamp is anchored to claim
time plus the base limit plus the recorded extensions, so a stamp from a replica that
does not know the ledger, for an eval that has a recorded extension, raises `40001` and
is retried instead of committing a short wall. The ledger refuses updates, and refuses
deletes while its eval is unfinished or has a running trial. Both trigger functions pin
`search_path`, because a temp table or a session `search_path` could otherwise shadow
the ledger. The triggers guard application writes only: a superuser disabling
triggers, `TRUNCATE` and a logical restore bypass them. Writers lock the eval row, then
the run rows of its running trials, under `READ COMMITTED`, and append at most one
ledger row per transaction.

**Fairness refusal.** The owner extends the eval, never one trial. Every running trial
moves by the same seconds and a later trial is stamped with base plus extensions, so
the candidates keep one limit. Any trial already settled `wall_exceeded` refuses the
extension, because the later trials would otherwise run under a limit that trial never
had. A trial that stops at a superseded wall while a later extension was not applied by
its worker is an infrastructure failure outside the comparison denominator, not a
failure of its candidate (D7 has the exact rule).

**Acknowledgement-only "applied".** A delivery row becomes `applied` only when the
worker holding the claim acknowledges the deadline it armed. The extension, the claim
finish and the view never apply one. At a reclaim, the claim finish re-keys a pending
delivery to the new generation when the claimer advertises `eval_wall_extend_v1` and
fails it in place when it does not.

**D7: settlement precedence.** A wall report carries `eval_wall_stopped_at`, and the
API classifies by that deadline, never by arrival time. Equal to the current deadline:
`wall_exceeded`. Earlier, with an applied later delivery: `eval_trial_failed`, checked
first, even when another later delivery is pending or failed. Earlier, with no applied
later delivery and a pending or failed later one: `wall_extension_unapplied`, an
infrastructure failure. Later than the current deadline, unparsable, or earlier with no
delivery targeting a later deadline: `eval_trial_failed`. Without the field, a pending or
failed delivery at the active generation gives `wall_extension_unapplied`, otherwise
`wall_exceeded`. A wall the server observes expire gives `wall_extension_unapplied` only
for a failed delivery at the active generation (its worker refused a later extension),
otherwise `wall_exceeded`.

**In-place capture raise.** Artifact capture follows an extension instead of sealing the
wall. The Git, quiescence and Codex boundaries re-arm on a raise, a quiescence pass cut
by the old deadline re-runs under the raised one, and acknowledgements wait for sync
points so the server never sees a deadline a capture step had not honoured.

**Cause-carried classification.** A capture failure is wall-induced only when it carries
the cut that caused it, by identity, and never by the order of events. Only a cut the
failure carries latches the stop, at that cut's own deadline, which can be earlier than
the current one; a recorded cut the failure does not carry decides nothing.

**The claim marker.** Every eval trial claim carries `wall_extendable`, and its
`run_timeout_seconds` is raised to the largest eval limit (2,073,600 seconds), so the
eval timer is the only wall. The worker refuses deliveries on a claim without the
marker. Claims assembled before the rollout have none, so deliveries to them are
refused and a stop at the original wall settles `wall_extension_unapplied`.

**Residuals, recorded rather than closed.**

- **Residual 1, an I3 gap.** Two capture steps record no cut: a Claude guarded-command
  settle that misses its join and, under the uid split, a scoped-reaper scan in flight
  at the old wall. A failure there keeps today's mapping, usually `artifact_capture`,
  and is counted. I3's "wall expiry fails the trial" is not attributed to the wall in
  those cases.
- **Residual 2.** Run-level surfaces (the run page's deadline, run health, the board's
  deadline and the health DM) keep the frozen run budget, because an extension moves
  only the trial's eval deadline. The eval page is the deadline authority.
- **Residual 3.** A report without the stopped-at field, with an unacknowledged
  extension at the active generation, settles as infrastructure even if only the
  acknowledgement was lost.
- **Residual 4.** Database durability and failover rest on the operator's PostgreSQL
  configuration.
- **Residual 5.** A report delayed past a later deadline can lose to a `wall_exceeded`
  sweep.
- **Residual 6.** Claims assembled before the rollout carry no marker (above).

**Rollout flag and mixed versions.** `UZI_EVAL_WALL_EXTEND_ENABLED` (default off) gates
only new extensions, refused with 409 `eval_extend_disabled` after the idempotent
replay check. Turn it on only once every API and maintenance process runs this release
and trials claimed under the previous release have settled: an old replica accepts an
early `wall_exceeded`, has no eval-wall routes, and, for an eval that has a recorded
extension, its base-only stamp at a trial's first claim is refused and retried, stalling
that owner's claims. Claiming does not check `eval_wall_extend_v1`; extending does,
refusing with `eval_extend_worker_unsupported` while a worker holding a running trial
lacks it.

**Rollback.** The order is: flag off on every replica; finish or cancel until no
extension belongs to an unfinished eval (draft, running or grading) or to an eval with
a running trial, where a stopped paired eval's running peer counts and a cancelled
eval's needs operator repair; complete the steps of any other same-release
migration's rollback that need this release running (for paired admission, steps 1
to 3 of its rollback in the evals docs); stop every API and maintenance process of
this release, because boot reapplies 00617; goose down stepwise, starting with 00617,
and stop at the previous release's head version (the highest migration that release
ships), rediscovering the version each time, and if Down refuses, restart this
release with the flag off and repeat; start the previous release only at that head.
A paired admission Down that refuses has its own restart, which reapplies 00617, so
00617 is rolled back again first. Any other migration
above that head, one that ships in this same release, is rolled back in turn as its own
notes describe. The previous release must never run on 00617: health reports Danger,
`setup` refuses and its first claim of a trial of an eval that has a recorded extension
stalls on `40001`. Down drops finished evals' extension history, so only a backup or
point-in-time recovery restores it.

**Recorded decisions this changes.** The human spec's "limit is frozen at create" now
reads as the base staying frozen, with extensions recorded on top. Its reclaim rule
delivers the organization key at most once under the trial's current wall deadline (the
first-claim deadline plus recorded eval extensions) instead of the original one, and a
reclaim never starts a new wall. I3's "wall expiry fails the trial" gains the
`wall_extension_unapplied` exception above. The human spec's sentence on a trial that
remains claimed (organization-funded Codex trials, `specs/human.md`) said it settles as
`wall_exceeded` when its wall passes; it now names the current wall deadline and
`wall_extension_unapplied` when its worker refused a later extension. ADR-4324's #5028 M3
text (`adr/4324-admin-shared-providers.md`: "the wall settles it as `wall_exceeded`" and
a pre-delivery release that "follows #4900 reclaim and its original wall") stays as a
historical record: read "wall" there as the current wall deadline, and the wall can also
settle it as `wall_extension_unapplied`. The 60-second minimum per extension is a design
choice that matches `uzi run extend`. Not contradicted: extending stays an explicit,
audited owner action (the ledger row records who, when and how much), and run-level
inputs to a trial stay refused with `eval_input_not_allowed`, so the trial time limit is
extended through the eval, not the run.
