-- Chat runs (PRD #39) --------------------------------------------------------

-- name: CreateChatRun :one
-- Queue a chat run (Decision 1/2) AND seed its first message as a follow_up input in
-- ONE statement. repo_id/issue_iid/branch stay NULL (kind='chat', runs_kind_shape).
-- issue_title carries the derived conversation title (so the run-view header stays
-- populated) and issue_description keeps the raw first message as the run's durable,
-- self-contained copy. The DELIVERY of that first message to the worker is the seeded
-- run_user_inputs follow_up row — NOT a special claim field — so the worker's single
-- input-consumption path handles the initial prompt exactly like every later turn and
-- emits the user_message run_message uniformly (pinned M4 contract). The seed also
-- means CountChatFollowUps counts the initial prompt as turn 1 under CHAT_MAX_TURNS.
-- A data-modifying CTE runs the two inserts atomically (the CreateStopVerdictInput
-- precedent), so a chat can never exist without its first message. The run id is
-- caller-supplied so the runs INSERT stays the OUTER statement (RETURNING * → the
-- Run model, not a synthetic CTE row); the FK from the seeded input to the run holds
-- because both rows land in the same statement (immediate FK checked at statement end).
WITH seed AS (
    INSERT INTO run_user_inputs (run_id, kind, body)
    VALUES (@run_id, 'follow_up', @issue_description)
)
-- harness (PRD #1332 M5A / D2): SQL literal 'claude', not a param. A chat run never folds
-- run_usage (the fold skips kind='chat'), but every production INSERT INTO runs writes the
-- harness explicitly anyway, so the DEFAULT can never mask an omitted origin.
-- model_provider_* (PRD #4320 M4), class FRESH-RESOLVE: the owner's Claude source frozen by the chat create transaction (workersvc.CreateChatRun).
INSERT INTO runs (id, user_id, kind, issue_title, issue_description, title, trigger_source, harness, model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
VALUES (@run_id, @user_id, 'chat', @issue_title, @issue_description, @title, 'chat', 'claude', sqlc.narg('model_provider_id')::uuid, sqlc.narg('model_provider_revision')::int, sqlc.narg('model_provider_key_mode')::text, sqlc.narg('model_provider_key_secret_id')::uuid, sqlc.narg('model_provider_key_rev')::bigint)
RETURNING *;

-- name: CreateChatContinueRun :one
-- Continue an ended conversation (Decision 11): a NEW queued chat run carrying
-- resume_of_run_id → the ended run, and worker_id pre-set to the ended run's worker
-- for resume affinity (the claim's affinity ordering prefers the worker whose disk
-- still holds the SDK session). issue_description is empty — a Continue seeds no new
-- prompt; the worker resumes the prior session and parks awaiting the next message.
-- harness (PRD #1332 M5A / D2): SQL literal 'claude', not a param — a Claude production origin.
WITH affinity AS MATERIALIZED (
 SELECT * FROM workers WHERE workers.id = sqlc.narg('worker_id')::uuid FOR UPDATE
)
-- model_provider_* (PRD #4320 M4), class INHERITED: copied verbatim from the ended chat run (workersvc.ContinueChat), never the owner's current source.
INSERT INTO runs (user_id, kind, issue_title, issue_description, title, resume_of_run_id, worker_id, trigger_source, harness, model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
VALUES (@user_id, 'chat', @issue_title, '', @title, @resume_of_run_id, (SELECT affinity.id FROM affinity WHERE fn_worker_accepts_new_intake(affinity)), 'resume', 'claude', sqlc.narg('model_provider_id')::uuid, sqlc.narg('model_provider_revision')::int, sqlc.narg('model_provider_key_mode')::text, sqlc.narg('model_provider_key_secret_id')::uuid, sqlc.narg('model_provider_key_rev')::bigint)
RETURNING *;

-- name: ListChatRunsForUser :many
-- The user's chat conversations for the Chat page's conversation list, ordered by
-- LAST ACTIVITY (the list renders and sorts on it). Each row carries turn_count (the
-- persisted follow_up inputs, i.e. user turns incl. the seeded first message) and
-- last_message_at (the newest run_message time, NULL until the worker emits one) via
-- scalar subqueries — no repo join (a chat has no repo). A conversation with no
-- messages yet falls back to its created_at for ordering, so a just-created chat
-- still sorts to the top. Wrapped in a subselect so the ORDER BY can reference the
-- computed last_message_at.
SELECT * FROM (
    SELECT r.id, r.title, r.status, r.resume_of_run_id, r.created_at, r.updated_at,
           (SELECT count(*) FROM run_user_inputs i WHERE i.run_id = r.id AND i.kind = 'follow_up') AS turn_count,
           (SELECT max(m.created_at) FROM run_messages m WHERE m.run_id = r.id)::timestamptz AS last_message_at
    FROM runs r
    WHERE r.user_id = @user_id AND r.kind = 'chat'
) chat
ORDER BY COALESCE(chat.last_message_at, chat.created_at) DESC
LIMIT 200;

-- name: GetLiveChatForUser :one
-- The user's newest NON-TERMINAL chat run (PRD #191 M2, Decision 3). A second
-- top-level Slack DM while a chat is already live is refused with a threaded pointer
-- rather than minting a second run that would queue behind a conversation that will
-- not idle out for over an hour (WORKER_CHAT_SESSIONS=1). Terminal statuses
-- (completed/failed/cancelled) do not count; ErrNoRows = no live chat, so open one.
SELECT * FROM runs
WHERE user_id = @user_id AND kind = 'chat'
  AND status NOT IN ('completed', 'failed', 'cancelled')
ORDER BY created_at DESC
LIMIT 1;

-- name: ClaimChatRun :one
-- The chat claim lane (Decision 4): atomically claim the oldest claimable queued
-- CHAT run for the worker's user. Identical affinity/lock semantics to ClaimRun but
-- scoped to kind='chat', so the chat lane never claims an issue/ci_fix run and the
-- run lane (ClaimRun, which now excludes chat) never claims a chat.
WITH claimant AS MATERIALIZED (
 SELECT * FROM workers WHERE workers.id = @worker_id FOR UPDATE
)
UPDATE runs SET
    status     = 'claimed',
    status_since = now(),
    worker_id  = @worker_id,
    claimed_at = now(),
    updated_at = now(),
    -- Match ClaimRun: a fresh flight advances the fence and clears the old flight's markers.
    claim_generation = runs.claim_generation + 1,
    claim_released_at = NULL,
    released_worker_id = NULL,
    released_worker_nonce = NULL,
    stale_requeue_generation = NULL,
    worker_recovery_evidence = NULL,
    checkpoint_contains_latest = NULL,
    health = 'ok', health_reason = NULL, health_since = NULL
WHERE NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.run_id = runs.id AND frt.state IN ('pending', 'claimed'))
  AND id = (
    SELECT r.id FROM runs r
    WHERE NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.run_id = r.id AND frt.state IN ('pending', 'claimed'))
      AND r.user_id = @user_id
      AND EXISTS (SELECT 1 FROM claimant c WHERE NOT c.maintenance_fenced
        -- Hibernation (PRD #4205) fences every claim, resume-pinned runs included.
        AND c.hibernation_state = 'none'
        AND (fn_worker_accepts_new_intake(c)
             OR r.worker_id = c.id))
      AND r.kind = 'chat'
      AND r.status = 'queued'
      -- PRD #3454 D2/D4: match ClaimRun's intake-pause admission conjunct.
      AND (NOT (SELECT fn_instance_intake_paused()) OR fn_run_admitted_during_intake_pause(r))
      -- Match ClaimRun's released-incarnation exclusion BEFORE the UPDATE clears it.
      -- The materialized claimant holds the worker lock while comparing its current nonce.
      AND (r.released_worker_id IS NULL
           OR r.released_worker_id <> @worker_id
           OR r.released_worker_nonce IS DISTINCT FROM
                (SELECT c.snapshot_register_nonce FROM claimant c))
      -- PRD #529 Decision 4: an ephemeral worker is run-bound and its bound run is
      -- never a chat, so it never claims a chat (no-foreign-work).
      AND NOT @is_ephemeral::boolean
      -- PRD #1332 M5A (D3): fail closed on ANY Codex indicator. UNLIKE ClaimRun's D3 clause
      -- there is NO capability escape valve — chat does NOT implement Codex until M5B, so a
      -- Codex-indicating chat run must NEVER be claimed by ANY worker, however capable. Checks
      -- all THREE binding facts (harness='codex' OR codex_material_revision IS NOT NULL OR
      -- codex_secret_id IS NOT NULL) so it stays closed on inconsistent/legacy data, exactly as
      -- the run lane does.
      AND NOT (r.harness = 'codex' OR r.codex_material_revision IS NOT NULL OR r.codex_secret_id IS NOT NULL)
      -- PRD #4320 module 5: the NON-BYPASSABLE provider claim clause, the chat twin of ClaimRun's. A
      -- provider-bound chat (model_provider_key_mode set) is claimable only by a worker reporting
      -- 'claude_provider_v1' (@worker_protocol_caps is the claimant's stored workers.protocol_capabilities,
      -- read under the claimant row lock by claimChatRun): an older worker would ignore the unknown
      -- `provider` claim key and start the chat with an empty Anthropic token.
      AND (r.model_provider_key_mode IS NULL OR 'claude_provider_v1' = ANY(@worker_protocol_caps::text[]))
      -- Issue #5115 D5: the per-model effort claim conjunct, the chat twin of ClaimRun's: a provider-bound chat
      -- whose pinned revision's model_map carries any effort key is claimable only by a worker reporting
      -- 'provider_model_effort_v1'.
      AND (r.model_provider_key_mode IS NULL OR fn_provider_effort_protocol_admits(@worker_protocol_caps::text[], r.model_provider_id, r.model_provider_revision))
      -- PRD #1906 M5: the chat lane never claims a profile-bound run. The schema already forbids a
      -- profile-bound chat (runs_egress_profile_not_chat, 00270); this is the claim-side backstop,
      -- so dropping that CHECK could never hand one to the chat executor's full tool set.
      AND r.egress_profile_id IS NULL
      AND (r.worker_id IS NULL
           OR r.worker_id = @worker_id
           OR r.updated_at < @affinity_cutoff)
    ORDER BY COALESCE(r.worker_id = @worker_id, false) DESC, r.created_at ASC
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING *;

-- name: GetChatRunClaimContext :one
-- Chat claim assembly (Decision 12): a chat run needs NO repo/forge_connection join
-- — only, for a Continue run, the resumed-from run's SDK session so the worker can
-- best-effort resume it (Decision 11). resume_session_id is NULL when this is not a
-- Continue run (resume_of_run_id NULL) or the prior run never persisted a session.
SELECT prev.session_id AS resume_session_id
FROM runs r
LEFT JOIN runs prev ON prev.id = r.resume_of_run_id
WHERE r.id = @run_id;

-- name: CountChatFollowUps :one
-- Server-side turn ceiling (Decision 3, ↳review S7): the count of persisted
-- follow_up inputs on a chat run. The browser message endpoint rejects a new
-- message once this reaches CHAT_MAX_TURNS, so a compromised worker cannot burn
-- spend past the cap even if it ignores its own worker-side counter.
SELECT count(*) FROM run_user_inputs
WHERE run_id = @run_id AND kind = 'follow_up';

-- name: SweepIdleChatRuns :many
-- Server-side idle backstop (Decision 3a): a chat run whose most recent run_message
-- is older than the idle cutoff → completed. The worker itself completes an idle
-- chat after WORKER_CHAT_IDLE_TIMEOUT; this is the not-trusting-the-worker sweep for
-- a worker that stays alive (so the stale-worker sweeps never fire) but fails to
-- complete an idle conversation. Only runs with at least one message are eligible,
-- so a queued chat waiting for a worker (no messages yet) is never reaped — a queued
-- run sits indefinitely by design. RETURNING drives the same broadcast fan-out as
-- the other sweeps.
UPDATE runs SET plan_cross_check_gate_reason = NULL,
    status = 'completed', status_since = now(), finished_at = now(), updated_at = now()
WHERE NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.run_id = runs.id AND frt.state IN ('pending', 'claimed'))
  AND kind = 'chat'
  AND status IN ('claimed', 'running')
  AND id IN (
      SELECT r.id FROM runs r
      JOIN run_messages m ON m.run_id = r.id
      WHERE NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.run_id = r.id AND frt.state IN ('pending', 'claimed'))
        AND r.kind = 'chat' AND r.status IN ('claimed', 'running')
      GROUP BY r.id
      HAVING max(m.created_at) < @cutoff
  )
RETURNING id, user_id, status;

-- Issue proposals (PRD #39, Decision 8) ---------------------------------------

-- name: GetChatProposalForConfirm :one
-- Load a pending proposal for the browser confirm/dismiss endpoints, scoped to the
-- requesting user through the owning chat run (a proposal is only actionable by the
-- user whose chat produced it). Returns the target repo_id + the draft the confirm
-- endpoint writes to the forge.
SELECT p.id, p.run_id, p.repo_id, p.title, p.description, p.labels, p.status, p.created_issue_iid
FROM issue_proposals p
JOIN runs r ON r.id = p.run_id
WHERE p.id = @id AND p.run_id = @run_id AND r.user_id = @user_id AND r.kind = 'chat';

-- name: GetRepoIDByPathForUser :one
-- Resolve a repo's internal id from its path_with_namespace, scoped to the owning
-- user (a repo belongs to a user via its forge connection). The worker's propose_issue
-- tool sends the human-readable repo path — it never sees internal UUIDs (Decision 7)
-- — so the proposal endpoint resolves it here with the SAME ownership rule as
-- GetRepoForUser, just keyed by path. No row = unknown path, or not this user's repo.
SELECT r.id
FROM repos r
JOIN forge_connections c ON c.id = r.connection_id
WHERE r.path_with_namespace = @path AND c.user_id = @user_id;

-- name: CreateIssueProposal :one
-- Persist a pending proposal for chat confirmation or scheduled prompt auto-filing.
-- Callers authorize the run and target repo; chat additionally enforces a pending cap.
-- This insert performs no forge write; labels is a JSON array.
INSERT INTO issue_proposals (run_id, repo_id, title, description, labels)
VALUES (@run_id, @repo_id, @title, @description, @labels)
RETURNING *;

-- name: CountPendingProposalsForRun :one
-- Per-run pending-proposal cap (Decision 7/8): a prompt-injected loop can mass-create
-- inert proposal rows, so proposal creation is refused once a run already holds this
-- many pending (unresolved) proposals.
SELECT count(*) FROM issue_proposals WHERE run_id = @run_id AND status = 'pending';

-- name: ClaimProposalForConfirm :one
-- Claim-first confirmation, phase 1 (PRD #39 M3, audit Minor #1): atomically move a
-- PENDING proposal to 'confirming' BEFORE the forge CreateIssue, user-scoped through
-- the owning chat run. The status='pending' guard + row lock make this the single
-- serialization point: of two concurrent confirms exactly one flips pending ->
-- confirming (and reaches the forge); the other matches 0 rows -> 409. Returns the
-- draft the handler writes to the forge.
UPDATE issue_proposals p SET status = 'confirming', confirming_since = now()
FROM runs r
WHERE p.id = @id AND p.run_id = @run_id AND p.status = 'pending'
  AND r.id = p.run_id AND r.user_id = @user_id AND r.kind = 'chat'
RETURNING p.id, p.run_id, p.repo_id, p.title, p.description, p.labels;

-- name: MarkProposalConfirmed :one
-- Claim-first confirmation, phase 2: stamp the created issue iid AFTER the forge
-- CreateIssue succeeded. Guarded on status='confirming' (the state ClaimProposalForConfirm
-- left it in), so it only ever settles a proposal this same flow claimed. Clears the
-- transient confirming_since marker.
UPDATE issue_proposals SET status = 'confirmed', created_issue_iid = @created_issue_iid, resolved_at = now(), confirming_since = NULL
WHERE id = @id AND status = 'confirming'
RETURNING *;

-- name: StampFiledProposal :execrows
-- PRD #929 M2: settle a SERVER-FILED proposal (a scheduled issues-mode prompt run)
-- to 'confirmed' with the created issue iid. Unlike MarkProposalConfirmed this is NOT
-- guarded on status='confirming': the auto-file path inserts the row (pending) and
-- files the issue itself with no human confirm/claim step in between, so it stamps by
-- id alone. Best-effort caller: the issue already exists when this runs, so a 0-row
-- result only logs (see maybeFileProposal).
UPDATE issue_proposals SET status = 'confirmed', created_issue_iid = @iid, resolved_at = now()
WHERE id = @id;

-- name: RevertProposalToPending :execrows
-- Claim-first confirmation, failure path: return a claimed proposal to 'pending' when
-- the forge CreateIssue (or a step after the claim) failed, so the user can retry or
-- dismiss it. Guarded on status='confirming' so it can only undo an in-flight claim.
-- Clears confirming_since (no longer in flight).
UPDATE issue_proposals SET status = 'pending', confirming_since = NULL
WHERE id = @id AND status = 'confirming';

-- name: SweepStuckConfirmingProposals :many
-- Recover proposals stranded in 'confirming' by a confirm handler that was killed
-- after the claim committed but before it settled/reverted (the crash window). Any
-- 'confirming' row older than the cutoff (now - PROPOSAL_CONFIRM_STUCK_TIMEOUT) goes
-- back to pending so the user can retry or dismiss it — the not-trusting-the-process
-- backstop, mirroring SweepClaimedNeverStarted for stale run claims. The cutoff sits
-- well above the forge HTTP timeout, so a legitimately in-flight confirm is never
-- reaped. RETURNING id for the sweep's count/log.
UPDATE issue_proposals SET status = 'pending', confirming_since = NULL
WHERE status = 'confirming' AND confirming_since IS NOT NULL AND confirming_since < @cutoff
RETURNING id;

-- name: MarkProposalDismissed :one
-- Dismiss a proposal. Status-only, never a forge write (Decision 8) — dismissing
-- provably writes nothing to the forge. Guarded on status='pending' for idempotency.
UPDATE issue_proposals SET status = 'dismissed', resolved_at = now()
WHERE id = @id AND status = 'pending'
RETURNING *;

-- name: ListCreatedIssuesForRun :many
-- Detail-only metadata for confirmed issues from an owned scheduled prompt run.
-- Bind both ownership boundaries and the proposal's exact run/repo; no credentials.
-- PRD #4173 M6: a linked repo's issue lives in the issue tracker, not on the code forge, so its
-- forge web_url is blanked: forge URL + tracker number would open an unrelated forge issue.
SELECT p.repo_id, p.created_issue_iid::bigint AS iid, p.title,
       (CASE WHEN repo.issue_tracker_connection_id IS NULL THEN repo.web_url ELSE '' END)::text AS web_url, c.forge_type,
       -- PRD #4173 M6: the linked repo's project short name (empty when unlinked), for the created issue's key.
       COALESCE(CASE WHEN repo.issue_tracker_connection_id IS NOT NULL AND repo.issue_tracker_project_short <> '' THEN repo.issue_tracker_project_short END, '')::text AS issue_tracker_project_short
FROM runs r
JOIN issue_proposals p ON p.run_id = r.id AND p.repo_id = r.repo_id
JOIN repos repo ON repo.id = p.repo_id
JOIN forge_connections c ON c.id = repo.connection_id AND c.user_id = r.user_id
WHERE r.id = @run_id AND r.repo_id = @repo_id AND r.user_id = @user_id
  AND r.kind = 'prompt' AND (r.schedule_id IS NOT NULL OR r.trigger_source = 'schedule')
  AND p.status = 'confirmed' AND p.created_issue_iid > 0
ORDER BY p.created_at ASC, p.id ASC;
