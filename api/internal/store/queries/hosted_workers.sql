-- Hosted workers (PRD #58) --------------------------------------------------
-- The controller-facing half of the protocol. Every query here is instance-wide
-- (the controller is not a user and reconciles the whole cluster), which is why
-- they live apart from runtime.sql's user-scoped worker queries.

-- name: ListHostedWorkersForController :many
-- Desired state for the controller's poll: every hosted worker, plus its pending
-- sealed join token when one is still awaiting delivery (LEFT JOIN — a worker whose
-- pod has already proved it holds its token, or whose token expired unread, returns
-- NULL here and is simply reconciled without one).
--
-- Deliberately carries NO user-controlled text (Decision 7): workers.name is
-- arbitrary 200-byte user input, and the controller renders k8s object names from
-- what this hands it. Object naming derives from the uuid (uzi-hw-<id>), so the
-- name is not selected here at all, rather than selected and trusted not to be used.
--
-- Read one overflow sentinel beyond the complete-fleet ceiling. Poll refuses the
-- entire snapshot when it exceeds 512; a truncated set would permit orphan teardown.
SELECT w.id,
       w.user_id, w.capabilities, w.protocol_capabilities, w.version,
       w.status, w.last_heartbeat_at, w.hibernation_state, w.hibernation_op_id, w.hibernation_scaling_down_at,
       -- Hibernation cache prune attempt (PRD #4206): the controller projects state 'cleaning' while
       -- the phase is requested/started/unknown, and needs the stop-proof coordinates when unknown.
       w.cleanup_phase, w.cleanup_op_id, w.cleanup_pod_uid, w.cleanup_reconcile_seq,
       w.snapshot_register_nonce, w.registered_pod_uid, w.roll_heartbeat_at, w.draining_reason,
       -- Checker eligibility by slot family, matching fn_cross_check_child_eligible:
       -- ordinary_coverage is the legacy run-slot fallback, NOT ordinary-job support.
       -- checker_coverage is dedicated checker-slot coverage. Zero disables both;
       -- NULL with a lane marker and positive slots without one cover neither.
       ('cross_check_v1' = ANY(w.protocol_capabilities)
         AND w.max_cross_check_slots IS NULL
         AND NOT ('cross_check_lane_v1' = ANY(w.protocol_capabilities)))::boolean AS ordinary_coverage,
       COALESCE('cross_check_v1' = ANY(w.protocol_capabilities)
         AND w.max_cross_check_slots > 0
         AND 'cross_check_lane_v1' = ANY(w.protocol_capabilities), false)::boolean AS checker_coverage,
       w.template_declared,
       w.hosted_size,
       w.hosted_generation,
       w.docker_enabled,
       -- busy (PRD #422 M3, Decision 5): does this worker hold any non-terminal run? This
       -- reuses the EXACT active-run predicate the DeleteWorker guard uses
       -- (CountWorkerNonTerminalRuns), queued, paused and all waits/gates included. API
       -- assignments, not worker reported_runs, feed indefinite busy drift deferral and cordon
       -- decisions (#3103); custody is an independent fence even with zero blockers.
       (SELECT count(*) FROM runs r
          WHERE r.worker_id = w.id
            AND r.status NOT IN ('completed', 'failed', 'cancelled')) > 0 AS busy,
       -- draining_since (PRD #422 M3/M5): the raw nullable cordon timestamp — WHEN this
       -- worker was cordoned, or NULL if it is not draining (draining == draining_since != nil).
       -- M5 selects the timestamp itself rather than an `IS NOT NULL` boolean because the
       -- controller uses elapsed time only for independent NONDRIFTED maintenance (#3103);
       -- the timestamp also supports drain diagnostics and idempotent cordons.
       -- Busy drift and associated recycle wait indefinitely for idle, even on a plain drain.
       w.draining_since,
       w.manual_cordoned_at,
       (NOT fn_worker_accepts_new_intake(w))::boolean AS effective_cordoned,
       -- disk_pressure (PRD #837 M4): the ONE lifecycle reader of the display-only disk
       -- telemetry, allow-listed exactly like ReapEphemeralWorkers is for the uptime anchor. It
       -- is a DEBOUNCED, FRESHNESS-GATED derivation, never the raw sample:
       --   * streak >= @disk_pressure_min_streak (2): HeartbeatWorker only increments the
       --     streak on a fresh tick whose sample is over threshold and resets it otherwise,
       --     so >=2 means "the last two consecutive heartbeats both saw pressure" — a single
       --     spike or a transient statfs blip never fires the controller's roll/teardown.
       --   * last_heartbeat_at fresh (IS NOT NULL AND >= @heartbeat_cutoff): a worker that
       --     went silent must not keep asserting pressure off a frozen streak. The cutoff is
       --     the same now()-WORKER_HEARTBEAT_STALE the claim path uses.
       -- Purely "under pressure": ephemeral is selected SEPARATELY below and NOT baked in
       -- here — the controller composes the two. This stays lifecycle-only; a hostile worker
       -- drives its own streak, so this value never reaches claim/scheduling.
       -- COALESCE(...,false)::boolean pins this to a NON-NULL Go bool. The last_heartbeat_at
       -- comparison makes sqlc infer a nullable expression (and COALESCE alone types as
       -- interface{}), but the `IS NOT NULL` conjunct means the value is FALSE — never NULL —
       -- for a never-heartbeated worker, so the COALESCE is a typing aid the runtime never
       -- exercises. The explicit ::boolean is what makes sqlc emit `bool`, so
       -- DesiredWorker.DiskPressure stays a plain bool like Busy.
       COALESCE(w.stats_disk_pressure_streak >= @disk_pressure_min_streak::int
        AND w.last_heartbeat_at IS NOT NULL
        AND w.last_heartbeat_at >= @heartbeat_cutoff, false)::boolean AS disk_pressure,
       ARRAY_REMOVE(ARRAY[
         CASE WHEN w.stats_disk_pressure_streak >= 2 AND w.nix_pressure AND w.last_heartbeat_at >= @heartbeat_cutoff THEN 'nix'::text END,
         CASE WHEN w.stats_disk_pressure_streak >= 2 AND w.data_pressure AND w.last_heartbeat_at >= @heartbeat_cutoff THEN 'data'::text END,
         CASE WHEN w.dind_pressure_streak >= 2 AND w.dind_meter_at >= now() - interval '45 seconds' THEN 'dind'::text END
       ], NULL)::text[] AS disk_pressure_volumes,
       w.maintenance_id, w.maintenance_nonce, w.maintenance_phase,
       w.maintenance_deployment_uid, w.maintenance_pvc_uid, w.maintenance_register_nonce,
       w.maintenance_fenced, w.maintenance_ready_ack,
       w.ephemeral,
       -- isolated_lane (PRD #1906 M5): the server-set lane marker, mapped to DesiredWorker.Isolated
       -- so the controller renders the worker into the isolated lane's namespace.
       w.isolated_lane,
       -- custody_held (PRD #1296 M4, D3/D9): does this worker hold any OPEN custody hold?
       -- A distinct desired-worker signal, independent of busy/draining_since — a held
       -- worker is NOT free, and both ordinary controller teardown and the data-PVC recycle
       -- paths must honor it (M4b consumes this to keep a custody-held PVC alive). EXISTS is
       -- cast to a NON-NULL Go bool (an uncast EXISTS types as interface{}), mirroring the
       -- disk_pressure column's ::boolean above, so DesiredWorker.CustodyHeld stays a plain
       -- bool like Busy.
       (EXISTS (
           SELECT 1 FROM recovery_custody_holds h
           WHERE h.live_worker_id = w.id AND h.state = 'open'
       ))::boolean AS custody_held,
       -- inventory_status (PRD #4208 M1): the status of the inventory row for the worker's CURRENT
       -- hibernation op, NULL when there is none (an awake worker, or an op with no observation yet).
       -- Only the status leaves the table here; never the entries.
       i.status AS inventory_status,
       t.token_ciphertext,
       -- The size's resolved integers (PRD #4213), NULL when workers.hosted_size names no row.
       -- ws.name is the presence marker the caller keys on, not any single integer column.
       ws.name AS size_row_name,
       ws.cpu_request_millicores AS size_cpu_request_millicores,
       ws.cpu_limit_millicores AS size_cpu_limit_millicores,
       ws.memory_request_mib AS size_memory_request_mib,
       ws.memory_limit_mib AS size_memory_limit_mib,
       ws.data_gib AS size_data_gib,
       ws.dind_data_gib AS size_dind_data_gib
FROM workers w
LEFT JOIN hosted_worker_tokens t ON t.worker_id = w.id
LEFT JOIN worker_hibernation_inventories i ON i.worker_id = w.id AND i.op_id = w.hibernation_op_id
LEFT JOIN worker_sizes ws ON ws.name = w.hosted_size
WHERE w.kind = 'hosted'
ORDER BY w.created_at ASC, w.id ASC
LIMIT 513;

-- name: CountHostedWorkersForUser :one
-- The user's PERSISTENT hosted-worker count, for the standing quota gate (PRD #58
-- Decision 8). HOSTED rows only: the quota bounds what the CLUSTER runs, and an
-- external worker the user runs by hand on their own laptop costs us nothing.
--
-- `AND NOT ephemeral` (PRD #529 M2): ephemeral auto-provisioned workers are capped
-- SEPARATELY (CountEphemeralHostedWorkersForUser, under UZI_EPHEMERAL_MAX_PER_USER),
-- so a run-bound throwaway worker must not consume the user's standing persistent
-- quota — otherwise a burst of ephemeral provisions would block the persistent
-- provisions this quota exists to bound.
--
-- THIS IS A SNAPSHOT READ, AND IT IS MEANINGFUL ONLY UNDER THE LOCK ITS CALLER
-- HOLDS. On its own it is a TOCTOU: READ COMMITTED takes no predicate locks, so two
-- concurrent provisions both read N-1, both conclude they are under quota, and both
-- insert — the user lands at quota+1. No rewrite of this statement fixes that. A
-- guarded `INSERT … WHERE (SELECT count(*) …) < quota` has exactly the same hole
-- (each subselect evaluates against its own snapshot) while LOOKING self-sufficient,
-- which is why it was tried and dropped; FOR UPDATE cannot help either, since it
-- locks rows that exist and the rows that would break the invariant do not exist
-- yet.
--
-- What makes it correct is that its only caller — provisionHostedWorker in
-- handler/hosted_workers.go — holds
-- pg_advisory_xact_lock(HostedProvisionLockClass, objid(user_id)) for the whole
-- transaction, so a second provision's count runs only after the first commits and
-- therefore sees its row. Measured, not assumed: with that lock removed, 8
-- concurrent provisions all pass a quota of 2
-- (TestProvisionHostedWorkerQuotaRaceLiveDB).
--
-- ListAppSettingsForUpdate above closes its own TOCTOU the analogous way. It can use
-- a row lock because it validates the rows it locks; this one cannot, for the reason
-- named above, which is exactly why the mechanism here is an advisory lock.
--
-- Uses idx_workers_user (00020_workers_runs.sql): an index scan filtering kind, not
-- a scan of the hosted fleet.
SELECT count(*) FROM workers WHERE user_id = @user_id AND kind = 'hosted' AND NOT ephemeral;

-- name: CountEphemeralHostedWorkersForUser :one
-- The user's CONCURRENT ephemeral hosted-worker count, for the ephemeral cap gate
-- (PRD #529 M2, UZI_EPHEMERAL_MAX_PER_USER). It is the ephemeral analogue of
-- CountHostedWorkersForUser: a separate cap so ephemeral provisions never draw down
-- the standing persistent quota and vice versa.
--
-- THIS IS A SNAPSHOT READ, AND IT IS MEANINGFUL ONLY UNDER THE LOCK ITS CALLER
-- HOLDS — exactly like CountHostedWorkersForUser. On its own it is a TOCTOU under
-- READ COMMITTED: two concurrent provisions both read N-1 and both insert. What
-- makes it correct is that its only caller — the ephemeral provisioner's tx — holds
-- pg_advisory_xact_lock(HostedProvisionLockClass, objid(user_id)) for the whole
-- transaction (the SAME lock class + key the persistent provisionHostedWorker takes),
-- so ephemeral and persistent provisions for one user serialize and this count runs
-- only after a prior provision in the same lock class commits.
SELECT count(*) FROM workers WHERE user_id = @user_id AND kind = 'hosted' AND ephemeral;

-- name: CreateEphemeralHostedWorker :one
-- Insert a run-bound EPHEMERAL hosted worker (PRD #529 M2). It is CreateHostedWorker
-- with ephemeral = true and ephemeral_run_id set, sharing the same deliberately
-- UNGUARDED shape — the cap decision belongs to the caller, which makes it under the
-- advisory lock using CountEphemeralHostedWorkersForUser above, so the whole safety
-- property reads top-to-bottom in one Go function (mirrors provisionHostedWorker).
--
-- The partial UNIQUE index uq_workers_ephemeral_run (00155) makes this INSERT the
-- one-per-run guard: a second provision for the same run raises 23505, which the
-- caller treats as "already provisioned" rather than an error — the per-run race is
-- closed at the schema level, independent of api replica count.
--
-- Same NOT-NULL hosted metadata as CreateHostedWorker (ck_workers_hosted_metadata
-- requires template_declared/hosted_size NOT NULL on a hosted row, docker_enabled an
-- explicit true/false). ephemeral_run_id is cast to a non-null uuid so the param is a
-- plain uuid.UUID: the provisioner always has a concrete run to bind to.
--
-- anthropic_bind_mode is now caller-supplied (issue #804): the provisioner passes `auto`
-- when the owner has ≥1 auto_eligible anthropic_token (a non-empty auto-select pool) and
-- `default` otherwise, so an auto worker never parks a run in pool_wait on an empty pool.
--
-- isolated_lane (PRD #1906 M5) is the provisioner's own decision (the bound run is
-- profile-bound), never a worker input: this INSERT is the only writer of the column.
INSERT INTO workers (user_id, name, token_hash, template_declared, kind, hosted_size, docker_enabled, ephemeral, ephemeral_run_id, anthropic_bind_mode, isolated_lane)
VALUES (@user_id, @name, @token_hash, @template_declared, 'hosted', @hosted_size, @docker_enabled, true, @ephemeral_run_id::uuid, @anthropic_bind_mode, @isolated_lane::boolean)
RETURNING *;

-- name: DeleteEphemeralWorkerForRun :execrows
-- Teardown primitive (PRD #529 M4): drop the ephemeral worker bound to a now-terminal
-- run, but ONLY when that worker holds no non-terminal run — the SAME busy definition as
-- CountWorkerNonTerminalRuns and the ListHostedWorkersForController `busy` column
-- (status NOT IN completed/failed/cancelled). The controller reaps the pod on its next
-- poll (a hosted row's absence => teardown). Idempotent: matches nothing when there is no
-- bound ephemeral worker or it is still busy, so a double call or a non-ephemeral run is a
-- harmless no-op. hosted_worker_tokens.worker_id is ON DELETE CASCADE, so the token row
-- goes with it. The FK runs.worker_id is ON DELETE SET NULL, so the terminal run keeps
-- its record (worker_id nulled) — never blocked, never orphaning a non-terminal run
-- (the guard forbids that).
--
-- @run_id is cast to a non-null uuid (like CreateEphemeralHostedWorker's
-- @ephemeral_run_id::uuid) so the generated param is a plain uuid.UUID: the caller always
-- has a concrete run to tear down. A NULL ephemeral_run_id never equals it, so an
-- ephemeral worker whose bound run was already reaped (FK SET NULL) is left alone.
DELETE FROM workers w
WHERE w.ephemeral
  AND w.ephemeral_run_id = @run_id::uuid
  AND NOT EXISTS (
      SELECT 1 FROM runs r
      WHERE r.worker_id = w.id
        AND r.status NOT IN ('completed', 'failed', 'cancelled')
  )
  -- PRD #1296 M4 (D3): SKIP a worker still holding an OPEN custody hold, so teardown
  -- gracefully leaves the last local source in place instead of erroring on the hold's
  -- ON DELETE RESTRICT live_worker_id FK. Belt-and-braces: the FK still fail-closes if a
  -- caller ever bypasses this query, but the predicate makes the common path a clean
  -- no-op that the custody-release reconciler unblocks once release is warranted (a
  -- completed run, a ready capture, or an explicit discard nulls the live FK).
  AND NOT EXISTS (
      SELECT 1 FROM recovery_custody_holds h
      WHERE h.live_worker_id = w.id AND h.state = 'open'
  )
  -- PRD #2006: SKIP a worker whose ephemeral LEASE is live (it finished this run and stays warm
  -- for a same-branch follow-up). Evaluated at clock_timestamp(), not the transaction-start now(),
  -- so a delete that waited on a lock never skips through a lease that expired meanwhile. A NULL
  -- or zero @ephemeral_lease, or a worker with no lease, reads false: today's behaviour exactly.
  AND NOT COALESCE(w.lease_since + @ephemeral_lease::interval > clock_timestamp()
                   AND w.draining_since IS NULL, false);

-- name: LockReapableEphemeralWorkers :many
-- Orphan/failure GC backstop (PRD #529 M5, Decision 6). DELETE every ephemeral worker
-- that can no longer make progress. Busy-guarded so a worker holding ANY non-terminal
-- run is never reaped mid-flight (defense-in-depth; M3's claim restriction means only the
-- bound run ever points at it). The controller reaps the pod on its next poll (a hosted
-- row's absence => teardown); the token row goes via ON DELETE CASCADE.
--   (a) no live bound run: NOT EXISTS a non-terminal run at ephemeral_run_id — covers a
--       terminal owning run (the backstop for every terminal writer M4's SetState hook
--       misses), an absent run, and an unlinked ephemeral_run_id (FK SET NULL).
--   (b) never booted past the provision deadline: online_since NULL and created_at old.
--   (c) idle-stolen: online past the deadline and the bound run is claimed by a SIBLING
--       (worker_id set and != this worker), so this worker will never get work.
--   (d) lane mismatch (PRD #1906 M5): the worker's isolated_lane differs from whether its bound
--       run is profile-bound, so ClaimRun's isolated-lane clause bars it from the run forever
--       (and it holds the run's one uq_workers_ephemeral_run slot, which would starve the right
--       trigger). No deadline: it can never make progress, so it goes on the next tick.
--   (e) lane worker without the lane protocol (PRD #1906 M5): an isolated_lane worker that is
--       online (online_since set) but does not advertise 'isolated_fetch_v1' (an old image, or a
--       fetcher env it could not load). ClaimRun's lane clause requires that capability, so it
--       can never claim its bound run, yet it holds the run's uq_workers_ephemeral_run slot and
--       one per-user slot. No deadline, like (d); the busy and custody guards above still apply.
--       online_since stands in for "has registered" ONLY because the agent registers before it
--       heartbeats: RegisterWorker writes protocol_capabilities in the same UPDATE that stamps
--       online_since, but HeartbeatWorker also stamps online_since and never writes the
--       capabilities, so a worker that heartbeated first would be reaped here with the column
--       still at its '{}' default. agent/src/worker.ts awaits registerWithRetry before it starts
--       heartbeatLoop; keep that order, or key this arm on a column only register writes. (The
--       register nonce, snapshot_register_nonce, is not one: an older image sends none, and
--       that is the image this arm exists to reap.)
--   (g) PRD #4320 / #4505: a worker that is online (online_since set) but does not advertise
--       its bound run's engine-specific provider capability while that run is provider-bound (model_provider_key_mode set) and
--       still non-terminal. An old image cannot pass ClaimRun's non-bypassable provider clause, so it
--       can never claim that run, yet it holds the run's uq_workers_ephemeral_run slot and one
--       owner-cap slot. No deadline, like (d) and (e); the busy and custody guards above still apply.
--       The same register-before-heartbeat online_since caveat as (e) applies. Reaping frees the
--       slot so the provider run is demand again (ListUnplaceableQueuedRunsForEphemeral) and a fresh
--       worker is provisioned. Re-provision churn is limited in concurrency (the per-user
--       ephemeral cap) and in rate (the provision and reap ticks), but the total number of
--       cycles is NOT bounded while an image without the required provider capability is provisioned; that is
--       accepted, as for arm (e), until the worker image pin advertises it (ADR-4320, 2026-11-19).
--   (h) registered Codex provider workers missing runtime v3, only while their bound run
--       is queued and never admitted (claim_generation = 0). Previously claimed runs retain
--       their uniqueness slot for this incompatibility; native runs are excluded.
--       The register-before-heartbeat caveat in (e) applies here too. Existing cap and
--       tick limits bound concurrency and rate, but total reprovision cycles remain
--       unbounded while the provisioned image lacks v3. Busy and custody guards apply.
--   (i) A registered worker missing eval_trial_v1 cannot serve its queued, never
--       claimed eval trial. Reap it to free the bound-worker slot for a replacement.
--       Issue #4900: the same holds for a registered worker missing eval_trial_reclaim_v1 whose
--       queued eval trial is organization-funded (operator_key) and either never claimed or
--       an undelivered release (generation >= 1, claim not released, never started).
--       PRD #5028 M3 applies the same reap rule to a Codex organization-funded trial whose
--       worker lacks the Codex provider and operator eval capability set.
--       The busy guard makes the generation >= 1 sub-arm unreachable for the releasing worker (its
--       released run keeps it bound and busy), so the wall sweep owns that case; the arm stays.
--       The busy and custody guards still apply, and unregistered workers keep
--       their normal provision deadline.
--   (f) PRD #2006: arm (a) is spared while the worker's ephemeral lease is live at
--       clock_timestamp(); the lease ending (expiry, drain, re-register) makes (a) true again.
--
-- The reap is TWO statements in ONE transaction (store.ReapEphemeralWorkers): THIS one locks the
-- selected rows FOR UPDATE SKIP LOCKED, then DeleteLockedEphemeralWorkers deletes them by id
-- re-checking the SAME predicate on a fresh snapshot taken after the locks are held. A single
-- DELETE is not enough: Postgres re-evaluates only the row's own columns after a lock wait, never
-- the NOT EXISTS subqueries over runs, so a worker a concurrent claim or terminal report just
-- changed could be deleted on a stale view. KEEP THE TWO PREDICATES BYTE-IDENTICAL.
SELECT w.id FROM workers w
WHERE w.ephemeral
  AND NOT EXISTS (
      SELECT 1 FROM runs br
      WHERE br.worker_id = w.id
        AND br.status NOT IN ('completed', 'failed', 'cancelled')
  )
  -- PRD #1296 M4 (D3): the SAME custody skip as DeleteEphemeralWorkerForRun above — the
  -- reaper must never drop the last local source of a custody-held worker. The hold's
  -- live_worker_id FK is ON DELETE RESTRICT (a bypass fail-closes), and this predicate
  -- turns that into a graceful skip: the custody-release reconciler releases the hold once
  -- release is warranted, after which the next reap tick finds no open hold and proceeds.
  AND NOT EXISTS (
      SELECT 1 FROM recovery_custody_holds h
      WHERE h.live_worker_id = w.id AND h.state = 'open'
  )
  AND (
      (NOT EXISTS (
          SELECT 1 FROM runs r
          WHERE r.id = w.ephemeral_run_id
            AND r.status NOT IN ('completed', 'failed', 'cancelled')
      )
       -- PRD #2006: ...unless the worker holds a LIVE ephemeral lease (it finished that run and
       -- stays warm for a same-branch follow-up). Evaluated at clock_timestamp(), so a statement
       -- that waited on a lock never reaps through, or spares, a lease on a stale instant. A NULL
       -- or zero @ephemeral_lease, or no lease, reads false: today's selection exactly. The lease
       -- spares only a worker still LINKED to its served run (ephemeral_run_id IS NOT NULL): a
       -- worker whose run row was deleted (FK SET NULL) can never be re-bound by a claim, so it
       -- is an orphan and reaps on the next tick even with a live lease.
       AND NOT COALESCE(w.ephemeral_run_id IS NOT NULL
                        AND w.lease_since + @ephemeral_lease::interval > clock_timestamp()
                        AND w.draining_since IS NULL, false))
      OR (w.online_since IS NULL AND w.created_at < @deadline_cutoff)
      OR (w.online_since IS NOT NULL AND w.online_since < @deadline_cutoff
          AND EXISTS (
              SELECT 1 FROM runs r
              WHERE r.id = w.ephemeral_run_id
                AND r.worker_id IS NOT NULL AND r.worker_id <> w.id
          ))
      OR EXISTS (
          SELECT 1 FROM runs r
          WHERE r.id = w.ephemeral_run_id
            AND (r.egress_profile_id IS NOT NULL) <> w.isolated_lane
      )
      OR (w.isolated_lane AND w.online_since IS NOT NULL
          AND NOT ('isolated_fetch_v1' = ANY(w.protocol_capabilities)))
      OR (w.online_since IS NOT NULL
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.model_provider_key_mode IS NOT NULL
                      AND (NOT (
                          (r.harness = 'claude' AND 'claude_provider_v1' = ANY(w.protocol_capabilities) AND (r.kind <> 'judge' OR 'claude_provider_judge_v1' = ANY(w.protocol_capabilities)) AND (r.kind <> 'cross_check' OR 'claude_provider_checker_v1' = ANY(w.protocol_capabilities)))
                          OR (r.harness = 'codex' AND 'codex_provider_v1' = ANY(w.protocol_capabilities)
                              AND 'codex_harness_v1' = ANY(w.protocol_capabilities)
                              AND 'codex_runtime_v2' = ANY(w.protocol_capabilities)
                              AND (r.kind <> 'judge' OR 'codex_provider_judge_v1' = ANY(w.protocol_capabilities)) AND (r.kind <> 'cross_check' OR 'codex_provider_checker_v1' = ANY(w.protocol_capabilities))
                              AND (r.model_provider_key_mode IS DISTINCT FROM 'operator_key' OR 'codex_provider_operator_v1' = ANY(w.protocol_capabilities))))
                          -- Issue #5115 D5: or the worker lacks provider_model_effort_v1 while the run's pinned revision
                          -- carries a per-model effort key, so a reaper never keeps a worker the run can never use. A
                          -- churn guard: provider_model_effort_v1 is advertised unconditionally, so only a worker
                          -- image older than the capability trips this. Identical in both reap copies.
                          OR (r.model_provider_id IS NOT NULL AND fn_provider_effort_protocol_admits(w.protocol_capabilities, r.model_provider_id, r.model_provider_revision) IS NOT TRUE))
                      AND r.status NOT IN ('completed', 'failed', 'cancelled')))
      OR (w.last_heartbeat_at IS NOT NULL
          AND NOT ('eval_trial_v1' = ANY(w.protocol_capabilities))
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.kind = 'eval_trial'
                      AND r.status = 'queued'
                      AND r.claim_generation = 0))
      OR (w.last_heartbeat_at IS NOT NULL
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.kind = 'eval_trial'
                      AND r.model_provider_key_mode = 'operator_key'
                      AND (NOT ('eval_trial_reclaim_v1' = ANY(w.protocol_capabilities))
                           OR NOT fn_codex_operator_eval_protocol_admits(w.protocol_capabilities, r.harness, r.model_provider_key_mode))
                      AND r.status = 'queued'
                      AND (r.claim_generation = 0
                           OR (r.claim_generation >= 1 AND r.claim_released_at IS NULL
                               AND r.first_started_at IS NULL AND r.stop_kind IS NULL))))
      OR (w.last_heartbeat_at IS NOT NULL
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.kind = 'eval_grade'
                      AND NOT fn_eval_grade_run_protocol_admits(w.protocol_capabilities, r.harness, r.model_provider_key_mode IS NOT NULL, r.model_provider_key_mode, r.id)
                      AND r.status = 'queued'
                      AND r.claim_generation = 0))
      OR (w.online_since IS NOT NULL
          AND NOT ('codex_runtime_v3' = ANY(w.protocol_capabilities) AND 'codex_runtime_v4' = ANY(w.protocol_capabilities))
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.model_provider_key_mode IS NOT NULL
                      AND r.harness = 'codex'
                      AND r.status = 'queued'
                      AND r.claim_generation = 0))
  )
FOR UPDATE OF w SKIP LOCKED;

-- name: DeleteLockedEphemeralWorkers :execrows
-- The delete half of the reap (see LockReapableEphemeralWorkers, whose header documents every arm):
-- delete the locked ids that STILL satisfy the reap predicate on this statement's fresh snapshot.
-- The predicate below is the SAME text as the lock statement's; keep them identical.
DELETE FROM workers w
WHERE w.id = ANY(@ids::uuid[])
  AND w.ephemeral
  AND NOT EXISTS (
      SELECT 1 FROM runs br
      WHERE br.worker_id = w.id
        AND br.status NOT IN ('completed', 'failed', 'cancelled')
  )
  -- PRD #1296 M4 (D3): the SAME custody skip as DeleteEphemeralWorkerForRun above — the
  -- reaper must never drop the last local source of a custody-held worker. The hold's
  -- live_worker_id FK is ON DELETE RESTRICT (a bypass fail-closes), and this predicate
  -- turns that into a graceful skip: the custody-release reconciler releases the hold once
  -- release is warranted, after which the next reap tick finds no open hold and proceeds.
  AND NOT EXISTS (
      SELECT 1 FROM recovery_custody_holds h
      WHERE h.live_worker_id = w.id AND h.state = 'open'
  )
  AND (
      (NOT EXISTS (
          SELECT 1 FROM runs r
          WHERE r.id = w.ephemeral_run_id
            AND r.status NOT IN ('completed', 'failed', 'cancelled')
      )
       -- PRD #2006: ...unless the worker holds a LIVE ephemeral lease (it finished that run and
       -- stays warm for a same-branch follow-up). Evaluated at clock_timestamp(), so a statement
       -- that waited on a lock never reaps through, or spares, a lease on a stale instant. A NULL
       -- or zero @ephemeral_lease, or no lease, reads false: today's selection exactly. The lease
       -- spares only a worker still LINKED to its served run (ephemeral_run_id IS NOT NULL): a
       -- worker whose run row was deleted (FK SET NULL) can never be re-bound by a claim, so it
       -- is an orphan and reaps on the next tick even with a live lease.
       AND NOT COALESCE(w.ephemeral_run_id IS NOT NULL
                        AND w.lease_since + @ephemeral_lease::interval > clock_timestamp()
                        AND w.draining_since IS NULL, false))
      OR (w.online_since IS NULL AND w.created_at < @deadline_cutoff)
      OR (w.online_since IS NOT NULL AND w.online_since < @deadline_cutoff
          AND EXISTS (
              SELECT 1 FROM runs r
              WHERE r.id = w.ephemeral_run_id
                AND r.worker_id IS NOT NULL AND r.worker_id <> w.id
          ))
      OR EXISTS (
          SELECT 1 FROM runs r
          WHERE r.id = w.ephemeral_run_id
            AND (r.egress_profile_id IS NOT NULL) <> w.isolated_lane
      )
      OR (w.isolated_lane AND w.online_since IS NOT NULL
          AND NOT ('isolated_fetch_v1' = ANY(w.protocol_capabilities)))
      OR (w.online_since IS NOT NULL
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.model_provider_key_mode IS NOT NULL
                      AND (NOT (
                          (r.harness = 'claude' AND 'claude_provider_v1' = ANY(w.protocol_capabilities) AND (r.kind <> 'judge' OR 'claude_provider_judge_v1' = ANY(w.protocol_capabilities)) AND (r.kind <> 'cross_check' OR 'claude_provider_checker_v1' = ANY(w.protocol_capabilities)))
                          OR (r.harness = 'codex' AND 'codex_provider_v1' = ANY(w.protocol_capabilities)
                              AND 'codex_harness_v1' = ANY(w.protocol_capabilities)
                              AND 'codex_runtime_v2' = ANY(w.protocol_capabilities)
                              AND (r.kind <> 'judge' OR 'codex_provider_judge_v1' = ANY(w.protocol_capabilities)) AND (r.kind <> 'cross_check' OR 'codex_provider_checker_v1' = ANY(w.protocol_capabilities))
                              AND (r.model_provider_key_mode IS DISTINCT FROM 'operator_key' OR 'codex_provider_operator_v1' = ANY(w.protocol_capabilities))))
                          -- Issue #5115 D5: or the worker lacks provider_model_effort_v1 while the run's pinned revision
                          -- carries a per-model effort key, so a reaper never keeps a worker the run can never use. A
                          -- churn guard: provider_model_effort_v1 is advertised unconditionally, so only a worker
                          -- image older than the capability trips this. Identical in both reap copies.
                          OR (r.model_provider_id IS NOT NULL AND fn_provider_effort_protocol_admits(w.protocol_capabilities, r.model_provider_id, r.model_provider_revision) IS NOT TRUE))
                      AND r.status NOT IN ('completed', 'failed', 'cancelled')))
      OR (w.last_heartbeat_at IS NOT NULL
          AND NOT ('eval_trial_v1' = ANY(w.protocol_capabilities))
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.kind = 'eval_trial'
                      AND r.status = 'queued'
                      AND r.claim_generation = 0))
      OR (w.last_heartbeat_at IS NOT NULL
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.kind = 'eval_trial'
                      AND r.model_provider_key_mode = 'operator_key'
                      AND (NOT ('eval_trial_reclaim_v1' = ANY(w.protocol_capabilities))
                           OR NOT fn_codex_operator_eval_protocol_admits(w.protocol_capabilities, r.harness, r.model_provider_key_mode))
                      AND r.status = 'queued'
                      AND (r.claim_generation = 0
                           OR (r.claim_generation >= 1 AND r.claim_released_at IS NULL
                               AND r.first_started_at IS NULL AND r.stop_kind IS NULL))))
      OR (w.last_heartbeat_at IS NOT NULL
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.kind = 'eval_grade'
                      AND NOT fn_eval_grade_run_protocol_admits(w.protocol_capabilities, r.harness, r.model_provider_key_mode IS NOT NULL, r.model_provider_key_mode, r.id)
                      AND r.status = 'queued'
                      AND r.claim_generation = 0))
      OR (w.online_since IS NOT NULL
          AND NOT ('codex_runtime_v3' = ANY(w.protocol_capabilities) AND 'codex_runtime_v4' = ANY(w.protocol_capabilities))
          AND EXISTS (SELECT 1 FROM runs r WHERE r.id = w.ephemeral_run_id
                      AND r.model_provider_key_mode IS NOT NULL
                      AND r.harness = 'codex'
                      AND r.status = 'queued'
                      AND r.claim_generation = 0))
  );

-- name: LeaseClockNow :one
-- PRD #2006: a FRESH database instant for lease admission. now() is the transaction-start time, so
-- a claim transaction that waited on a lock would judge a lease against a stale instant; the claim
-- reads clock_timestamp() through this query IMMEDIATELY before ClaimRun, after every lock and guard
-- it waits on, and passes it as ClaimRun's @lease_at.
SELECT clock_timestamp()::timestamptz AS at;

-- name: EnterEphemeralLease :execrows
-- PRD #2006: start the ephemeral lease on the worker that just served its bound run, in the SAME
-- transaction that commits the run's terminal state (the caller holds the worker row lock, taken
-- before the run's). lease_since is clock_timestamp(), so the lease starts at the commit-side
-- instant, not the transaction-start one. Matches exactly one row, and only when ALL hold:
--   * the worker is ephemeral, outside the isolated lane, not draining, and bound to @run_id;
--   * the run ended completed or failed (never cancelled), was served by THIS worker, is repo-backed, carries no egress profile and
--     has a derivable effective branch identity (fn_run_lease_branch non-NULL) -- the identity the
--     lease stores, so a follow-up must match it (a run with none never leases: fail closed);
--   * the worker holds no other non-terminal run and no OPEN custody hold (the caller releases a
--     completed run's hold earlier in the same transaction, so the check reads that release).
-- Zero rows means "do not lease": the caller falls back to today's immediate teardown.
UPDATE workers w
   SET lease_since   = clock_timestamp(),
       lease_repo_id = r.repo_id,
       lease_branch  = fn_run_lease_branch(r.kind, r.branch, r.pipeline_ref, r.issue_iid, r.failure_snapshot),
       updated_at    = now()
  FROM runs r
 WHERE w.id = @worker_id
   AND w.ephemeral
   AND NOT w.isolated_lane
   AND w.ephemeral_run_id = @run_id::uuid
   AND w.draining_since IS NULL
   AND r.id = @run_id::uuid
   AND r.worker_id = w.id
   AND r.status IN ('completed', 'failed')
   AND r.repo_id IS NOT NULL
   AND r.egress_profile_id IS NULL
   AND fn_run_lease_branch(r.kind, r.branch, r.pipeline_ref, r.issue_iid, r.failure_snapshot) IS NOT NULL
   AND NOT EXISTS (
       SELECT 1 FROM runs o
       WHERE o.worker_id = w.id
         AND o.status NOT IN ('completed', 'failed', 'cancelled'))
   AND NOT EXISTS (
       SELECT 1 FROM recovery_custody_holds h
       WHERE h.live_worker_id = w.id AND h.state = 'open');

-- name: RebindLeasedEphemeralWorker :execrows
-- PRD #2006: rebind a leased ephemeral worker to the run it just claimed through its lease, and end
-- the lease (that run's own terminal starts a new one). Runs in the claim transaction, after
-- ClaimRun, with the worker row already locked. It re-checks the lease against ITS OWN
-- clock_timestamp(), never the admission instant the claim passed ClaimRun, so a lease that expired
-- while the claim waited cannot rebind; the caller treats any count other than 1 as a refusal and
-- rolls the claim back to its savepoint. Binding to a run another ephemeral worker already holds
-- raises a unique violation on uq_workers_ephemeral_run, which the caller handles the same way.
UPDATE workers
   SET ephemeral_run_id = @new_run_id::uuid,
       lease_since      = NULL,
       lease_repo_id    = NULL,
       lease_branch     = NULL,
       updated_at       = now()
 WHERE id = @worker_id
   AND ephemeral
   AND ephemeral_run_id = @old_run_id::uuid
   AND lease_since IS NOT NULL
   AND draining_since IS NULL
   AND lease_since + @ephemeral_lease::interval > clock_timestamp();

-- name: LockOldestReleasableLeasedEphemeralWorker :one
-- PRD #2006 quota eviction, step 1 of 2 (the provisioner, under its per-user advisory lock, at the
-- ephemeral cap): lock the oldest leased worker of the owner that is RELEASABLE -- a lease set (live
-- or expired), no non-terminal run, no open custody hold. SKIP LOCKED so a worker a claim or the
-- reaper holds is passed over, not waited on. No row means nothing is releasable (provisioning is
-- refused as today).
SELECT w.id
  FROM workers w
 WHERE w.user_id = @user_id
   AND w.kind = 'hosted'
   AND w.ephemeral
   AND w.lease_since IS NOT NULL
   AND NOT EXISTS (
       SELECT 1 FROM runs r
       WHERE r.worker_id = w.id
         AND r.status NOT IN ('completed', 'failed', 'cancelled'))
   AND NOT EXISTS (
       SELECT 1 FROM recovery_custody_holds h
       WHERE h.live_worker_id = w.id AND h.state = 'open')
 ORDER BY w.lease_since ASC, w.id ASC
 LIMIT 1
   FOR UPDATE OF w SKIP LOCKED;

-- name: DeleteReleasableLeasedEphemeralWorker :execrows
-- PRD #2006 quota eviction, step 2 of 2: delete the worker locked by
-- LockOldestReleasableLeasedEphemeralWorker, re-checking the lease, busy and custody guards on a
-- FRESH statement snapshot taken after the lock is held (the lock statement's snapshot may predate a
-- claim or a terminal report that committed while it ran). One row deleted: the slot is free. Zero:
-- the worker is no longer releasable; refuse as today.
DELETE FROM workers w
 WHERE w.id = @id
   AND w.ephemeral
   AND w.lease_since IS NOT NULL
   AND NOT EXISTS (
       SELECT 1 FROM runs r
       WHERE r.worker_id = w.id
         AND r.status NOT IN ('completed', 'failed', 'cancelled'))
   AND NOT EXISTS (
       SELECT 1 FROM recovery_custody_holds h
       WHERE h.live_worker_id = w.id AND h.state = 'open');

-- name: CreateHostedWorker :one
-- Insert a hosted worker. Deliberately UNGUARDED: the quota decision belongs to the
-- caller, which makes it under the advisory lock using the count above, so the whole
-- safety property reads top-to-bottom in one Go function (the shape of
-- createUserFirstAdmin in handler/auth.go) instead of being split half here and half
-- there.
--
-- kind is hardcoded 'hosted' rather than parameterized: this query exists to create
-- hosted workers, and CreateWorker (runtime.sql) exists to create external ones. A
-- kind parameter would let a caller quota-check one kind while inserting another —
-- a hazard the count and the insert being separate statements makes MORE reachable,
-- not less, since nothing but this hardcoding ties the two to the same kind.
-- hosted_generation takes its column default (0); nothing in M2 bumps it.
--
-- docker_enabled (PRD #83 M3) is the opt-in for the rootless-DinD sidecar. It is a
-- plain parameter here, not defaulted, because the provision handler decides it from
-- the request and passes an explicit true/false — a false is a real "no sidecar",
-- distinct from an external worker's NULL.
--
-- anthropic_bind_mode is caller-supplied (issue #1140 / PRD #111 D3): once M1 makes the
-- mode a create-time decision, the INSERT must name the column, or a hosted worker
-- silently ships the SQL default 'default' for every provision — green at every gate.
-- The provision handler derives it (auto when the owner's pool is non-empty, else
-- default) and writes it in the same statement, as CreateWorker and
-- CreateEphemeralHostedWorker do.
INSERT INTO workers (user_id, name, token_hash, template_declared, kind, hosted_size, docker_enabled, anthropic_bind_mode)
VALUES (@user_id, @name, @token_hash, @template_declared, 'hosted', @hosted_size, @docker_enabled, @anthropic_bind_mode)
RETURNING *;

-- name: UpsertHostedWorkerToken :exec
-- Park a sealed join-token plaintext for the controller's next poll. Called by the
-- provision path (M2) in the same transaction that inserts the worker row, so a
-- worker can never exist with a token_hash but no pending plaintext to deliver.
--
-- An UPSERT, not a plain INSERT, because this is also the ROTATION path (M2/M3):
-- recovering a stranded worker mints a NEW token — new plaintext, new sha256 on
-- the workers row, bumped hosted_generation — and re-parks it here, which must
-- reset delivered_at so the fresh token reads as pending again. Old plaintext is
-- never resurrected; no query in this file could, since the ciphertext is gone the
-- moment it is delivered or expired.
INSERT INTO hosted_worker_tokens (worker_id, token_ciphertext, delivered_at, created_at)
VALUES (@worker_id, @token_ciphertext, NULL, now())
ON CONFLICT (worker_id) DO UPDATE SET
    token_ciphertext = EXCLUDED.token_ciphertext,
    delivered_at     = NULL,
    created_at       = now();

-- name: MarkHostedWorkerTokenDelivered :execrows
-- The delivery acknowledgement, driven by PROOF OF POSSESSION: the worker itself
-- registered, and RequireWorker only resolved it by matching sha256(the token it
-- presented) against workers.token_hash. So a pod is demonstrably holding the
-- CURRENT token, and the api's sealed buffer has served its purpose and is
-- destroyed (Decision 3's "never at rest in plaintext server-side"). The row
-- survives with delivered_at stamped, which is what distinguishes a delivery from
-- an expiry.
--
-- It is NOT a controller assertion. A controller ack could only say "a Secret
-- exists for W" without naming the token in it, so a rotation racing an in-flight
-- ack destroyed the fresh plaintext undelivered and recorded the row as delivered
-- steady-state while the pod 401'd forever on the old token. Registration cannot
-- lie about the version: a pod holding T1 after a rotation to T2 fails auth
-- outright.
--
-- QUALIFYING THE DESTROY (@proved_token_hash) is what makes that true of the WRITE
-- and not merely of the auth. Auth proves sha256(presented) = token_hash at T0, but
-- a DB round trip (RegisterWorker) sits between T0 and this statement, so matching
-- on worker_id alone would destroy "whatever is parked NOW": a rotation committing
-- in that gap means a request that proved T1 destroys a freshly parked T2,
-- undelivered, stamping delivered_at over it — the original defect, one layer down.
-- Carrying the hash the caller ACTUALLY PROVED into the subquery makes a mid-flight
-- rotation match zero rows, so T2 stays pending and the T2-bearing pod acks it
-- properly when it registers.
--
-- Load-bearing premise: token_hash and the parked ciphertext are always written by
-- the SAME rotation transaction (an M2 requirement, pinned in the PRD), so "the
-- hash I proved is still current" ≡ "the parked ciphertext is the token I proved".
-- Callers MUST pass the hash from the AUTHENTICATED CONTEXT and never a
-- post-register re-read of the row: RegisterWorker's RETURNING * would already
-- carry the rotated value and defeat this predicate entirely.
--
-- The (ciphertext IS NOT NULL OR delivered_at IS NULL) guard is for IDEMPOTENCE on
-- re-registration — a pod rescheduled onto another node presents the same token
-- again, and that must be a no-op, not a re-stamp. It admits exactly two states:
--   * pending  (ciphertext, no delivered_at) -> the real delivery
--   * expired  (neither)                     -> a late but genuine SELF-HEAL: the
--     Secret was written after all and the pod finally booted (a slow image pull,
--     an ImagePullBackOff that cleared), so the row is corrected to the truth
--     rather than left claiming a strand that a rotation would then "fix" for no
--     reason. Only a proof licenses this transition; a report never could. It
--     survives the hash predicate untouched — the prover still holds the current
--     token, it just booted late.
-- and excludes the already-delivered state, which is where re-registration lands.
--
-- Still scoped to kind='hosted': the handler already checks Kind, so this is
-- defence in depth against a future caller that does not.
UPDATE hosted_worker_tokens SET
    token_ciphertext = NULL,
    delivered_at     = now()
WHERE worker_id = @worker_id
  AND worker_id IN (
      SELECT id FROM workers
      WHERE kind = 'hosted'
        AND token_hash = @proved_token_hash
  )
  AND (token_ciphertext IS NOT NULL OR delivered_at IS NULL);

-- name: ExpirePendingHostedWorkerTokens :execrows
-- Bound how long a sealed join token may sit at rest (PRD #58, a residual BEYOND
-- Decision 3's stated one). The documented residual is plaintext in etcd for the
-- worker's lifetime; this is different: the pending copy sits in Postgres sealed
-- under UZI_SECRET_KEY, the master key the vault (PRD #32) exists to stop relying
-- on — per docs/vault-threat-model.md an operator holding the api env plus a DB
-- dump has every master-sealed value in plaintext. If the controller never polls
-- (chart not deployed, controller down, hosting flipped off after provisioning,
-- worker abandoned), "delivered once" would quietly degrade into "at rest
-- indefinitely".
--
-- Expiring is BENIGN in the normal case, and that is what makes 1h a safe default
-- even though the pending window is now pod-scheduling-plus-image-pull rather than
-- two poll intervals. This clears the api's sealed BUFFER, not the token: if the
-- controller already wrote the Secret, the plaintext is in the cluster and
-- workers.token_hash is untouched, so whenever the pod finally boots it reads the
-- file, authenticates, registers, and MarkHostedWorkerTokenDelivered corrects the
-- row late (its expired-state clause exists for exactly that self-heal).
--
-- Expiry only strands when the Secret was NEVER written — which is precisely the
-- case the TTL exists for. A stranded worker is visible (it never comes online,
-- Decision 10's heartbeat) and recoverable (M2/M3 rotate a new token in via
-- UpsertHostedWorkerToken), whereas an unbounded sealed secret is neither.
-- delivered_at stays NULL, which is what marks the row stranded rather than done.
--
-- So the TTL now means "no pod ever proved it booted", NOT "the controller never
-- picked it up".
UPDATE hosted_worker_tokens SET token_ciphertext = NULL
WHERE token_ciphertext IS NOT NULL
  AND created_at < @cutoff;

-- name: CordonHostedWorker :execrows
-- Controller cordon-write (PRD #422 M4): mark a hosted worker draining so the claim
-- gate (workersvc.Claim) restricts intake to own assigned continuations; pinned checkers
-- may finish, while unrelated new roots, unassigned children and judge intake are refused.
-- COALESCE preserves the ORIGINAL cordon time for independent maintenance timing;
-- busy drift has no deadline (#3103). Scoped to kind='hosted': the controller
-- manages only hosted workers and must never cordon an external one. Rows affected = 0
-- means no such hosted worker exists (the handler answers 404).
-- PRD #2006: a cordon also ENDS any ephemeral lease (unrelated intake is closed, and a
-- leased-idle worker is idle, so it rolls or is released at once, never held for its lease). The
-- UPDATE takes the row lock, so it serializes against a claim that is rebinding the same worker.
UPDATE workers
   SET draining_reason = NULL, draining_since = COALESCE(draining_since, now()), maintenance_owns_drain = false, updated_at = now(),
       lease_since = NULL, lease_repo_id = NULL, lease_branch = NULL
 WHERE id = @id AND kind = 'hosted';

-- name: UncordonHostedWorker :execrows
-- Controller uncordon-write (issue #458): clear draining_since so a worker that was
-- cordoned on drift but whose drift was then REVERTED (nothing to roll) resumes claiming.
-- draining_since is otherwise cleared ONLY by RegisterWorker on an actual roll, so a
-- reverted-drift worker would stay cordoned forever. Idempotent: NULL->NULL is harmless,
-- so no `draining_since IS NOT NULL` guard — that keeps rows-affected=0 meaning
-- unambiguously "no such hosted worker" (clean 404), not "already clear". kind='hosted'
-- mirrors CordonHostedWorker: never touch an external worker.
UPDATE workers w
   -- Releasing the legacy cordon hands a pending drain to maintenance for cleanup.
   SET draining_reason = NULL, draining_since = CASE WHEN maintenance_fenced
         OR maintenance_phase IN ('requested','ready','stopping','recycling')
         OR stats_disk_pressure_streak >= 2 OR dind_pressure_streak >= 2
         OR EXISTS (SELECT 1 FROM recovery_custody_holds h WHERE h.live_worker_id = w.id AND h.state = 'open')
       THEN draining_since ELSE NULL END,
       maintenance_owns_drain = maintenance_phase IN ('requested','ready','stopping','recycling'),
       updated_at = now()
 WHERE w.id = @id AND kind = 'hosted';
