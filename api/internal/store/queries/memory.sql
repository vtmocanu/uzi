-- name: GetMemoryRunForUpdate :one
-- Serialize memory admission, outcome and hold after the caller locks the worker.
-- Tenant-scoped rather than worker-scoped so an old worker can read its immutable
-- intervention history after a new claim. Lock applicable parents before checkers.
WITH candidates AS MATERIALIZED (
    SELECT runs.id, runs.kind FROM runs
    WHERE runs.id = @id AND runs.user_id = @user_id
), parent_mapping AS MATERIALIZED (
    SELECT candidates.id AS run_id, parent.id AS parent_id
    FROM candidates
    LEFT JOIN cross_checks cc ON candidates.kind = 'cross_check'
        AND cc.checker_run_id = candidates.id
    LEFT JOIN runs parent ON parent.id = CASE WHEN candidates.kind = 'cross_check'
        THEN cc.lead_run_id ELSE candidates.id END
        AND parent.kind <> 'cross_check'
), locked_parents AS MATERIALIZED (
    SELECT lead.* FROM runs lead
    WHERE lead.id IN (SELECT parent_id FROM parent_mapping)
      AND lead.kind <> 'cross_check'
    ORDER BY lead.id
    FOR UPDATE OF lead
), parent_lock_set AS MATERIALIZED (
    -- Consume every selected parent lock before taking a checker lock.
    SELECT array_agg(id) AS ids FROM locked_parents
), eligible_candidates AS MATERIALIZED (
    SELECT DISTINCT mapping.run_id
    FROM parent_mapping mapping CROSS JOIN parent_lock_set locks
    WHERE (mapping.parent_id IS NULL OR mapping.parent_id = ANY(locks.ids))
)
SELECT runs.* FROM runs WHERE runs.id = @id AND runs.user_id = @user_id
  AND runs.id IN (SELECT run_id FROM eligible_candidates)
FOR UPDATE OF runs;

-- name: GetMemoryIntervention :one
SELECT * FROM memory_interventions WHERE intervention_id = @intervention_id;

-- name: InsertMemoryIntervention :execrows
INSERT INTO memory_interventions
(intervention_id, run_id, user_id, worker_id, register_nonce, claim_generation,
 memory_episode, admitted, allowance_used, policy)
VALUES (@intervention_id, @run_id, @user_id, @worker_id, @register_nonce,
 @claim_generation, @memory_episode, @admitted, @allowance_used, @policy)
ON CONFLICT (intervention_id) DO NOTHING;

-- name: ChargeMemoryIntervention :one
UPDATE runs SET memory_policy=COALESCE(memory_policy, @policy::jsonb),
    memory_intervention_count=memory_intervention_count + 1, updated_at=now()
WHERE id= @id
RETURNING *;

-- name: FreezeMemoryPolicy :one
UPDATE runs SET memory_policy=COALESCE(memory_policy, @policy::jsonb)
WHERE id= @id RETURNING *;

-- name: RecordMemoryOutcome :one
UPDATE memory_interventions SET outcome=COALESCE(outcome, @outcome::text),
    outcome_at=COALESCE(outcome_at, now())
WHERE intervention_id= @intervention_id AND admitted
RETURNING *;

-- name: MemoryParentEligible :one
SELECT (EXISTS (
 SELECT 1 FROM cross_checks cc JOIN runs lead ON lead.id=cc.lead_run_id
 JOIN runs checker ON checker.id=cc.checker_run_id
 WHERE cc.checker_run_id= @id AND cc.lead_claim_generation=lead.claim_generation
 AND lead.id=checker.target_run_id AND lead.user_id=checker.user_id
 AND lead.kind <> 'cross_check'
 AND lead.claim_released_at IS NULL AND (lead.status IN ('claimed', 'running') OR (cc.stage = 'code' AND lead.status = 'awaiting_followup' AND lead.kind = 'task' AND lead.interactive))
 AND ((cc.stage = 'plan' AND cc.round = (SELECT max(latest.round) FROM cross_checks latest WHERE latest.lead_run_id = cc.lead_run_id AND latest.stage = cc.stage) AND (cc.round = 1 OR (cc.automatic_rounds_enabled AND cc.round <= cc.automatic_revision_limit + 1)) AND cc.verdict = 'pending') OR (cc.stage = 'code' AND cc.outcome = 'pending' AND cc.interrupted_at IS NULL)) AND cc.deadline_at>now()
))::boolean;

-- name: MemoryRevisionEligible :one
-- Called after GetMemoryRunForUpdate locks the current run and applicable parents.
-- Current-claim unresolved receipt proof; this does not attest the model's phase.
SELECT (EXISTS (
    SELECT 1 FROM runs WHERE runs.id = @id AND runs.status = 'awaiting_approval'
      AND EXISTS (
        SELECT 1 FROM run_user_inputs i
        WHERE i.run_id = runs.id AND i.kind = 'revise_plan'
          AND i.consumed_at IS NOT NULL
          AND i.consumed_claim_generation = runs.claim_generation
          AND i.consumed_worker_id = runs.worker_id
          AND i.applied_at IS NULL AND i.disposition IS NULL
          AND ((i.gate_binding = 'bound' AND i.gate_revision > 0
                AND i.gate_revision = runs.gate_revision)
            OR (i.gate_binding = 'unbound' AND i.gate_revision IS NULL)
            OR (i.gate_binding IS NULL AND i.gate_revision IS NULL))
    )
))::boolean;

-- name: ParkWorkerMemoryPressure :one
-- The caller holds the worker, parent and run locks. Custody and drain evidence survive.
UPDATE runs SET
    -- Match SetRunRunning's approval-wait credit before replacing status_since.
    -- Owner resume banks only the subsequent memory hold; exact replay cannot bank twice.
    budget_paused_seconds = budget_paused_seconds
        + CASE WHEN status = 'awaiting_approval'
               THEN GREATEST(0, EXTRACT(EPOCH FROM (now() - status_since))::int)
               ELSE 0 END,
    session_id=COALESCE(sqlc.narg('session_id'), session_id),
    planning_wall_session_proof_generation = CASE
        WHEN sqlc.narg('session_id')::text IS NOT NULL
         AND sqlc.arg('claim_generation')::bigint = runs.claim_generation
         AND sqlc.arg('claim_generation')::bigint > runs.planning_wall_generation
        THEN sqlc.arg('claim_generation')::bigint ELSE runs.planning_wall_session_proof_generation END,
    planning_wall_session_proof_id = CASE
        WHEN sqlc.narg('session_id')::text IS NOT NULL
         AND sqlc.arg('claim_generation')::bigint = runs.claim_generation
         AND sqlc.arg('claim_generation')::bigint > runs.planning_wall_generation
        THEN sqlc.narg('session_id')::text ELSE runs.planning_wall_session_proof_id END,
    status='recovery_wait', status_since=now(),
    recovery_wait_cause='worker_memory_pressure', recovery_retry_not_before=NULL,
    claim_released_at=now(), released_worker_id=worker_id,
    released_worker_nonce= @register_nonce,
    codex_cap_hash=NULL, codex_claim_epoch=codex_claim_epoch+1,
    health='ok', health_reason=NULL, health_since=NULL, updated_at=now()
WHERE NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.run_id = runs.id AND frt.state IN ('pending', 'claimed'))
  AND runs.id= @id AND runs.worker_id= @worker_id AND runs.claim_generation= @claim_generation
    AND runs.memory_episode= @memory_episode AND runs.claim_released_at IS NULL
    AND runs.pause_requested_at IS NULL AND runs.credential_switch_requested_at IS NULL
    AND (runs.status IN ('claimed','running') OR (runs.status = 'awaiting_approval' AND EXISTS (
        SELECT 1 FROM run_user_inputs i
        WHERE i.run_id = runs.id AND i.kind = 'revise_plan'
          AND i.consumed_at IS NOT NULL
          AND i.consumed_claim_generation = runs.claim_generation
          AND i.consumed_worker_id = runs.worker_id
          AND i.applied_at IS NULL AND i.disposition IS NULL
          AND ((i.gate_binding = 'bound' AND i.gate_revision > 0
                AND i.gate_revision = runs.gate_revision)
            OR (i.gate_binding = 'unbound' AND i.gate_revision IS NULL)
            OR (i.gate_binding IS NULL AND i.gate_revision IS NULL))
    )))
RETURNING *;

-- name: ResumeMemoryEpisode :one
-- Explicit owner release of an exhaustion hold is the only episode-renewal writer.
-- Keep the wall budget, custody and released incarnation; bank the hold only after execution started.
WITH candidates AS MATERIALIZED (
    SELECT runs.id, runs.kind FROM runs
    WHERE runs.id = @id AND runs.user_id = @user_id
  AND runs.status = 'recovery_wait' AND runs.recovery_wait_cause = 'worker_memory_pressure'
  AND (runs.kind IN ('chat', 'judge') OR runs.interactive OR runs.started_at IS NULL
       OR (COALESCE(runs.budget_wall_seconds, @global_timeout_seconds::int) + runs.budget_extension_seconds + runs.budget_finalize_seconds)
          - (GREATEST(0, EXTRACT(EPOCH FROM (runs.status_since - runs.started_at))::int) - runs.budget_paused_seconds) > 0)
), parent_mapping AS MATERIALIZED (
    SELECT candidates.id AS run_id, parent.id AS parent_id
    FROM candidates
    LEFT JOIN cross_checks cc ON candidates.kind = 'cross_check'
        AND cc.checker_run_id = candidates.id
    LEFT JOIN runs parent ON parent.id = CASE WHEN candidates.kind = 'cross_check'
        THEN cc.lead_run_id ELSE candidates.id END
        AND parent.kind <> 'cross_check'
), locked_parents AS MATERIALIZED (
    SELECT lead.* FROM runs lead
    WHERE lead.id IN (SELECT parent_id FROM parent_mapping)
      AND lead.kind <> 'cross_check'
    ORDER BY lead.id
    FOR UPDATE OF lead
), parent_lock_set AS MATERIALIZED (
    -- Consume every selected parent lock before taking a checker lock.
    SELECT array_agg(id) AS ids FROM locked_parents
), locked_checks AS MATERIALIZED (
    SELECT cc.* FROM cross_checks cc
    JOIN locked_parents lead ON lead.id = cc.lead_run_id
    CROSS JOIN parent_lock_set locks
    WHERE cc.checker_run_id IN (SELECT id FROM candidates WHERE kind = 'cross_check')
      AND cc.lead_run_id = ANY(locks.ids)
      AND ((cc.stage = 'plan' AND cc.round = (SELECT max(latest.round) FROM cross_checks latest WHERE latest.lead_run_id = cc.lead_run_id AND latest.stage = cc.stage) AND (cc.round = 1 OR (cc.automatic_rounds_enabled AND cc.round <= cc.automatic_revision_limit + 1)) AND cc.verdict = 'pending') OR (cc.stage = 'code' AND cc.outcome = 'pending' AND cc.interrupted_at IS NULL))
      AND cc.deadline_at > now()
      AND (lead.status IN ('claimed', 'running') OR (cc.stage = 'code' AND lead.status = 'awaiting_followup' AND lead.kind = 'task' AND lead.interactive))
      AND lead.claim_released_at IS NULL
      AND lead.claim_generation = cc.lead_claim_generation
    ORDER BY cc.lead_run_id
    FOR UPDATE OF cc
), checker_lock_set AS MATERIALIZED (
    SELECT array_agg(checker_run_id) AS ids FROM locked_checks
), eligible_candidates AS MATERIALIZED (
    SELECT DISTINCT mapping.run_id
    FROM parent_mapping mapping CROSS JOIN parent_lock_set locks
    WHERE (mapping.parent_id IS NULL OR mapping.parent_id = ANY(locks.ids))
)
UPDATE runs SET
    status                = 'queued',
    status_since          = now(),
    budget_paused_seconds = runs.budget_paused_seconds
        + CASE WHEN runs.started_at IS NOT NULL
               THEN GREATEST(0, EXTRACT(EPOCH FROM (now() - runs.status_since))::int)
               ELSE 0 END,
    -- Drop obsolete affinity while preserving the incarnation captured by the park.
    worker_id = CASE WHEN runs.claim_released_at IS NOT NULL THEN NULL ELSE runs.worker_id END,
    hold_reason = NULL,
    hold_captured_head = NULL,
    memory_episode = runs.memory_episode + 1,
    memory_intervention_count = 0, memory_policy = NULL,
    recovery_wait_cause = NULL, recovery_retry_not_before = NULL,
    codex_cap_hash = NULL, codex_claim_epoch = runs.codex_claim_epoch + 1,
    health = 'ok', health_reason = NULL, health_since = NULL,
    updated_at            = now()
WHERE runs.id = @id AND runs.user_id = @user_id
  AND runs.status = 'recovery_wait' AND runs.recovery_wait_cause = 'worker_memory_pressure'
  -- Honor the wall sweep's chat/judge/interactive exemptions; timed runs still need remaining budget.
  -- Extending does not itself release this hold; checker parent/deadline guards below still apply.
  AND (runs.kind IN ('chat', 'judge') OR runs.interactive OR runs.started_at IS NULL
       OR (COALESCE(runs.budget_wall_seconds, @global_timeout_seconds::int) + runs.budget_extension_seconds + runs.budget_finalize_seconds)
          - (GREATEST(0, EXTRACT(EPOCH FROM (runs.status_since - runs.started_at))::int) - runs.budget_paused_seconds) > 0)
  AND runs.id IN (SELECT run_id FROM eligible_candidates)
  AND (runs.kind <> 'cross_check' OR EXISTS (
      SELECT 1 FROM locked_checks cc
      JOIN locked_parents lead ON lead.id = cc.lead_run_id
      CROSS JOIN checker_lock_set checks
      WHERE cc.checker_run_id = runs.id AND runs.id = ANY(checks.ids)
        AND cc.lead_run_id = runs.target_run_id AND lead.user_id = runs.user_id
  ))
RETURNING runs.id, runs.user_id, runs.status;

-- name: InsertMemoryParkRelease :one
-- Issue #3639: written in the park transaction, right after ParkWorkerMemoryPressure, from the
-- just-parked row. DO NOTHING keeps an existing row for the same (run, generation) untouched;
-- zero rows is an invariant failure the caller rolls back.
INSERT INTO memory_park_releases
(run_id, claim_generation, memory_episode, worker_id, register_nonce, released_at)
SELECT id, claim_generation, memory_episode, released_worker_id, released_worker_nonce, claim_released_at
FROM runs
WHERE id = @id AND released_worker_id IS NOT NULL AND released_worker_nonce IS NOT NULL
  AND claim_released_at IS NOT NULL AND claim_generation > 0
ON CONFLICT DO NOTHING
RETURNING run_id;

-- name: GetMemoryParkReleaseForUpdate :one
-- Never selects the settlement bytes (up to 512 KiB): replay compares settlement_sha256.
SELECT run_id, claim_generation, memory_episode, worker_id, register_nonce, released_at,
    settlement_sha256, settled_at, lifted_at
FROM memory_park_releases WHERE run_id = @run_id AND claim_generation = @claim_generation
FOR UPDATE;

-- name: SettleMemoryParkRelease :execrows
-- Write-once: a stored receipt is never replaced.
UPDATE memory_park_releases SET settlement = @settlement, settlement_sha256 = @settlement_sha256,
    settled_at = now()
WHERE run_id = @run_id AND claim_generation = @claim_generation AND settlement IS NULL;

-- name: LiftSettledMemoryPark :execrows
-- Issue #3639: after ResumeMemoryEpisode (same transaction) lifts the D19 released-pair exclusion
-- for exactly that park, and only when its settlement receipt is stored. Zero rows is not an error.
WITH lifted AS (
    UPDATE memory_park_releases rel SET lifted_at = now()
    FROM runs r
    WHERE r.id = @id AND r.user_id = @user_id AND r.status = 'queued' AND r.recovery_wait_cause IS NULL
      AND rel.run_id = r.id AND rel.claim_generation = r.claim_generation
      AND rel.memory_episode = r.memory_episode - 1
      AND rel.worker_id = r.released_worker_id AND rel.register_nonce = r.released_worker_nonce
      AND rel.released_at = r.claim_released_at
      AND rel.settlement IS NOT NULL AND rel.lifted_at IS NULL
    RETURNING rel.run_id
)
UPDATE runs SET released_worker_id = NULL, released_worker_nonce = NULL
WHERE id IN (SELECT run_id FROM lifted);

-- name: GetLatestMemoryParkRelease :one
-- The newest release row of a run (highest claim generation), for the claim reference. Never
-- selects the settlement bytes: the reference needs only settlement_sha256.
SELECT run_id, claim_generation, memory_episode, worker_id, register_nonce, settlement_sha256,
    lifted_at, superseded_at
FROM memory_park_releases WHERE run_id = @run_id
ORDER BY claim_generation DESC LIMIT 1
FOR UPDATE;

-- name: SupersedeMemoryParkRelease :execrows
UPDATE memory_park_releases SET superseded_at = now()
WHERE run_id = @run_id AND claim_generation = @claim_generation
  AND lifted_at IS NOT NULL AND superseded_at IS NULL;
