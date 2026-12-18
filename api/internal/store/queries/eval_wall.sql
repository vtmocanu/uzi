-- Issue #5142: the owner extends a running eval's per-trial wall limit. These statements are the
-- shared extend writes (the eval service's Extend writer and the worker-protocol seam) and the
-- worker-facing reads and delivery bookkeeping around them.
--
-- WRITER CONTRACT (migration 00619, eval_wall_extensions): one READ COMMITTED transaction takes the
-- eval row lock (LockEvalForOwner), then the run row lock of every running trial in id order
-- (LockRunningEvalTrialRuns), then each trial row (LockEvalTrialByRun), appends ONE ledger row
-- (CreateEvalWallExtension), moves the locked stamped running trials (ExtendEvalTrialWalls), runs the
-- backstop (BackstopEvalTrialWalls), then records one delivery per moved trial
-- (CreateEvalWallExtensionDeliveries). The deadline trigger binds the move to the ledger row this very
-- transaction appended.

-- name: CreateEvalWallExtension :one
INSERT INTO eval_wall_extensions (eval_id, seconds, wall_seconds_after, idempotency_key, created_by)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: LockRunningEvalTrialRuns :many
-- The run row of every running trial of the eval, locked FOR UPDATE in id order. Take it after the eval row
-- lock: the claim holds a trial's run row until its stamp commits, so an append cannot slip in between a
-- claim's read of the ledger and the commit of its stamp.
SELECT r.id FROM runs r
WHERE r.id IN (SELECT t.run_id FROM eval_trials t
               WHERE t.eval_id = $1 AND t.status = 'running' AND t.run_id IS NOT NULL)
ORDER BY r.id
FOR UPDATE;

-- name: ExtendEvalTrialWalls :many
-- Move every locked, stamped, still-running trial that has not already expired by the amount this
-- transaction's ledger row added. A trial past its deadline is left alone: its sweep settles it.
UPDATE eval_trials
SET wall_deadline_at = wall_deadline_at + make_interval(secs => @seconds::int),
    wall_extension_seconds = wall_extension_seconds + @seconds::int
WHERE eval_id = @eval_id AND status = 'running' AND wall_deadline_at IS NOT NULL
  AND id = ANY(@locked_trial_ids::uuid[]) AND wall_deadline_at > clock_timestamp()
RETURNING id, run_id, wall_deadline_at;

-- name: BackstopEvalTrialWalls :exec
-- Run after the append and the move. It rewrites each unstamped running trial's counter to itself, so a
-- concurrent REPEATABLE READ stamper whose snapshot predates the append fails 40001 instead of
-- committing a wall that ignores the new ledger row.
UPDATE eval_trials SET wall_extension_seconds = wall_extension_seconds
WHERE eval_id = $1 AND status = 'running' AND wall_deadline_at IS NULL;

-- name: CreateEvalWallExtensionDeliveries :exec
-- One pending delivery per moved trial: the run's CURRENT claim generation (the caller holds the run lock) and
-- the trial's new deadline. Nothing is applied here: only a worker acknowledgement applies a delivery.
INSERT INTO eval_wall_extension_deliveries (eval_id, extension_id, trial_id, claim_generation, target_deadline_at)
SELECT t.eval_id, @extension_id::uuid, t.id, r.claim_generation, t.wall_deadline_at
FROM eval_trials t JOIN runs r ON r.id = t.run_id
WHERE t.eval_id = @eval_id AND t.id = ANY(@trial_ids::uuid[]) AND t.status = 'running' AND t.wall_deadline_at IS NOT NULL;

-- name: GetEvalWallExtensionByKey :one
-- The owner's locked replay: the ledger row an earlier request left under this idempotency key. Read after
-- the eval row lock, so no concurrent append can slip in between this read and the writes that follow.
SELECT * FROM eval_wall_extensions WHERE eval_id = $1 AND idempotency_key = $2;

-- name: SumEvalWallExtensionSeconds :one
-- The ledger total: every extension an eval has accepted. Read under the eval row lock, where it cannot move.
SELECT COALESCE(sum(seconds), 0)::bigint AS total FROM eval_wall_extensions WHERE eval_id = $1;

-- name: ListEvalTrialWallStates :many
-- Every trial's wall state for the extend refusals: a trial that already failed its wall, a running trial whose
-- deadline has passed. The caller holds the running trials' rows locked, so their state cannot move under it.
SELECT id, run_id, status, failure_reason, wall_deadline_at, wall_extension_seconds
FROM eval_trials WHERE eval_id = $1 ORDER BY id;

-- name: ListEvalWallExtensions :many
-- The eval's extension ledger, oldest first: the view's wall_extensions.
SELECT * FROM eval_wall_extensions WHERE eval_id = $1 ORDER BY created_at, id;

-- name: ListEvalWallExtensionDeliveries :many
-- The delivery rows of every extension and trial of the eval, reached through the ledger and the trial table by
-- the deliveries' (extension_id, trial_id) primary key. It never filters the deliveries by eval_id, which no
-- index serves.
SELECT d.extension_id, d.trial_id, d.claim_generation, d.target_deadline_at, d.state
FROM eval_wall_extensions w
JOIN eval_trials t ON t.eval_id = w.eval_id
JOIN eval_wall_extension_deliveries d ON d.extension_id = w.id AND d.trial_id = t.id
WHERE w.eval_id = $1
ORDER BY w.created_at, w.id, t.id;

-- name: GetEvalWallForWorker :one
-- The worker's read of its trial's wall (GET /runs/{id}/eval-wall), as ONE statement so the worker
-- identity, the held claim, the deadline and ack_requested all come from one snapshot. It returns a row only
-- for a held, stamped eval trial claim: the run is this worker's at exactly claim_generation, claimed, running or
-- in limit_wait, unreleased and unstopped, and the eval and trial are running. The remaining conditions mirror
-- lockEvalTrial's ownership checks. The caller compares the worker columns with the authenticated snapshot.
SELECT w.user_id AS worker_user_id,
       w.snapshot_register_nonce AS worker_register_nonce,
       w.token_hash AS worker_token_hash,
       t.wall_deadline_at AS deadline_at,
       r.claim_generation AS claim_generation,
       EXISTS (SELECT 1 FROM eval_wall_extension_deliveries d
               WHERE d.trial_id = t.id AND d.claim_generation = r.claim_generation AND d.state = 'pending')::boolean AS ack_requested
FROM workers w
JOIN runs r ON r.id = @run_id AND r.kind = 'eval_trial' AND r.user_id = w.user_id AND r.worker_id = w.id
JOIN eval_trials t ON t.run_id = r.id
JOIN evals e ON e.id = t.eval_id
WHERE w.id = @worker_id
  AND r.claim_generation = @claim_generation AND r.claim_generation >= 1
  AND r.status IN ('claimed', 'running', 'limit_wait') AND r.claim_released_at IS NULL AND r.stop_kind IS NULL
  AND r.report_only AND r.issue_iid IS NULL AND r.repo_id = e.repo_id
  AND (r.egress_profile_id IS NOT NULL) = w.isolated_lane
  AND (NOT w.ephemeral OR w.ephemeral_run_id = r.id)
  AND e.owner_user_id = w.user_id AND e.status = 'running'
  AND t.status = 'running' AND t.base_sha = e.base_sha AND t.wall_deadline_at IS NOT NULL;

-- name: ResolveEvalWallDeliveries :execrows
-- The worker's acknowledgement, under the run lock: a pending delivery of this (trial, claim generation)
-- whose target the worker armed (target <= armed) is applied, and with a refusal one it declined to arm
-- (armed < target <= refused) is failed. Only pending rows change; a target past refused stays pending.
UPDATE eval_wall_extension_deliveries
SET state = CASE WHEN target_deadline_at <= @armed::timestamptz THEN 'applied' ELSE 'failed' END,
    resolved_at = clock_timestamp()
WHERE trial_id = @trial_id AND claim_generation = @claim_generation AND state = 'pending'
  AND (target_deadline_at <= @armed::timestamptz
       OR (sqlc.narg(refused)::timestamptz IS NOT NULL AND target_deadline_at <= sqlc.narg(refused)::timestamptz));

-- name: RekeyEvalWallDeliveries :execrows
-- A claim finish to a claimer that advertises eval_wall_extend_v1: the trial's pending deliveries of an older
-- generation now target the new claim, which must acknowledge them. Re-keyed in place; the primary key is
-- (extension_id, trial_id).
UPDATE eval_wall_extension_deliveries SET claim_generation = @claim_generation
WHERE trial_id = @trial_id AND state = 'pending' AND claim_generation < @claim_generation;

-- name: FailStaleEvalWallDeliveries :execrows
-- A claim finish to a claimer without eval_wall_extend_v1 (it can never acknowledge): the trial's pending
-- deliveries of an older generation are marked failed in place, at the generation they were written for.
UPDATE eval_wall_extension_deliveries SET state = 'failed', resolved_at = clock_timestamp()
WHERE trial_id = @trial_id AND state = 'pending' AND claim_generation < @claim_generation;
