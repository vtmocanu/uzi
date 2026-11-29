-- Codex per-run claim binding + coordinated-refresh primitives (PRD #1147 M2),
-- STORE/SCHEMA only — ships DARK. The service layer drives the refresh state machine
-- and the authority check; this file only provides the owner-scoped SQL primitives.
-- Companion schema: 00202 (runs.codex_* columns), 00201 (codex_refresh_intent),
-- 00199/00200 (codex_provider_account / codex_credential_state).

-- name: FreezeRunCodexBinding :execrows
-- Freeze a run's Codex binding at creation (PRD #1147 M2), via an internal create path
-- rather than the public CreateRun — the binding is decided once, atomically, when the
-- claim is assembled. Records the alias id, auth mode, snapshotted label and the alias
-- material_revision frozen at creation; the account identity/revision are OPTIONAL here
-- (nullable args) because a subscription run may not have resolved its account yet.
-- SetRunCodexFrozenIdentity freezes those only at creation, and only when the alias is
-- already linked (freezeCodexBinding); nothing freezes a run's identity after create, so a
-- run created on an unlinked alias keeps a NULL identity (PRD #1590 D2 as-built).
-- Owner-scoped; 0 rows for a run this user does not own.
--
-- SECURITY HARDENING (PRD #1147 audit): write-once-OR-exact-unchanged-retry freeze.
-- Immutability is keyed on `codex_material_revision IS NULL` as the "not yet frozen"
-- sentinel — NOT on codex_secret_id, which the runs_codex_secret_fk nulls on ON DELETE
-- SET NULL (codex_secret_id) when the bound alias is deleted. codex_material_revision is
-- written non-null at the first freeze and is NEVER nulled by that FK cascade, so it is a
-- deletion-proof "initialized" marker. Semantics:
--   * FIRST-EVER freeze (codex_material_revision IS NULL) affects the row and pins the
--     whole snapshot.
--   * A same-secret retry must present the EXACT unchanged snapshot (same secret_id,
--     material_revision, auth_mode and label) to affect the row — an idempotent replay.
--   * A changed material_revision/auth_mode/label, OR a post-deletion re-point with a NEW
--     secret_id (the alias was deleted so codex_secret_id is now NULL but
--     codex_material_revision is still the frozen value), affects 0 rows, so the original
--     binding survives and a run can never be silently re-pointed at another credential.
-- The audit flagged the unguarded UPDATE: it let a late/duplicate freeze overwrite a
-- run's already-frozen binding, defeating the "decided once, atomically" guarantee.
UPDATE runs
SET codex_secret_id         = @secret_id::uuid,
    codex_auth_mode         = @auth_mode::text,
    codex_secret_label      = @secret_label::text,
    codex_material_revision = @material_revision::bigint,
    -- PRD #1332 M5A (D2): the guarded freeze atomically marks the row Codex, so
    -- FreezeCodexBinding makes the run Codex in the SAME statement that pins the binding —
    -- and the binding-coherence CHECK (00226) is satisfied the instant codex_secret_id /
    -- codex_material_revision become non-null. 'codex' is a SET-only literal: it is
    -- DELIBERATELY absent from the exact-unchanged retry comparison in the WHERE below, so
    -- an idempotent replay still matches the original M1 snapshot (which predates harness)
    -- while this same guarded UPDATE reasserts Codex.
    harness                 = 'codex',
    -- A late/duplicate freeze replay must NOT clobber an already-frozen account
    -- identity back to NULL: COALESCE keeps the prior non-null value when this call
    -- passes NULL (e.g. a subscription run whose account was frozen by a later
    -- SetRunCodexFrozenIdentity and then a stale binding freeze is re-delivered).
    -- Explicit ::text/::bigint casts on every narg: under pgx's extended protocol the
    -- parameter type of a bare sqlc.narg is undeterminable (it appears only inside
    -- COALESCE / an OR guard, never against a typed column alone), which fails at prepare
    -- with 42P08 ("could not determine data type of parameter"). The casts pin the types
    -- (codex_account_key is TEXT, codex_account_revision is BIGINT) without altering the
    -- write-once semantics.
    codex_account_key       = COALESCE(codex_account_key, sqlc.narg('account_key')::text),
    codex_account_revision  = COALESCE(codex_account_revision, sqlc.narg('account_revision')::bigint),
    updated_at              = now()
WHERE id = @id AND user_id = @user_id
    AND (
        codex_material_revision IS NULL
        OR (
            codex_secret_id = @secret_id::uuid
            AND codex_material_revision = @material_revision::bigint
            AND codex_auth_mode = @auth_mode::text
            AND codex_secret_label = @secret_label::text
        )
    )
    -- Write-once identity guard: a replay carrying a DIFFERENT account_key than the
    -- one already frozen affects 0 rows (a NULL incoming key, or an equal one, is
    -- allowed), so a frozen identity can never be silently re-pointed.
    AND (codex_account_key IS NULL OR sqlc.narg('account_key')::text IS NULL OR codex_account_key = sqlc.narg('account_key')::text);

-- name: SetRunCodexFrozenIdentity :execrows
-- Freeze the run's canonical identity + account revision (PRD #1147 M2): the account_key
-- (the frozen identity tuple) and account_revision are pinned onto the run so the
-- authority check can later compare run-frozen vs current. Called only from
-- freezeCodexBinding at run creation, and only when the alias is already linked; nothing
-- freezes a run's identity after create (PRD #1590 D2 as-built), so a run created on an
-- unlinked alias keeps a NULL identity and fails ErrCodexAccountKeyUnfrozen. Owner-scoped;
-- 0 rows for a foreign run.
--
-- SECURITY HARDENING (PRD #1147 audit): write-once identity freeze. The guard
-- `codex_account_key IS NULL OR (codex_account_key = @key AND codex_account_revision =
-- @rev)` pins the frozen identity tuple AND its account_revision immutably once frozen
-- — the FIRST freeze (NULL) and an identical retry (equal tuple AND equal revision)
-- succeed, but a conflicting freeze presenting a DIFFERENT identity affects 0 rows, so
-- the run's canonical identity can never be silently repointed to another account after
-- it was frozen. account_revision is now part of the immutability guard: a same-tuple
-- replay carrying a BUMPED account_revision (a replaced/revoked account re-minted under
-- the same identity tuple) affects 0 rows, so it cannot be silently re-adopted. The audit
-- flagged the unguarded UPDATE as the symmetric hole to FreezeRunCodexBinding's.
UPDATE runs
SET codex_account_key      = @key::text,
    codex_account_revision = @rev::bigint,
    updated_at             = now()
WHERE id = @id AND user_id = @user_id
    AND (codex_account_key IS NULL OR (codex_account_key = @key::text AND codex_account_revision = @rev::bigint));

-- name: GetRunCodexAuthContext :one
-- The authority-check read (PRD #1147 M2): the run's FROZEN Codex binding alongside the
-- CURRENT alias/account state, so the service can compare the two and decide whether the
-- run still holds authority over the account. A pure read — it mutates nothing. Joined
-- rows are owner-consistent (state and account must belong to the run's own user), the
-- same self-standing-scope idiom SetRunAnthropicSecret documents. The provider account
-- join is LEFT because an 'api_key' (static openai_api_key) alias has a state row but no
-- account behind it, so its current generation/revision/tuple come back NULL. Filtered
-- by run id only, per the M2 read contract.
--
-- SECURITY HARDENING (PRD #1147 audit): two additive columns feed bind-time checks the
-- source audit found missing.
--   current_coord_state — the account's live coordination state (NULL for an api_key
--   alias, which has no account behind the LEFT JOIN). The release predicate must NOT
--   hand a run authority over an account parked in 'quarantined'. An 'in_progress'
--   refresh lease alone does not forbid release; its contention is handled by the
--   refresh CAS. Without this column release could not detect ambiguous material.
--   bound_kind — the alias's own user_secrets.kind, joined owner-scoped (us.user_id =
--   r.user_id) so it can never read a foreign secret's kind. The bind-time kind↔auth-mode
--   check needs the actual kind to reject a binding whose auth_mode contradicts the
--   credential kind (an openai_api_key alias frozen 'subscription', or vice versa). The
--   join is INNER, not LEFT: a run carrying a codex binding always has its alias row (the
--   codex_secret_id FK targets user_secrets) and the existing INNER join to
--   codex_credential_state already requires a state row, so this adds no new NULL case.
SELECT
    r.codex_secret_id,
    r.codex_auth_mode,
    r.codex_account_key,
    r.codex_material_revision,
    r.codex_account_revision,
    r.codex_claim_epoch,
    r.codex_cap_hash,
    r.worker_id,
    r.status,
    -- PRD #1590: the run's current claim generation, so the claim's release barriers can
    -- refuse a stale attempt from an earlier generation of the same worker's claim.
    r.claim_generation,
    -- Explicit claim-release deferral fence for later service logic.
    r.claim_released_at,
    -- CURRENT alias material revision (the run-frozen one is r.codex_material_revision).
    ccs.material_revision AS current_material_revision,
    -- CURRENT account counters + immutable identity tuple (NULL for an api_key alias).
    cpa.generation          AS current_generation,
    cpa.credential_revision AS current_credential_revision,
    cpa.provider_user_id,
    cpa.workspace_account_id,
    -- CURRENT account coordination state (NULL for an api_key alias): the release
    -- predicate refuses a run authority over a quarantined/in-progress account.
    cpa.coord_state AS current_coord_state,
    -- The bound alias's own kind, for the bind-time kind↔auth-mode check.
    us.kind AS bound_kind, r.kind AS run_kind
FROM runs r
JOIN codex_credential_state ccs
    ON ccs.user_secret_id = r.codex_secret_id AND ccs.user_id = r.user_id
JOIN user_secrets us
    ON us.id = r.codex_secret_id AND us.user_id = r.user_id
LEFT JOIN codex_provider_account cpa
    ON cpa.id = ccs.provider_account_id AND cpa.user_id = r.user_id
WHERE r.id = @id;

-- name: LockCodexAliasForShareNowait :one
-- PRD #1590 D2/D3: the final claim classifier's alias lock, taken under the exact-claim run
-- row lock and BEFORE the account lock. FOR SHARE blocks a concurrent re-login writer
-- (BumpCodexMaterialRevision, LinkCodexCredentialState) until the decision commits; NOWAIT
-- means the classifier never waits on that writer, which takes the account before the alias
-- (see D3 deadlock avoidance): a held row returns 55P03 and the caller retries. Owner-scoped.
SELECT status, material_revision, provider_account_id
FROM codex_credential_state
WHERE user_secret_id = @user_secret_id AND user_id = @user_id
FOR SHARE NOWAIT;

-- name: LockCodexAccountForShareNowait :one
-- PRD #1590 D2/D3: the account half of the classifier's lock pair, after the alias. NOWAIT
-- is required even with the alias held (RefreshCodexAccountLogin holds the account first).
-- Owner-scoped; a missing row is pgx.ErrNoRows.
SELECT id FROM codex_provider_account
WHERE id = @id AND user_id = @user_id
FOR SHARE NOWAIT;

-- name: ReadmitRunCodexBinding :execrows
-- PRD #1590 D5: re-admit a run held on codex_account_unavailable after a verified
-- same-identity re-login on its SAME alias. This is the ONLY relaxation of the write-once
-- binding freeze: it advances runs.codex_material_revision alone, from the observed old value
-- to the alias's observed current value, and cannot re-point the run to another alias,
-- account, auth mode or credential revision (no other binding column is written).
--
-- Called by the promote_codex_account_available pass under the run lock (FOR NO KEY UPDATE)
-- and the alias and account FOR SHARE NOWAIT locks, before its GetRunCodexAuthContext re-read.
-- Every fence is in this WHERE, so the statement is safe on its own and a caller that skipped
-- its own checks still cannot re-admit a mismatched run:
--   * the run is still held: recovery_wait with cause codex_account_unavailable;
--   * the same alias, not deleted: codex_secret_id equals the caller's observed id (NULL never
--     equals, so a deleted alias's run is never re-admitted);
--   * subscription mode, and the alias is still a codex_auth secret;
--   * the alias is linked, with provider_account_id set (the INNER account join also needs it);
--   * the linked account's identity tuple encodes to the run's frozen codex_account_key, with
--     the same guarded jsonb comparison as ClaimRun's gate (an undecodable key never matches);
--   * the frozen codex_account_key is byte-for-byte @account_key, the caller's Go encoding
--     (codexAccountKey) of the locked account's tuple. The jsonb comparison alone accepts a
--     non-canonical key (e.g. `["u", "w"]`, only writable by direct SQL) that the Go
--     authority check (codexCheckAccountTuple, a string comparison) rejects, so it would
--     re-admit a run that then fails classification. With both, the statement matches only a
--     key that is structurally the account's AND the canonical text the Go side compares, so
--     the SQL and Go identity checks agree. The jsonb comparison keeps the statement safe on
--     its own: whatever @account_key a caller passes, a run whose frozen key does not name the
--     linked account is never re-admitted;
--   * the account's credential_revision EQUALS the frozen codex_account_revision (never
--     advanced here). Nothing bumps credential_revision today (it stays at its DEFAULT 0), so
--     this is defence in depth: once a future revocation bumps it, such a run is never
--     re-admitted;
--   * the account is settled: coord_state idle or committed (never quarantined or mid-lease);
--   * CAS on both material revisions: the run is still at @old_material_revision and the alias
--     at @new_material_revision, and the move is strictly forward, so a concurrent material
--     change matches 0 rows and nothing is re-admitted.
-- Owner-consistent: the alias state, secret and account rows must all belong to the run's
-- user. 0 rows is not an error: the run stays held, and the caller's re-read decides.
UPDATE runs r
SET codex_material_revision = @new_material_revision::bigint,
    updated_at              = now()
FROM codex_credential_state ccs
JOIN user_secrets us
    ON us.id = ccs.user_secret_id AND us.user_id = ccs.user_id
JOIN codex_provider_account cpa
    ON cpa.id = ccs.provider_account_id AND cpa.user_id = ccs.user_id
WHERE r.id = @id
  AND r.status = 'recovery_wait'
  AND r.recovery_wait_cause = 'codex_account_unavailable'
  AND r.codex_secret_id = @secret_id::uuid
  AND ccs.user_secret_id = r.codex_secret_id
  AND ccs.user_id = r.user_id
  AND r.codex_auth_mode = 'subscription'
  AND us.kind = 'codex_auth'
  AND ccs.status = 'linked'
  AND ccs.provider_account_id IS NOT NULL
  AND CASE WHEN pg_input_is_valid(r.codex_account_key, 'jsonb')
           THEN r.codex_account_key::jsonb
                = jsonb_build_array(cpa.provider_user_id, cpa.workspace_account_id)
           ELSE false END
  AND r.codex_account_key = @account_key::text
  AND cpa.credential_revision = r.codex_account_revision
  AND cpa.coord_state IN ('idle', 'committed')
  AND r.codex_material_revision = @old_material_revision::bigint
  AND ccs.material_revision = @new_material_revision::bigint
  AND @new_material_revision::bigint > @old_material_revision::bigint;

-- name: InsertCodexReadmitRunMessage :one
-- PRD #1590 D5: the run feed status line for a re-admission, written in the same transaction as
-- ReadmitRunCodexBinding (the caller holds the run row lock). A server-authored message on a
-- held run has no live claim, so it cannot use InsertRunMessage's worker fence: it appends at
-- the next free seq (past both runs.last_seq and the stored maximum) and advances
-- runs.last_seq in the same statement, so the worker that resumes the run at its next claim
-- starts past it and never collides with it. That does not cover a zombie: a worker of the
-- displaced flight that still holds an unreleased claim at the run's generation keeps its own
-- seq counter. If it appends at the seq this line took, its InsertRunMessage hits
-- ON CONFLICT (run_id, seq) DO NOTHING, reads as a benign duplicate, and that frame is lost. A
-- zombie frame committed before this statement's snapshot is part of MAX(seq), so this insert
-- takes the seq after it. Only a zombie insert at the same seq that this statement's snapshot
-- does not see (still in flight, or committed after the snapshot) makes this insert return no
-- row: ON CONFLICT waits for an in-flight one and does nothing once it commits. Fenced on the
-- hold. No row back (that seq collision, or the run left the hold) is pgx.ErrNoRows; the caller
-- rolls back and the run stays held for the next tick. The payload is built by the caller and
-- carries no token material.
WITH next AS (
    SELECT r.id,
           GREATEST(r.last_seq,
                    COALESCE((SELECT MAX(m.seq) FROM run_messages m WHERE m.run_id = r.id), 0)) + 1 AS seq
    FROM runs r
    WHERE r.id = @run_id
      AND r.status = 'recovery_wait' AND r.recovery_wait_cause = 'codex_account_unavailable'
),
ins AS (
    INSERT INTO run_messages (run_id, seq, kind, payload)
    SELECT next.id, next.seq, 'status', @payload::jsonb FROM next
    ON CONFLICT (run_id, seq) DO NOTHING
    RETURNING seq
),
bump AS (
    UPDATE runs SET last_seq = GREATEST(runs.last_seq, ins.seq)
    FROM ins
    WHERE runs.id = @run_id
    RETURNING runs.id
)
SELECT ins.seq FROM ins;

-- name: FailCodexAccountWaitRun :execrows
-- PRD #1590 D5: the terminal exit from a codex_account_unavailable hold, when the run's binding
-- can never be released again (its alias was deleted, or a linked alias now names a different
-- identity, credential revision, auth mode or kind). Fenced on status = 'recovery_wait' AND the
-- cause, so it can end only this hold (a cancel or a promotion wins). The SET list is
-- MarkRunFailedByID's field for field (including #1482's card-only move_pending_since) plus
-- the claim-capability revoke (already NULL on a hold; kept so every Codex exit revokes). It
-- touches no custody hold: like every failed run, the run retains custody for capture or
-- discard (ListReleasableCustodyHolds never qualifies a failed run without a ready capture).
WITH candidates AS MATERIALIZED (
    SELECT runs.id, runs.kind FROM runs
    WHERE runs.id = @id AND runs.status = 'recovery_wait' AND runs.recovery_wait_cause = 'codex_account_unavailable'
), parent_mapping AS MATERIALIZED (
    SELECT candidates.id AS run_id, parent.id AS parent_id
    FROM candidates
    LEFT JOIN cross_checks cc ON candidates.kind = 'cross_check'
        AND cc.checker_run_id = candidates.id
    LEFT JOIN runs parent ON parent.id = cc.lead_run_id
        AND parent.kind <> 'cross_check'
    WHERE candidates.kind = 'cross_check'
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
    UNION ALL
    SELECT candidates.id FROM candidates CROSS JOIN parent_lock_set locks
    WHERE candidates.kind <> 'cross_check'
)
UPDATE runs SET
    plan_cross_check_gate_reason = NULL,
    status = 'failed', status_since = now(), failure_reason = @failure_reason,
    fail_origin = @fail_origin,
    move_pending_since = CASE WHEN runs.issue_iid IS NOT NULL THEN now() END,
    finished_at = now(),
    milestones_in_progress = NULL, milestones_agents = NULL,
    pause_requested_at = NULL, pause_mode = NULL, pause_after_count = NULL,
    credential_switch_requested_at = NULL, credential_switch_generation = NULL,
    health = 'ok', health_reason = NULL, health_since = NULL,
    codex_cap_hash = NULL, codex_claim_epoch = runs.codex_claim_epoch + 1,
    updated_at = now()
WHERE runs.id = @id AND runs.status = 'recovery_wait' AND runs.recovery_wait_cause = 'codex_account_unavailable'
  AND runs.id IN (SELECT run_id FROM eligible_candidates);

-- name: ApplyRunCodexBinding :execrows
-- Dedicated switch writer; caller holds worker/run, both aliases and accounts.
UPDATE runs r SET codex_secret_id = @target_secret_id::uuid,
 codex_auth_mode = @auth_mode::text, codex_secret_label = sqlc.narg('label')::text,
 codex_material_revision = @material_revision::bigint,
 codex_account_key = sqlc.narg('account_key')::text,
 codex_account_revision = sqlc.narg('account_revision')::bigint,
 updated_at = now()
WHERE r.id = @id AND r.user_id = @user_id AND r.worker_id = @worker_id::uuid
 AND r.harness = 'codex' AND r.claim_released_at IS NULL
 AND r.status IN ('running','awaiting_approval','awaiting_input','awaiting_followup')
 AND r.claim_generation = @claim_generation::bigint
 AND r.credential_switch_requested_at IS NOT NULL
 AND r.credential_switch_generation = @claim_generation::bigint
 AND r.credential_switch_op_id = @op_id::uuid
 AND r.codex_secret_id IS NOT DISTINCT FROM sqlc.narg('old_secret_id')::uuid
 AND r.codex_auth_mode IS NOT DISTINCT FROM sqlc.narg('old_auth_mode')::text
 AND r.codex_material_revision IS NOT DISTINCT FROM sqlc.narg('old_material_revision')::bigint
 AND r.codex_account_key IS NOT DISTINCT FROM sqlc.narg('old_account_key')::text
 AND r.codex_account_revision IS NOT DISTINCT FROM sqlc.narg('old_account_revision')::bigint
 AND r.codex_claim_epoch = @old_claim_epoch::bigint
 AND r.codex_switch_target_secret_id = @target_secret_id::uuid
 AND r.codex_switch_target_generation = @claim_generation::bigint
 AND r.codex_switch_target_op_id = @op_id::uuid
 AND r.codex_switch_target_auth_mode = @auth_mode::text
 AND r.codex_switch_target_material_revision = @material_revision::bigint
 AND r.codex_switch_target_account_key IS NOT DISTINCT FROM sqlc.narg('account_key')::text
 AND r.codex_switch_target_account_revision IS NOT DISTINCT FROM sqlc.narg('account_revision')::bigint
 AND ((@auth_mode::text = 'api_key' AND sqlc.narg('account_key')::text IS NULL
       AND sqlc.narg('account_revision')::bigint IS NULL)
   OR (@auth_mode::text = 'subscription' AND sqlc.narg('account_key')::text IS NOT NULL
       AND sqlc.narg('account_revision')::bigint IS NOT NULL))
 AND EXISTS (SELECT 1 FROM workers w WHERE w.id = r.worker_id AND w.user_id = r.user_id
     AND w.snapshot_register_nonce = @register_nonce::text);

-- name: SetRunCodexClaimCapability :one
-- Mint (or rotate) the per-claim Codex capability (PRD #1147 M2): store the new hash and
-- bump the epoch so a prior capability is superseded. Guarded on worker_id — only the
-- CURRENTLY-OWNING worker may mint, so a worker that already lost the claim cannot mint a
-- fresh capability. RETURNING codex_claim_epoch hands back the PERSISTED post-bump epoch
-- so the caller wires the capability off the value actually stored, not a re-derived one;
-- a caller that no longer owns the run matches no row → pgx.ErrNoRows. The revocation half
-- fences every successful ClaimRun in runtime.sql: it clears the hash and bumps the
-- epoch atomically with claim_generation, including same-worker claims. This mint bumps
-- the epoch again. RequeueRunsOfStaleWorkers and SweepClaimedNeverStarted are provisional
-- same-generation requeues: they preserve hash and epoch for re-adoption, while queued
-- suspends all credential scopes (#2988 reversal of PRD #1147). Other revocations remain.
-- PRD #1147 F7 (defense-in-depth) extends the same revoke to the park/promote paths that
-- likewise leave a run without a live owner: RequeueClaimAssemblyExact (claimed→pool_wait hold),
-- PromotePoolWaitRun (pool_wait→queued), and PromoteLimitWaitRuns (limit_wait→queued).
-- SetRunLimitWait also revokes atomically at park: boundary reconciliation has already
-- persisted recovery material, and the parked flight must no longer spend credentials.
--
-- STATUS GUARD (PRD #1147): the mint is additionally gated on the run being in one of the
-- actively-claimed statuses ('claimed','running','awaiting_approval','awaiting_input',
-- 'awaiting_followup'). The authorization status map in codexauthz.go additionally
-- admits revoked parks; their hash and epoch deny credential operations. It EXCLUDES the non-executing states (queued/pool_wait and the terminals):
-- a queued run retains worker_id for affinity, including provisional requeues that preserve
-- hash and epoch, and would otherwise still match on worker_id and let the worker re-mint
-- a fresh capability while credential use is suspended. Closing this
-- requeue TOCTOU: a 0-row match now surfaces as pgx.ErrNoRows → errRunVanished in the caller,
-- which is the desired outcome.
--
-- GENERATION GUARD (PRD #1590): the mint is also fenced on @claim_generation, the claim
-- generation the caller's ClaimRun returned. worker_id + status alone cannot tell a stale
-- attempt from a live one when the SAME worker reclaims the run: an attempt at generation G
-- that paused before its mint, while the run was requeued and reclaimed by that worker as
-- G+1, would otherwise match, overwrite G+1's capability and bump the epoch, so G+1's
-- release barrier would see a superseded mint and drop its payload. The stale attempt now
-- matches 0 rows → pgx.ErrNoRows → errRunVanished, and G+1's capability stays live.
UPDATE runs
SET codex_cap_hash    = @hash,
    codex_claim_epoch = codex_claim_epoch + 1,
    updated_at        = now()
WHERE id = @id AND worker_id = @worker_id
  AND claim_generation = @claim_generation
  AND status IN (
      'claimed', 'running', 'awaiting_approval',
      'awaiting_input', 'awaiting_followup'
  )
RETURNING codex_claim_epoch;

-- name: AcquireCodexRefreshLease :execrows
-- CAS-acquire the refresh lease on a provider account (PRD #1147 M2): move it to
-- 'in_progress' under this operation with a lease deadline, but only from a state where
-- no live lease or quarantine blocks it ('idle' or a prior 'committed') AND the account is
-- STILL at the generation the caller intends to advance from (@from_generation). 0 rows
-- means a live lease or a quarantine already holds the account, OR the generation has
-- already moved — the caller must not proceed.
--
-- The generation guard (PRD #1147 M4) closes the stale-generation redundant-exchange
-- window: without it, a loser op that snapshotted an old generation could acquire the
-- freshly-idle lease AFTER a winner completed a full exchange→commit→reset cycle and then
-- perform a SECOND provider exchange with its now-stale refresh token (its commit would be
-- CAS-rejected, but the provider was already called twice — violating the "exactly ONE
-- rotation per stale-generation burst" invariant D5 and wasting a single-use rotating
-- refresh token). Requiring generation = @from_generation makes that loser's acquire fail
-- (0 rows), so the service re-reads, sees the account already advanced, and reconciles to
-- the committed token with NO provider call. Owner-scoped.
UPDATE codex_provider_account
SET coord_state        = 'in_progress',
    coord_operation_id = @op::uuid,
    lease_deadline     = @deadline::timestamptz,
    updated_at         = now()
WHERE id = @id AND user_id = @user_id AND coord_state IN ('idle', 'committed')
    AND generation = @from_generation::bigint;

-- name: QuarantineExpiredCodexLease :execrows
-- Reap an expired lease (PRD #1147 M2): an 'in_progress' account whose lease_deadline has
-- passed is moved to 'quarantined' so a survivor can reconcile it rather than steal a
-- possibly-still-live lease. 0 rows when the lease is not expired (or the account is not
-- in_progress). Owner-scoped.
UPDATE codex_provider_account
SET coord_state = 'quarantined', updated_at = now()
WHERE id = @id AND user_id = @user_id
  AND coord_state = 'in_progress' AND lease_deadline < @now::timestamptz;

-- name: CommitCodexRefresh :one
-- CAS-commit a completed refresh (PRD #1147 M2): advance the generation and install the
-- new sealed login ONLY IF the account is still at the generation the refresh started
-- from (@from_generation), which is what makes a lost/duplicate refresher's stale commit
-- a no-op. committed_generation records the generation this commit produced, and the
-- recovery slot is cleared (the commit succeeded, so there is nothing to roll back to).
-- The immutable identity tuple (provider_user_id/workspace_account_id) is deliberately
-- NOT touched. pgx.ErrNoRows means the CAS was lost — EITHER the generation moved OR this
-- operation no longer holds a live lease. The coord_state='in_progress' AND
-- coord_operation_id=@op guard is load-bearing (PRD #1147 M2, B6 §9): a lease that expired
-- and was moved to 'quarantined' must NOT be revivable into a commit by its presumed-dead
-- refresher — that would silently bypass the quarantine (clearing the recovery slot and
-- flipping quarantined→committed) exactly when the rotation outcome is ambiguous. Only the
-- operation that still owns the in_progress lease may commit. Owner-scoped.
UPDATE codex_provider_account
SET generation           = generation + 1,
    sealed_login         = @sealed,
    sealed_with          = @sealed_with::text,
    coord_state          = 'committed',
    committed_generation = generation + 1,
    coord_operation_id   = @op::uuid,
    recovery_sealed      = NULL,
    recovery_generation  = NULL,
    recovery_cause       = NULL,
    -- 00199's CHECK requires (recovery_sealed IS NULL) = (recovery_sealed_with IS NULL),
    -- so clearing the recovery blob MUST also clear its key discriminator or an account
    -- with a populated recovery slot would violate the CHECK (23514) on commit.
    recovery_sealed_with = NULL,
    -- PRD #1209 M1: a commit advances the generation with a verified new login, which is
    -- exactly the "the account is healthy again" signal a pending reauth flag waits for —
    -- so clear it (and its observation counters) in the SAME statement. Clearing it
    -- unconditionally keeps the 00239 coherence CHECK satisfied (reauth_required=false
    -- needs no counters) and is a no-op when no reauth was pending.
    reauth_required            = false,
    reauth_generation          = NULL,
    reauth_credential_revision = NULL,
    -- Issue #1594: the reason is only meaningful while the flag is raised (00248's CHECK),
    -- so it is cleared in the same statement as the flag.
    reauth_reason              = NULL,
    updated_at           = now()
WHERE id = @id AND user_id = @user_id AND generation = @from_generation::bigint
    AND coord_state = 'in_progress' AND coord_operation_id = @op::uuid
RETURNING generation, coord_state, committed_generation;

-- name: SetCodexRecoverySlot :execrows
-- Protect a previously-good login into the recovery slot and quarantine the account (PRD
-- #1147 M2): the commit-or-persistence-failure path preserves the material needed to roll
-- back and parks the account for reconciliation. Owner-scoped.
-- The caller supplies recovery_cause explicitly (NULL or 'vault_locked'); it is persisted
-- atomically with the protected slot and quarantine, without inferring a cause.
--
-- SECURITY HARDENING (PRD #1147 audit): operation-identity guard (coord_operation_id=@op)
-- across the in_progress/quarantined states. The identity guard is what prevents a
-- stale/foreign op from writing: a different op that committed sets coord_operation_id to
-- itself, and RefreshCodexAccountLogin nulls it, so a dead op matches 0 rows either way.
-- The generation guard is the second half of the fence: recovery material produced from
-- generation N must never be installed after the account moved to another generation,
-- even if a corrupt/intermediate state retained the old operation id.
-- Allowing coord_state IN ('in_progress','quarantined') lets the operation that owns the
-- lease protect its own material even after its lease expired and was reaped to
-- 'quarantined' (QuarantineExpiredCodexLease keeps coord_operation_id) — precisely the
-- commit-failure recovery path (handleCodexCommitFailure/codexRetainUnverifiedMaterial).
-- This does NOT weaken the identity guard: without the quarantined state the protect write
-- matched 0 rows after a mid-flight quarantine and silently dropped freshly-rotated
-- material. recovery_sealed_with records which key sealed the protected blob (PRD #1147
-- F14), so a later promotion can open it with the correct key even if the live sealed_login
-- has since migrated master→dek. (Callers in workersvc gain the @op param in a later unit.)
UPDATE codex_provider_account
SET recovery_sealed      = @sealed,
    recovery_generation  = @gen::bigint,
    recovery_sealed_with = @recovery_sealed_with,
    recovery_cause       = sqlc.narg('recovery_cause')::text,
    coord_state          = 'quarantined',
    updated_at           = now()
WHERE id = @id AND user_id = @user_id
    AND coord_operation_id = @op::uuid
    AND coord_state IN ('in_progress', 'quarantined')
    AND generation = @gen::bigint;

-- name: ResetCodexCoordIdle :execrows
-- Return a 'committed' account to 'idle' (PRD #1147 M2) once the committed token has been
-- distributed, clearing the operation id and lease deadline so the account is ready for
-- the next refresh cycle. Guarded on coord_state='committed' so it only ever advances a
-- settled account. Owner-scoped.
UPDATE codex_provider_account
SET coord_state        = 'idle',
    coord_operation_id = NULL,
    lease_deadline     = NULL,
    updated_at         = now()
WHERE id = @id AND user_id = @user_id AND coord_state = 'committed';

-- name: PromoteCodexRecovery :one
-- Install re-verified recovery material as the live login (SECURITY HARDENING, PRD
-- #1147 audit): the reconcile path's roll-forward for a quarantined account whose
-- recovery slot holds a known-good login. The caller opens and identity-verifies the
-- recovery blob, then re-seals it under the currently required key and passes that sealed
-- value here. This is what lets a vault-locked refresh use a temporary master-sealed
-- recovery envelope without promoting that envelope as a live credential: after unlock,
-- the live login is DEK-sealed before this CAS makes it authoritative.
--
-- Guarded on coord_state='quarantined' AND recovery_sealed IS NOT NULL AND
-- recovery_generation = @from_generation so ONLY a quarantined account carrying the
-- expected recovery generation is promoted, and the promotion is IDEMPOTENT: a second
-- call finds coord_state != 'quarantined' (already promoted to 'idle') and matches 0
-- rows → pgx.ErrNoRows, so a retried reconcile cannot double-advance the generation. A
-- wrong @from_generation (the recovery slot moved under the caller) likewise matches 0
-- rows. The audit flagged that without a dedicated roll-forward primitive the reconcile
-- path had no CAS-safe way to make the recovery material live.
--
-- @sealed/@sealed_with are one inseparable freshly-sealed pair. The recovery slot's own
-- discriminator remains the authority for opening the recovery input; it is cleared with
-- the slot after this replacement pair lands.
UPDATE codex_provider_account
SET sealed_login         = @sealed,
    sealed_with          = @sealed_with::text,
    generation           = generation + 1,
    committed_generation = generation + 1,
    coord_state          = 'idle',
    coord_operation_id   = NULL,
    lease_deadline       = NULL,
    recovery_sealed      = NULL,
    recovery_generation  = NULL,
    recovery_cause       = NULL,
    recovery_sealed_with = NULL,
    -- PRD #1209 M1: promoting recovery material installs a re-verified login and advances
    -- the generation, so any pending reauth flag is satisfied — clear it (and its
    -- observation counters) atomically, same as CommitCodexRefresh. Unconditional so the
    -- 00239 coherence CHECK holds and it is a no-op when no reauth was pending.
    reauth_required            = false,
    reauth_generation          = NULL,
    reauth_credential_revision = NULL,
    -- Issue #1594: the reason is only meaningful while the flag is raised (00248's CHECK),
    -- so it is cleared in the same statement as the flag.
    reauth_reason              = NULL,
    updated_at           = now()
WHERE id = @id AND user_id = @user_id
    AND coord_state = 'quarantined'
    AND recovery_sealed IS NOT NULL
    AND recovery_generation = @from_generation::bigint
RETURNING generation;

-- name: RefreshCodexAccountLogin :execrows
-- Install a freshly-sealed login on an account after a VERIFIED re-login (SECURITY
-- HARDENING, PRD #1147 audit): the recovery path when the recovery slot is empty or
-- untrusted and the service has re-authenticated the subscription out of band. It writes
-- the new sealed_login + sealed_with, advances the generation (and committed_generation)
-- so stale CAS writers lose, returns the account to 'idle', and clears the coordination +
-- recovery slots. Owner-scoped; 0 rows for a foreign account. Unlike PromoteCodexRecovery
-- this is a fresh install (new sealed_with may differ), so sealed_with IS written.
--
-- TWO ARMS (PRD #1209 M1), both requiring generation = @from_generation (the CAS the
-- quarantined arm always had — a stale writer loses rather than clobbering a
-- freshly-promoted login):
--   * QUARANTINED arm (coord_state='quarantined') — unchanged behaviour from #1147: the
--     out-of-band re-login recovery for a quarantined account. It ALSO clears the reauth
--     columns now (see the SET list), which is a no-op when none were set.
--   * REAUTH arm (reauth_required=true AND coord_state IN ('idle','committed') AND
--     recovery_sealed IS NULL AND reauth_generation=generation AND
--     reauth_credential_revision=credential_revision) — PRD #1209 M1: a re-login that
--     clears a pending reauth flag on an account that is NOT quarantined. It is fenced on
--     the account still being at the (generation, credential_revision) the reauth was
--     raised against (reauth_generation/revision = the live values), so a re-login racing
--     a concurrent generation advance matches 0 rows. recovery_sealed IS NULL keeps this
--     arm off the recovery path (a populated slot is the quarantined arm's / promotion's
--     concern). 0 rows means the account moved under the caller (generation advanced, no
--     longer quarantined, or the reauth window closed) → the caller must reject before
--     linking.
UPDATE codex_provider_account
SET sealed_login         = @sealed,
    sealed_with          = @sealed_with::text,
    generation           = generation + 1,
    committed_generation = generation + 1,
    coord_state          = 'idle',
    coord_operation_id   = NULL,
    lease_deadline       = NULL,
    recovery_sealed      = NULL,
    recovery_generation  = NULL,
    -- 00199's CHECK requires (recovery_sealed IS NULL) = (recovery_sealed_with IS NULL),
    -- so clearing the recovery blob MUST also clear its key discriminator or an account
    -- with a populated recovery slot (e.g. a quarantine re-login) would violate the
    -- CHECK (23514) on this install.
    recovery_sealed_with = NULL,
    recovery_cause       = NULL,
    -- PRD #1209 M1: a verified re-login clears any pending reauth flag atomically with the
    -- generation advance. Unconditional so the 00239 coherence CHECK holds; a no-op on the
    -- quarantined arm when no reauth was pending.
    reauth_required            = false,
    reauth_generation          = NULL,
    reauth_credential_revision = NULL,
    -- Issue #1594: the reason is only meaningful while the flag is raised (00248's CHECK),
    -- so it is cleared in the same statement as the flag.
    reauth_reason              = NULL,
    updated_at           = now()
WHERE id = @id AND user_id = @user_id
    AND generation = @from_generation::bigint
    AND (
        coord_state = 'quarantined'
        OR (
            reauth_required = true
            AND coord_state IN ('idle', 'committed')
            AND recovery_sealed IS NULL
            AND reauth_generation = generation
            AND reauth_credential_revision = credential_revision
        )
    );

-- name: MarkCodexReauthRequired :execrows
-- Raise the "this account's login needs re-authentication" flag (PRD #1209 M1): the poll
-- path sets it when a rate-limit poll fails because the subscription must re-login. It
-- records the (generation, credential_revision) the flag was raised against so a later
-- verified install (CommitCodexRefresh / PromoteCodexRecovery / the reauth arm of
-- RefreshCodexAccountLogin) can clear it atomically with the generation advance.
--
-- FENCED so the flag only lands on a SETTLED account that is STILL at the observed
-- counters: coord_state IN ('idle','committed') keeps it off an in-flight refresh
-- ('in_progress') and off a quarantined account (whose reconcile path owns the reauth
-- state; the one other place a reauth flag is raised is the rejection primitive,
-- ApplyCodexRejectionQuarantine via store.QuarantineRejectedCodexRefresh, which raises it
-- ON a quarantined account with reauth_reason='provider_rejected'); recovery_sealed IS NULL keeps it off an account carrying protected material; and
-- generation=@observed_generation AND credential_revision=@observed_credential_revision
-- make a stale poll (whose account moved between observation and this write) match 0 rows,
-- so the flag can never describe a superseded generation. :execrows — 0 rows means the
-- account moved or is not in a flaggable state, and the caller discards.
UPDATE codex_provider_account
SET reauth_required            = true,
    reauth_generation          = @observed_generation::bigint,
    reauth_credential_revision = @observed_credential_revision::bigint,
    -- Issue #1594: the poll path records no reason (00248's closed set names only the
    -- provider-rejection path), so it sets the reason NULL explicitly.
    reauth_reason              = NULL,
    updated_at                 = now()
WHERE id = @id AND user_id = @user_id
    AND coord_state IN ('idle', 'committed')
    AND recovery_sealed IS NULL
    AND generation = @observed_generation::bigint
    AND credential_revision = @observed_credential_revision::bigint;

-- name: QuarantineCodexAccount :execrows
-- Quarantine an in-progress account WITHOUT writing recovery material (SECURITY
-- HARDENING, PRD #1147 audit): the identity-mismatch path parks the account when the
-- provider returned a login for a DIFFERENT identity tuple than expected, so there is no
-- trustworthy prior-good login to protect into the recovery slot (that is
-- SetCodexRecoverySlot's job on the ordinary failure path). Guarded on
-- coord_state='in_progress' AND coord_operation_id=@op so only the operation that still
-- holds the live lease may quarantine it — a presumed-dead or wrong operation matches 0
-- rows and cannot flip a settled account into quarantine. Owner-scoped.
UPDATE codex_provider_account
SET coord_state = 'quarantined', updated_at = now()
WHERE id = @id AND user_id = @user_id
    AND coord_state = 'in_progress' AND coord_operation_id = @op::uuid;

-- name: LockCodexAccountForRejection :one
-- Step 1 of the provider-rejection primitive (issue #1594, store.QuarantineRejectedCodexRefresh):
-- row-lock the account the rejected refresh was running against, ONLY IF it is still held by
-- the rejecting operation (@op) at the generation the refresh started from. The account row is
-- locked first, then the intent (LockRotatingCodexRefreshIntent); see
-- store.QuarantineRejectedCodexRefresh for why no lock cycle forms with the other writers of
-- these two tables. pgx.ErrNoRows means the fence did not hold and the caller applies nothing.
--
-- coord_state IN ('in_progress','quarantined'): the quarantined arm exists because a survivor
-- reap (QuarantineExpiredCodexLease, which keeps coord_operation_id) may land between the
-- provider's 401 and this transaction; the operation still owns the account and its
-- rejection must still be recorded. recovery_sealed IS NULL is a fence: a protected recovery
-- slot is never overwritten, and re-login-required is only raised when none exists (a slot
-- is the reconcile/promotion path's concern). Owner-scoped. Writes no recovery column.
SELECT id FROM codex_provider_account
WHERE id = @id AND user_id = @user_id
    AND coord_state IN ('in_progress', 'quarantined')
    AND coord_operation_id = @op::uuid
    AND generation = @from_generation::bigint
    AND recovery_sealed IS NULL
FOR UPDATE;

-- name: LockRotatingCodexRefreshIntent :one
-- Step 2 of provider rejection and the final row lock for refresh-reuse admission:
-- lock the operation's intent ONLY IF it is still 'rotating' from the same generation
-- on the same account. Taken AFTER the account lock in both paths. pgx.ErrNoRows means the
-- intent already moved (committed/reconciled/unrecoverable) and the caller applies nothing.
-- Owner-scoped.
SELECT operation_id FROM codex_refresh_intent
WHERE operation_id = @op::uuid AND user_id = @user_id
    AND provider_account_id = @provider_account_id
    AND from_generation = @from_generation::bigint
    AND state = 'rotating'
FOR UPDATE;

-- name: ApplyCodexRejectionQuarantine :execrows
-- Step 3 of the provider-rejection primitive (issue #1594): the provider rejected the refresh
-- material with an allowlisted OAuth code, so the account is quarantined AND flagged
-- re-login-required with reason 'provider_rejected', recording the (generation,
-- credential_revision) the flag was raised against (00239's coherence CHECK; the reauth arm /
-- quarantined arm of RefreshCodexAccountLogin clears it). The WHERE repeats
-- LockCodexAccountForRejection's fence verbatim (same quarantined-arm and recovery_sealed IS
-- NULL rationale), so the caller requires exactly 1 row. coord_operation_id is kept so the
-- operation's identity survives on the quarantined row. Writes no recovery column.
-- Owner-scoped.
UPDATE codex_provider_account
SET coord_state                = 'quarantined',
    reauth_required            = true,
    reauth_generation          = generation,
    reauth_credential_revision = credential_revision,
    reauth_reason              = 'provider_rejected',
    updated_at                 = now()
WHERE id = @id AND user_id = @user_id
    AND coord_state IN ('in_progress', 'quarantined')
    AND coord_operation_id = @op::uuid
    AND generation = @from_generation::bigint
    AND recovery_sealed IS NULL;

-- name: MarkCodexRejectionIntentUnrecoverable :execrows
-- Step 4 of the provider-rejection primitive (issue #1594): the rejected rotation can never
-- complete, so its intent moves 'rotating' → 'unrecoverable'. The WHERE repeats
-- LockRotatingCodexRefreshIntent's fence verbatim, so the caller requires exactly 1 row.
-- Owner-scoped.
UPDATE codex_refresh_intent
SET state = 'unrecoverable', updated_at = now()
WHERE operation_id = @op::uuid AND user_id = @user_id
    AND provider_account_id = @provider_account_id
    AND from_generation = @from_generation::bigint
    AND state = 'rotating';

-- name: InsertCodexRefreshIntent :one
-- Record the durable pre-rotation intent (PRD #1147 M2) before touching the provider. The
-- operation_id PK makes a duplicate insert of the same operation fail (23505), so
-- idempotence is enforced by the service reading the existing intent first rather than by
-- blind retry. Born 'rotating'. Owner-scoped via the composite FK to the account.
INSERT INTO codex_refresh_intent (operation_id, user_id, provider_account_id, from_generation, state)
VALUES (@operation_id, @user_id, @provider_account_id, @from_generation::bigint, 'rotating')
RETURNING *;

-- name: GetCodexRefreshIntent :one
-- Fetch one intent by operation id (PRD #1147 M2), owner-scoped so a foreign operation id
-- reads no row. pgx.ErrNoRows means no such intent for this user.
SELECT * FROM codex_refresh_intent
WHERE operation_id = @operation_id AND user_id = @user_id;

-- name: HasCodexVaultLockRecoveryEvidence :one
-- Deferral evidence only: never opens material or authorizes a credential release.
-- Account and intent are read in one snapshot, fenced to this operation and generation.
SELECT EXISTS (
    SELECT 1
    FROM codex_provider_account a
    JOIN codex_refresh_intent i
      ON i.user_id = a.user_id AND i.provider_account_id = a.id
    WHERE a.user_id = @user_id AND a.id = @account_id
      AND a.coord_state = 'quarantined'
      AND a.coord_operation_id = @operation_id::uuid
      AND a.recovery_cause = 'vault_locked'
      AND a.recovery_sealed IS NOT NULL
      AND a.recovery_sealed_with IS NOT NULL
      AND a.recovery_generation = @observed_generation::bigint
      AND a.generation = @observed_generation::bigint
      AND NOT a.reauth_required
      AND i.operation_id = @operation_id::uuid
      AND i.from_generation = @observed_generation::bigint
      AND i.state IN ('rotating', 'reconciled')
) AS eligible;

-- name: SetCodexRefreshIntentState :execrows
-- Advance an intent's state (PRD #1147 M2) as the service drives the rotation state
-- machine ('rotating' → 'committed'/'unrecoverable'/'reconciled'). Owner-scoped; 0 rows
-- for a foreign or missing operation.
UPDATE codex_refresh_intent
SET state = @state, updated_at = now()
WHERE operation_id = @operation_id AND user_id = @user_id;

-- name: SetCodexRefreshIntentStateFenced :execrows
-- Fenced survivor intent-state write (issue #1532, race 2): the reconcile pass decides a
-- terminal state from a snapshot that can be stale (the durable intent is inserted BEFORE the
-- lease, so the survivor can pick an account up mid-window). Only advance the intent when it is
-- still 'rotating' AND the account is still at the generation the verdict was computed from AND
-- the account is NOT a live in-progress lease-holder of THIS intent's op — so a concurrently
-- committed intent, a generation that advanced under us, or a genuinely live in-flight op is
-- never overwritten. Owner-scoped; original owning-op writes use
-- SetCodexRefreshIntentState, while admitted reuse has its own terminal fence.
-- 0 rows means the guard rejected the stale write.
-- Lock the account before the intent, serializing restore/lease changes with resolution.
WITH locked_account AS MATERIALIZED (
    SELECT a.* FROM codex_provider_account a
    WHERE a.user_id = sqlc.arg('user_id') AND a.id = (
        SELECT i.provider_account_id FROM codex_refresh_intent i
        WHERE i.operation_id = sqlc.arg('operation_id') AND i.user_id = sqlc.arg('user_id')
    )
    FOR UPDATE
)
UPDATE codex_refresh_intent cri
SET state = sqlc.arg('state')::text, updated_at = now()
WHERE cri.operation_id = sqlc.arg('operation_id') AND cri.user_id = sqlc.arg('user_id')
  AND cri.state = 'rotating'
  AND EXISTS (
      SELECT 1 FROM locked_account cpa
      WHERE cpa.id = cri.provider_account_id AND cpa.user_id = cri.user_id
        AND cpa.generation = sqlc.arg('expected_generation')::bigint
        AND (
            cri.provider_error_at IS NULL
            OR (
                sqlc.arg('state')::text = 'reconciled'
                AND (cpa.generation > cri.from_generation
                     OR (cpa.recovery_sealed IS NOT NULL
                         AND cpa.recovery_generation = cpa.generation
                         AND cpa.generation = cri.from_generation))
            )
            OR (
                sqlc.arg('state')::text = 'unrecoverable'
                AND cpa.generation = cri.from_generation
                AND NOT (cpa.recovery_sealed IS NOT NULL
                         AND cpa.recovery_generation = cpa.generation)
                AND NOT (
                    (cri.reuse_attempted_at IS NULL
                     AND cri.created_at > now() - interval '30 minutes')
                    OR (cri.reuse_attempted_at IS NOT NULL
                        AND cri.reuse_attempted_at > now() - (sqlc.arg('reuse_in_flight_microseconds')::bigint * interval '1 microsecond'))
                )
            )
        )
        AND NOT (cpa.coord_state = 'in_progress'
                 AND cpa.coord_operation_id = cri.operation_id
                 AND cpa.lease_deadline IS NOT NULL
                 AND cpa.lease_deadline > now())
  );

-- name: SetCodexRefreshReuseUnrecoverable :execrows
-- Only the admitted survivor may terminate its still-current rotating retry.
-- Lock account before intent, as admission, rejection and resolution do. An owner
-- restore, a reconciled intent or surviving recovery material wins over a late error.
WITH locked_account AS MATERIALIZED (
    SELECT a.* FROM codex_provider_account a
    WHERE a.id = sqlc.arg('account_id') AND a.user_id = sqlc.arg('user_id')
    FOR UPDATE
)
UPDATE codex_refresh_intent i
SET state = 'unrecoverable', updated_at = now()
WHERE i.operation_id = sqlc.arg('operation_id') AND i.user_id = sqlc.arg('user_id')
  AND i.provider_account_id = sqlc.arg('account_id')
  AND i.from_generation = sqlc.arg('from_generation')::bigint
  AND i.state = 'rotating' AND i.provider_error_at IS NOT NULL
  AND i.reuse_attempted_at IS NOT NULL
  AND EXISTS (
      SELECT 1 FROM locked_account a
      WHERE a.id = i.provider_account_id AND a.user_id = i.user_id
        AND a.coord_state = 'quarantined' AND a.coord_operation_id = i.operation_id
        AND a.generation = i.from_generation AND a.recovery_sealed IS NULL
        AND NOT a.reauth_required
  );

-- name: RecordCodexRefreshProviderError :execrows
-- Last write of an ambiguous provider exchange. No retry is consumed here.
UPDATE codex_refresh_intent i
SET provider_error_at = now(), updated_at = now()
WHERE i.operation_id = @operation_id AND i.user_id = @user_id
  AND i.provider_account_id = @account_id AND i.from_generation = @from_generation::bigint
  AND i.state = 'rotating' AND i.provider_error_at IS NULL AND i.reuse_attempted_at IS NULL
  AND EXISTS (
      SELECT 1 FROM codex_provider_account a
      WHERE a.id = i.provider_account_id AND a.user_id = i.user_id
        AND a.generation = i.from_generation AND a.coord_operation_id = i.operation_id
  );

-- name: LockCodexRefreshReuseAccount :one
-- Called only after LockSecretMutation, before locking/updating an intent.
SELECT * FROM codex_provider_account
WHERE id = @account_id AND user_id = @user_id
FOR UPDATE;

-- name: ConsumeCodexRefreshReuse :execrows
-- User mutation, account and intent locks are held by AdmitCodexRefreshReuse.
-- admitted_at is LeaseClockNow's fresh DB instant sampled AFTER all those locks,
-- not transaction-start now(): lock waits must not extend eligibility or backdate reuse.
UPDATE codex_refresh_intent i
SET reuse_attempted_at = sqlc.arg('admitted_at')::timestamptz,
    updated_at = sqlc.arg('admitted_at')::timestamptz
WHERE i.operation_id = @operation_id AND i.user_id = @user_id
  AND i.provider_account_id = @account_id AND i.from_generation = @from_generation::bigint
  AND i.state = 'rotating' AND i.provider_error_at IS NOT NULL
  AND i.reuse_attempted_at IS NULL AND i.created_at > sqlc.arg('admitted_at')::timestamptz - interval '30 minutes'
  AND EXISTS (
      SELECT 1 FROM codex_provider_account a
      WHERE a.id = i.provider_account_id AND a.user_id = i.user_id
        AND a.coord_state = 'quarantined' AND a.coord_operation_id = i.operation_id
        AND a.generation = i.from_generation AND a.recovery_sealed IS NULL
        AND NOT a.reauth_required
        AND EXISTS (
            SELECT 1 FROM codex_credential_state s
            JOIN user_secrets us ON us.id = s.user_secret_id AND us.user_id = s.user_id
            WHERE s.user_id = a.user_id AND s.provider_account_id = a.id
              AND s.status = 'linked' AND us.disabled_at IS NULL
        )
  );

-- name: ListUnresolvedCodexRefreshIntents :many
-- The recovery scan (PRD #1147 M2): every still-'rotating' intent for an account, which a
-- survivor reconciles against the account's actual generation. Owner-scoped; backed by
-- the partial index idx_codex_refresh_intent_unresolved (00201).
SELECT * FROM codex_refresh_intent
WHERE user_id = @user_id AND provider_account_id = @provider_account_id AND state = 'rotating';

-- name: ListUnresolvedCodexRefreshAccounts :many
-- The always-on survivor scan's candidate set (issue #1532): every codex_provider_account a
-- survivor pass must reconcile — an 'in_progress' account whose lease_deadline has passed (the
-- wedge), OR any account carrying a still-'rotating' refresh intent that is NOT the live,
-- non-expired lease-holder (an orphaned intent from a crashed op), OR any quarantined account
-- still holding un-promoted recovery material at the current generation (issue #1532, race 1):
-- a promotion that DEFERRED transiently (vault locked, incomplete/absent identity, nil seam, or
-- a transient discovery error) drove its intents terminal and so is no longer surfaced by the
-- rotating-intent arm — this arm re-lists it every tick until promotion succeeds (advances the
-- generation and clears the slot → no longer matches) or a verified mismatch clears the slot.
-- The arm mirrors ReconcileUnresolvedCodexRefresh's promotion precondition exactly. Each
-- (id, user_id) is fed one-by-one to ReconcileUnresolvedCodexRefresh, the per-account
-- reap→quarantine→resolve state machine. NOT owner-scoped at the account level: this is a
-- service-owned global sweep, not a user request. The correlated intent subquery IS owner-scoped
-- so it rides the (user_id, provider_account_id) leading key of idx_codex_refresh_intent_unresolved.
--
-- PRD #1732 D6/D7: only arm (c) — recovery PROMOTION, which re-verifies the recovery
-- material with an upstream identity call — is gated on the account having an ENABLED linked
-- alias (no enabled alias, no background recovery). Arms (a) and (b) are NOT gated: reaping
-- an expired lease and resolving an orphaned rotating intent are local, durable
-- reconciliation of a refresh that already started (possibly after the single-use refresh
-- token was spent), and D7 forbids interrupting that. A deferred promotion loses nothing: the
-- material stays protected in the slot, and re-enabling an alias lets the next pass (or the
-- re-enable poke) promote it.
SELECT cpa.id, cpa.user_id
FROM codex_provider_account cpa
WHERE (cpa.coord_state = 'in_progress' AND cpa.lease_deadline < @now::timestamptz)
   OR (
        EXISTS (
            SELECT 1 FROM codex_refresh_intent cri
            WHERE cri.user_id = cpa.user_id
              AND cri.provider_account_id = cpa.id
              AND cri.state = 'rotating'
        )
        AND NOT (cpa.coord_state = 'in_progress'
                 AND cpa.lease_deadline IS NOT NULL
                 AND cpa.lease_deadline >= @now::timestamptz)
   )
   OR (cpa.coord_state = 'quarantined'
       AND cpa.recovery_sealed IS NOT NULL
       AND cpa.recovery_generation = cpa.generation
       AND EXISTS (
           SELECT 1 FROM codex_credential_state s
           JOIN user_secrets us ON us.id = s.user_secret_id AND us.user_id = s.user_id
           WHERE s.user_id = cpa.user_id AND s.provider_account_id = cpa.id
             AND s.status = 'linked' AND us.disabled_at IS NULL
       ));

-- name: ClearMismatchedCodexRecoveryAndMarkIntents :one
-- Clear a VERIFIED-MISMATCH recovery slot AND correct its optimistically-reconciled intents in
-- ONE atomic data-modifying-CTE statement (issue #1532, race 1). The promotion path proved (via
-- a full-network DiscoverIdentity) that the protected material belongs to a DIFFERENT account, so
-- it is safe to drop — and dropping it is what makes the always-on retry TERMINATE, because
-- ListUnresolvedCodexRefreshAccounts's arm (c) stops selecting an account once its recovery slot
-- is empty. This folds the former two autocommitted writes (ClearMismatchedCodexRecoverySlot then
-- MarkCodexRecoveryMismatchIntents) into a single statement: it closes the crash-between-writes
-- window in which a durable half-applied state — the slot cleared (so arm (c) drops the account)
-- while the intents stayed 'reconciled' — could survive, unrepairable by any later sweep.
--
-- `cleared` preserves the generation-CAS fence unchanged (coord_state = 'quarantined' AND
-- recovery_generation = @from_generation), so a concurrent re-link/promotion that already advanced
-- the account under us matches no row and clobbers no freshly-promoted material. `marked` runs its
-- intent correction ONLY when the fence HELD: its predicate joins on
-- provider_account_id = (SELECT id FROM cleared), and that subselect is NULL when `cleared` matched
-- no row, so a lost CAS touches no intents and the account stays a survivor retry candidate for a
-- later pass (nothing half-applied). It flips exactly the intents the reconcile main loop
-- OPTIMISTICALLY reconciled off the (now-untrusted) recovery copy — those still 'reconciled' at
-- from_generation == the recovery generation — to 'unrecoverable'; an intent reconciled because the
-- account's generation independently ADVANCED past its from_generation is at a LOWER from_generation
-- and is excluded automatically (this path runs only with recovery_generation == generation).
--
-- Owner-scoped. The recovery blob, generation, key discriminator and cause are cleared
-- together so the recovery-slot CHECKs in 00199 and 00293 stay satisfied.
-- Postgres evaluates the data-modifying CTEs against ONE snapshot, communicating only
-- via RETURNING, so `marked`'s (SELECT id FROM cleared) sees exactly `cleared`'s result within the
-- same statement. Returns (cleared, marked) counts: cleared == 0 means the account moved under the
-- caller and nothing — slot or intents — was touched.
WITH cleared AS (
    UPDATE codex_provider_account
    SET recovery_sealed = NULL, recovery_generation = NULL, recovery_sealed_with = NULL,
        recovery_cause = NULL, updated_at = now()
    WHERE codex_provider_account.id = @id AND codex_provider_account.user_id = @user_id
      AND codex_provider_account.coord_state = 'quarantined'
      AND codex_provider_account.recovery_generation = @from_generation::bigint
    RETURNING codex_provider_account.id
),
marked AS (
    UPDATE codex_refresh_intent
    SET state = 'unrecoverable', updated_at = now()
    WHERE codex_refresh_intent.user_id = @user_id
      AND codex_refresh_intent.provider_account_id = (SELECT cleared.id FROM cleared)
      AND codex_refresh_intent.from_generation = @from_generation::bigint
      AND codex_refresh_intent.state = 'reconciled'
    RETURNING codex_refresh_intent.operation_id
)
SELECT (SELECT count(*) FROM cleared)::bigint AS cleared,
       (SELECT count(*) FROM marked)::bigint  AS marked;

-- name: ListCodexAccountActionInputs :many
-- PRD #1590 D6: the read-time inputs of the derived codex_account_action, batched over one
-- page of run ids. A plain read with no locks: the action is display-only, never persisted,
-- and the promoter re-decides every run under its own locks. Only runs still held on
-- codex_account_unavailable come back, so a run that left the hold since the page read gets
-- no row (and no action). Every join is LEFT and owner-scoped (the joined alias, state and
-- account rows must belong to the run's own user): a deleted alias (codex_secret_id NULL),
-- a missing state row, and an alias linked to no account each come back with NULL columns
-- instead of dropping the run. The account is the alias's CURRENTLY linked one, the same join
-- as GetRunCodexAuthContext. The recovery slot is reduced to one boolean (material present at
-- the account's current generation, the survivor pass's promotion test), so no sealed
-- material leaves the database on this path. The label is the run's OWN snapshot
-- (runs.codex_secret_label), never the alias row's current label.
SELECT
    r.id,
    r.codex_secret_id,
    r.codex_auth_mode,
    r.codex_account_key,
    r.codex_material_revision,
    r.codex_account_revision,
    r.codex_secret_label,
    r.status,
    us.kind                 AS bound_kind,
    ccs.status              AS alias_status,
    ccs.material_revision   AS current_material_revision,
    ccs.provider_account_id AS alias_provider_account_id,
    cpa.id                  AS account_id,
    cpa.credential_revision AS current_credential_revision,
    cpa.provider_user_id,
    cpa.workspace_account_id,
    cpa.coord_state         AS current_coord_state,
    COALESCE(length(cpa.recovery_sealed) > 0
             AND cpa.recovery_generation = cpa.generation, false)::boolean AS recovery_at_generation,
    cpa.lease_deadline,
    cpa.reauth_required,
    EXISTS (
        SELECT 1 FROM codex_refresh_intent cri
        WHERE cri.user_id = cpa.user_id AND cri.provider_account_id = cpa.id
          AND cri.state = 'rotating' AND cri.provider_error_at IS NOT NULL
          AND cri.operation_id = cpa.coord_operation_id
          AND cri.from_generation = cpa.generation
          AND cpa.coord_state = 'quarantined' AND cpa.recovery_sealed IS NULL
          AND NOT cpa.reauth_required
          AND (
              (cri.reuse_attempted_at IS NULL
               AND cri.created_at > now() - interval '30 minutes'
               AND EXISTS (
                   SELECT 1 FROM codex_credential_state s
                   JOIN user_secrets enabled_alias
                     ON enabled_alias.id = s.user_secret_id AND enabled_alias.user_id = s.user_id
                   WHERE s.user_id = cpa.user_id AND s.provider_account_id = cpa.id
                     AND s.status = 'linked' AND enabled_alias.disabled_at IS NULL
               ))
              OR (cri.reuse_attempted_at IS NOT NULL
                  AND cri.reuse_attempted_at > now() - (sqlc.arg('reuse_in_flight_microseconds')::bigint * interval '1 microsecond'))
          )
    )::boolean AS retry_pending
FROM runs r
LEFT JOIN user_secrets us
    ON us.id = r.codex_secret_id AND us.user_id = r.user_id
LEFT JOIN codex_credential_state ccs
    ON ccs.user_secret_id = r.codex_secret_id AND ccs.user_id = r.user_id
LEFT JOIN codex_provider_account cpa
    ON cpa.id = ccs.provider_account_id AND cpa.user_id = r.user_id
WHERE r.id = ANY(@run_ids::uuid[])
  AND r.status = 'recovery_wait'
  AND r.recovery_wait_cause = 'codex_account_unavailable';


-- name: LockCodexAccountForUpdateNowait :one
-- Refresh admission serializes with switch apply before creating its intent.
SELECT id FROM codex_provider_account
WHERE id = @id AND user_id = @user_id
FOR UPDATE NOWAIT;

-- name: LockUnresolvedCodexSwitchIntents :many
SELECT * FROM codex_refresh_intent
WHERE user_id = @user_id AND provider_account_id = @provider_account_id
  AND state = 'rotating'
ORDER BY operation_id LIMIT 1
FOR SHARE NOWAIT;
