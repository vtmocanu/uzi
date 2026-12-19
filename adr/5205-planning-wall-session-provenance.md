# ADR-5205: Planning-wall session provenance: who may re-establish a session after a fresh resume

**Status**: Implemented (store, server)
**Date**: 2026-12-19
**Issue**: [vtmocanu/uzi#5205](https://github.com/vtmocanu/uzi/issues/5205)
**Related**: [ADR-4628](4628-fresh-resume-durable-evidence.md), [#5155](https://github.com/vtmocanu/uzi/issues/5155), [#5165](https://github.com/vtmocanu/uzi/issues/5165)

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

Writers carrying the CASE: `SetRunRunning`, `SetRunAwaitingApproval`, `SetRunLimitWait`, `SetRunRecoveryWait`, `ParkRunForgeUnreachable`, `HoldRunForgeUnreachable`, `HoldRunDataVolumeFull`, `ParkRunDataVolumeFull`, `SetRunProviderRecoveryWait`, `SetRunProviderHold`, `SetRunPaused`, `SetRunAwaitingInput`, `ParkRunRetainedRecovery` (all `runtime.sql`), `ParkWorkerMemoryPressure` (`memory.sql`), `ParkRunPublicationForgeUnreachable` (`publication_resume.sql`) and, after #5205, `SetRunAwaitingFollowup`. `SetRunAwaitingFollowup`'s CASE carries one extra condition, `runs.hold_reason IS DISTINCT FROM 'budget_exhausted'`, independent of status, because it has no wall-park status fence (see Accepted limits). `RestoreFreshResumeTuple` (`fresh_resume.sql`) restores `session_id` together with the saved proof pair, so a restore cannot separate them.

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

## Accepted limits

- **`SetRunAwaitingFollowup` lacks `SetRunAwaitingInput`'s planning-wall status fences** (as written in `runtime.sql`: `NOT (status = 'paused' AND COALESCE(hold_reason = 'budget_exhausted', FALSE))` and `NOT (status = 'queued' AND planning_wall_generation IS NOT NULL AND planning_wall_generation = claim_generation)`). A late follow-up park from the parked flight can therefore move either row shape to `awaiting_followup`, with different consequences:
  - **Resumed-queued row** (marker equal to `claim_generation`): the report's generation is not greater than the marker, so it writes no proof and the gate still withholds the session.
  - **Wall-parked row not yet extended or resumed** (`paused`, `hold_reason = 'budget_exhausted'`): the marker is NULL, or left over from an earlier wall cycle and lower than the current generation. With a NULL marker the gate does not apply to the row at all. With an older marker the late report would otherwise prove the wall-cut session, so the proof CASE also requires `hold_reason IS DISTINCT FROM 'budget_exhausted'`; it writes no proof on this row shape, including on a retry after the row has moved to `awaiting_followup` (the condition does not depend on status, because the query keeps the hold). Either way the row sits in `awaiting_followup` with a stale `hold_reason = 'budget_exhausted'` (the query does not clear it). `ResumePausedRun` admits only `status = 'paused'` and stamps the marker only for that hold, and `ExtendAndResumeWallPark` requires `status = 'paused' AND hold_reason = 'budget_exhausted'`, so neither can run: this wall cycle's marker is never stamped and the run escapes the wall park. The escape remains, but it cannot establish proof: the late report neither creates nor clears proof (both CASEs keep the existing pair). With a NULL marker the fresh-session gate does not apply, so a later claim may offer the stored session without proof, as it could before #5205. With an older marker a later claim withholds the session unless that exact ID already carried proof above the older marker, for example from that flight's own earlier running save, which was a legitimate explicit save. On the requeue-then-claim path only `SetRunRunning` clears the stale hold (`ClaimRun` and `RequeueWorkerRuns` keep it), so there a later flight's follow-up park can prove its session only after that flight's running report has landed (that report can itself carry proof). If the running report is lost, the follow-up park writes no proof and the next claim starts a fresh session: the original #5205 symptom, failing safe, on this escape path only. An owner recovery resume (`ResumeWorkerRecoveryEpisode`, `ResumeMemoryEpisode`, `PrepareFreshResumeClaim`) also clears the hold without stamping the marker; a later flight's follow-up park may then prove its own session at a generation above the older marker without a running report, which is the intended proof for that flight's session. Allowing proof there would need the hold's generation stored; that is accepted rather than built.

  `TestProviderHoldAwaitingGuardLiveDB`'s control case in `providerpark_livedb_test.go` pins that `SetRunAwaitingFollowup` is admitted on a `budget_exhausted` park (it expects one row). The `specs/human.md` rule that late gate, question and readoption operations from the parked flight are refused while the resumed run is queued does not cover this interactive follow-up park. Adding the fences changes interactive park semantics and is out of #5205's scope; it stays a separate recorded follow-up.
- **The worker-report wall park admits interactive runs, while `ParkRunsAtWall` (`r.interactive = false`) and `RunDeadline` exclude them.** That inconsistency is recorded as an incidental finding, not changed here.
- **Rollout.** An older API handling Resume, Extend or the claim can miss the marker or the gate, and an older worker ignores `planning_wall_fresh`; [ARCHITECTURE.md](../ARCHITECTURE.md) already names this as a rollout gap.

## Consequences

A planless interactive Claude task that is wall-parked, extended and loses its running save can again be offered its explicitly saved session. The proof invariant now has a written writer audit, and new session writers have a rule to follow. The cost is one more CASE pair to keep in step with `SetRunAwaitingInput`, and the follow-up park's missing status fences stay a documented limit.
