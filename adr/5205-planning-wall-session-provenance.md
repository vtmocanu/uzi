# ADR-5205: Planning-wall session provenance: who may re-establish a session after a fresh resume

**Status**: Implemented (store, server)
**Date**: 2026-12-19
**Issue**: [vtmocanu/uzi#5205](https://github.com/vtmocanu/uzi/issues/5205)
**Related**: [ADR-4628](4628-fresh-resume-durable-evidence.md), [#5155](https://github.com/vtmocanu/uzi/issues/5155), [#5165](https://github.com/vtmocanu/uzi/issues/5165), [#5233](https://github.com/vtmocanu/uzi/issues/5233)

## Context

[#5155](https://github.com/vtmocanu/uzi/issues/5155) made Extend or Resume after a confirmed Claude planning wall park start a fresh conversation on the next claim. [#5165](https://github.com/vtmocanu/uzi/issues/5165) added three `runs` columns (migration `00620_planning_wall_session_proof.sql`): `planning_wall_generation` (the marker), and the proof pair `planning_wall_session_proof_generation` / `planning_wall_session_proof_id`. The user-facing rule is in `specs/human.md` ("The next offer of a session requires the exact ID to have been explicitly saved by a strictly newer authenticated claim") and in [ARCHITECTURE.md](../ARCHITECTURE.md) next to the wall park.

The proof only holds if every writer that can change `session_id` on a marked row either records proof under the same conditions or cannot record it at all. #5205 audited those writers and found one gap, `SetRunAwaitingFollowup`. This ADR records the invariant, the audit and the rule for future writers.

## Decision

### The marker

`planning_wall_generation` is stamped from the old row on Resume (`ResumePausedRun`, `planning_wall_generation = CASE`, when `hold_reason = 'budget_exhausted'`) and on Extend (`ExtendAndResumeWallPark`), for `harness = 'claude'`, non-`cross_check` runs without an approved plan. A run counts as approved when it has a non-blank plan together with auto-approve, a seeded plan, or an applied, non-superseded `approve_plan` input. On cross-check-gated runs (`plan_cross_check_required OR plan_cross_check_gated`) that input must also be bound to the presented gate (`gate_binding = 'bound'`, the current `gate_revision`, and a presented payload (`gate_presented_payload`) whose `plan_md`, `milestones`, `required_tools` and `size_class` all match the run's current plan text, `milestones_candidate`, sorted distinct `required_tools` and `size_class`); on other runs any applied, non-superseded approval counts.

### The eligibility gate

`planningWallNeedsFreshSession` (`api/internal/workersvc/reconciled_claim_session.go`) applies only to marked rows. A marked row's stored session is eligible only when `session_id = planning_wall_session_proof_id` and `planning_wall_session_proof_generation > planning_wall_generation`. It has two consumers:

- **Claim assembly** (`claim_assembly.go`, `planningWallFresh := planningWallNeedsFreshSession(run)`). Passing the gate does not guarantee an offer: `reconciledClaimSession` can still withhold a reconciliation predecessor's transcript.
- **Retained handoff** (`retained_handoff.go`): both the admission check and the locked recheck refuse a row that needs a fresh session.

The precise property: a proof-less write cannot create proof; a write of a different ID is withheld, because the stored ID no longer equals the proven one; restoring an ID equal to a still-retained proof makes it eligible again, and that ID was explicitly saved by a strictly newer authenticated claim. The gate proves an explicit save. It does not prove which conversation is the "correct" one.

### Who may establish proof

A writer establishes proof only through the proof CASE: a non-NULL reported `session_id`, and the authenticated report generation (e.g. `session_report_generation`; other writers name it `fresh_confirm_generation` or `claim_generation`) equal to `runs.claim_generation` and greater than `runs.planning_wall_generation`. `SetRunAwaitingInput` is the reference shape. For the writers whose parameter is `session_report_generation` (`SetRunAwaitingInput` among them), the service passes `SessionReportGeneration` from the report's claim generation; gate reports that retain or adopt an existing presentation are excluded (`service.go`, `decision.class != gateClassRetain && decision.class != gateClassAdopt`), because they can echo an earlier session.

Writers carrying the CASE: `SetRunRunning`, `SetRunAwaitingApproval`, `SetRunLimitWait`, `SetRunRecoveryWait`, `ParkRunForgeUnreachable`, `HoldRunForgeUnreachable`, `HoldRunDataVolumeFull`, `ParkRunDataVolumeFull`, `SetRunProviderRecoveryWait`, `SetRunProviderHold`, `SetRunPaused`, `SetRunAwaitingInput`, `ParkRunRetainedRecovery` (all `runtime.sql`), `ParkWorkerMemoryPressure` (`memory.sql`), `ParkRunPublicationForgeUnreachable` (`publication_resume.sql`) and, after #5205, `SetRunAwaitingFollowup`. `SetRunAwaitingFollowup`'s CASE carries one extra condition, `runs.hold_reason IS DISTINCT FROM 'budget_exhausted'`, independent of status. It was added when the query had no wall-park status fence; [#5233](https://github.com/vtmocanu/uzi/issues/5233) added the fences (see Accepted limits), and the condition is kept as defence in depth. A row that already escaped the wall park before the fences existed is not repaired. `RestoreFreshResumeTuple` (`fresh_resume.sql`) restores `session_id` together with the saved proof pair, so a restore cannot separate them.

### Writer audit (#5205)

Writers that can set `session_id` without the proof CASE:

| Writer | Why no marked Claude row gains proof there |
|---|---|
| `SetRunWallPark` | Its caller (`wall_park.go`) never passes `SessionID`; the COALESCE keeps the stored ID. |
| `SetRunCompletionHold` | Same: its caller (`completion_permit.go`) omits `SessionID`. |
| `ApplyPolicyHold` | Codex only: `policy_hold.go` returns `ineligible_lane` unless `r.Harness == "codex"` and non-interactive; the SQL requires `harness='codex'`. |
| `ParkRunningCodexAccountUnavailable` | Codex only: `codex_account_runpark.go` requires `run.Harness == harnessCodex` and subscription auth. |
| `SetRunCompleted`, `SetRunFailed`, `SetRunFailedPlanRejected`, `FailJobRunWithoutResult` (`jobs.sql`) | Terminal; no later claim offers the session. |
| `ResumePolicyHold` | Only clears the ID (`fresh_from_saved_work`, `fresh_one_claim`) or keeps it. |
| `SetRunAwaitingFollowup` | **Gap, fixed in #5205** by adding the proof CASE, with the extra `hold_reason IS DISTINCT FROM 'budget_exhausted'` condition, and passing `SessionReportGeneration`. |

The reachable follow-up path: an interactive Claude task is planless, so its wall park is marked on Extend. A worker can wall-park it (the pre-attempt `REASON_WALL` boundary in `agent/src/sdk-executor.ts`, `parkForWall` in `agent/src/runner.ts`). After Extend, the next flight's best-effort running save (`onSessionId`, whose `reportState({ status: "running" })` failure is only logged in `.catch`) can be lost. The follow-up park report (`status: "awaiting_followup"`, stamped by `reportState` with `claim_generation` and the observed `session_id`) is then the first explicit save of that session, and without the CASE a claim that follows with no further save withholds that legitimately saved session. Only a later explicit save in the same flight can establish proof first, for example the follow-up wake's `SetRunRunning` report, which `reportState` stamps with the claim generation and observed ID. Once such a claim has withheld the session, the worker starts a fresh session and the old ID is never proven.

**Rule for future writers.** A new non-terminal writer that sets `session_id` from a worker report must either carry the proof CASE, with the service passing the authenticated report generation (e.g. `SessionReportGeneration`) only for reports that are not echoes, or document in its query comment why no marked Claude row can reach it.

### Gate-interval banking

Gate writes credit the elapsed `awaiting_approval` / `awaiting_input` interval to `budget_paused_seconds`, computed from the OLD row's `status_since`. Three writers advance the boundary monotonically with `status_since = GREATEST(runs.status_since, now())`, so a transaction that began earlier but commits later cannot move the boundary backwards and let a later write count the same seconds twice: `SetRunAwaitingApproval`, `SetRunAwaitingInput` and `SettleRunClarificationToGate`. `SetRunRunning` is different: it banks the old gate interval on exit to `running` and stamps plain `now()` on entry. Credits round to whole seconds per write. Known edges: a transition from a question to a completion hold can leave the question interval unbanked, and a lost answer state report can let a later presentation over-credit. This ADR records the arithmetic; #5205 does not change it.

## Follow-up park fences (#5233)

[#5233](https://github.com/vtmocanu/uzi/issues/5233) closed the gap that #5205 had recorded as a limit: `SetRunAwaitingFollowup` lacked `SetRunAwaitingInput`'s planning-wall status fences, so a late follow-up park from the parked flight moved either wall row shape to `awaiting_followup` and the run escaped the wall park (`ResumePausedRun` and `ExtendAndResumeWallPark` both require `status = 'paused'`). The fix has four parts. The worker is not changed.

- **SQL fences.** `SetRunAwaitingFollowup` now carries both of `SetRunAwaitingInput`'s fences: `NOT (status = 'paused' AND COALESCE(hold_reason = 'budget_exhausted', FALSE))` and `NOT (status = 'queued' AND planning_wall_generation IS NOT NULL AND planning_wall_generation = claim_generation)`. They are the backstop for reports the service checks below do not refuse: legacy reports with no claim generation, and stamped rows that carry a `stop_kind`. The proof CASE's `hold_reason IS DISTINCT FROM 'budget_exhausted'` condition stays as defence in depth, and a row that escaped before the fences existed is not repaired.
- **Scoped service refusal (recorded deviation).** `ownerHoldRefusesReport` (`api/internal/workersvc/diskpark.go`) refuses `awaiting_followup` only for an interactive task whose report carries a claim generation, on a wall-parked row (`paused` / `budget_exhausted`) and on a queued-at-marker row. `awaiting_input` and `awaiting_approval` keep their unconditional refusal on the queued-marker row. The issue's literal change would have listed `awaiting_followup` there for every kind; the scoped form keeps `ErrMissingClaimGeneration` and the 400 kind validation for non-interactive runs. The unconditional SQL queued fence still protects every queued-marker row.
- **`stale_claim` answer.** When the refused report is the wall-parked interactive flight's own (a stamped generation equal to the row's, claim not released, no `stop_kind`, not publication-auth fenced), the api answers 409 with `disposition: "stale_claim"` and the run DTO, and writes nothing. Shipped workers already map that answer to their stale-claim stop, so they stop inside the state report, before the generic "could not park the interactive task" failure handling runs. Every other refusal keeps its current answer: the generic 409 for a row with a pending stop, the publication-auth fence, a terminal row, the SQL-fence refusal of a legacy report.
- **Interactive `failed` refusal, for journals already in flight.** A `failed` report from the interactive flight at the parked generation (claim unreleased, no `stop_kind`, wall-parked or queued-at-marker) is answered `stale_claim` and not written, after the undrained-message fence so no transcript is discarded. The worker-report callers of `SetRunFailed` (the `failed` arm, the `limit_wait` non-park branch and the forge-park fail) pass an opt-in, `refuse_planning_wall_queued`, that leaves an interactive task's queued-at-marker row unchanged. Other run kinds, non-interactive tasks and any row with a `stop_kind` (owner cancel or stop, system stamps) keep their current terminal behaviour. This covers a `failed` an old worker journaled from an earlier generic refusal, which would otherwise fail the owner-extended run.

### Rollout

The api rolls first and the workers later. Shipped workers are covered once every api replica runs this change; until then an older api replica still admits the late park, which moves the run to `awaiting_followup`; on the paused shape Extend then no longer matches the parked run, and a later `failed` refusal does not restore the park. An older API handling Resume, Extend or the claim can miss the marker or the gate, and an older worker ignores `planning_wall_fresh`; [ARCHITECTURE.md](../ARCHITECTURE.md) already names this as a rollout gap.

- **Upgraded api, shipped workers.** A late stamped follow-up park from an old interactive flight, with no stop pending, is answered `stale_claim` and the flight stops through its existing stale-claim handling. It sends no terminal report and settles no recovery custody. On the paused shape the worker keeps its clone and HOME. On the queued shape it keeps the source with a stopped-source record, and HOME is not kept; the next claim on a #5207 marker run starts a fresh conversation and is not handed the session, so no input that claim uses is lost, but the old worker's local transcript copy is not retained. A row with a pending stop keeps the generic refusal, and the stop settles the run.
- **When the run is claimable at G+1 after Extend.** Custody is preserved either way, and both paths are subject to the existing affinity, custody, `pending_overflow` and claim-capability rules.
  - (a) A live old worker stops, or retires a failure journal through `stale_claim`. Its next full-replacement heartbeat drops the `worker_active_runs` row, and `ClaimRun` then offers the run. Only that worker can claim it while it is live or draining. A #5207 marker run needs `planning_wall_fresh_v1`, which pre-#5207 workers lack, so until such a worker is replaced, goes stale and not draining, or the affinity ceiling passes, nobody claims it.
  - (b) The old worker is gone with a journal left. The run waits for the terminal-pending lease (`TERMINAL_PENDING_LEASE`, 1h by default) to expire after the worker's last refresh. No lease or journal semantics change, and `ClaimRun` is not modified.
- **Old api replicas** still admit the late park until the api roll completes (the base bug): the run moves to `awaiting_followup` and the flight waits for a follow-up. On the paused shape Extend then no longer matches the parked run, and a later `failed` refusal on an upgraded replica does not restore the park. The `failed` refusal protects only rows an old replica has not already moved.
- **Retained clone growth.** On the queued shape the stopped flight keeps its clone as a stopped source while the same worker re-claims at G+1. This is the stale-claim arm every worker version takes against an upgraded api, not only during the mixed-version roll: one extra retained clone per late follow-up report that races a wall park and Extend, kept until operator or stopped-source cleanup.

## Accepted limits

- **Refusals that still get the generic 409.** A shipped worker takes its generic failure handling, which can settle recovery custody and retire the clone, on: a stamped follow-up park on a row with a pending `stop_kind` (the stop settles the run); a server-side wall park followed by Extend, which clears `worker_id`, so the report gets a 404 `run_not_owned`; and a refusal from an old api replica during the roll.
- **Buffered follow-up skip path.** When a follow-up is already buffered the worker sends no park report, so one turn can run before `SetRunRunning` is refused. Not changed here.
- **Checkpoint-publication fact.** A fact piggybacked on a `failed` report that is answered `stale_claim` is neither recorded nor echoed, as for every `stale_claim` answer. Diagnostic only.
- **The worker-report wall park admits interactive runs, while `ParkRunsAtWall` (`r.interactive = false`) and `RunDeadline` exclude them.** This is intended: an interactive task can be wall-parked by its own worker (PRD #517, #4179), and the server-side sweeps leave interactive runs to their worker.

## Consequences

A planless interactive Claude task that is wall-parked, extended and loses its running save can again be offered its explicitly saved session. The proof invariant now has a written writer audit, and new session writers have a rule to follow. The cost is one more CASE pair to keep in step with `SetRunAwaitingInput`. After #5233 the follow-up park carries the same status fences, a late park from the parked flight cannot move the row, and a shipped worker that reaches the upgraded api stops quietly when no stop is pending.
