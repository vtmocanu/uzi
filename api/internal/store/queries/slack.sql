-- Slack integration queries (PRD #25 M3). Per-user linking on users + the
-- per-run notification anchor. Every write that changes a user's effective Slack
-- id also resets slack_link_confirmed_at so content only flows after a fresh
-- Confirm (the Go layer decides when to clear it).

-- name: GetUserSlackLink :one
-- The current user's Slack linking state for their Notifications settings.
SELECT slack_member_id, slack_notify, slack_resolved_id, slack_link_confirmed_at
FROM users WHERE id = $1;

-- name: SetUserSlackNotify :one
-- Flip the per-user notification kill switch (own-user only). Returns the linking
-- state so the UI reflects the new value without a re-read.
UPDATE users SET slack_notify = @slack_notify WHERE id = @id
RETURNING slack_member_id, slack_notify, slack_resolved_id, slack_link_confirmed_at;

-- name: SetUserSlackOverride :one
-- Set (or clear, when @slack_member_id is NULL) the manual member-ID override and
-- the effective resolved id in one write, resetting confirmation so the new
-- target must Confirm before content flows. Own-user only; the unique partial
-- index on slack_resolved_id rejects a collision with another user's id.
-- The cached Slack time zone (PRD #4850) belongs to the old id, so it is cleared in the same
-- UPDATE: no reader can see a zone next to an id it was not fetched for.
UPDATE users
SET slack_member_id = @slack_member_id,
    slack_resolved_id = @slack_resolved_id,
    slack_link_confirmed_at = NULL,
    slack_tz = NULL, slack_tz_fetched_at = NULL, slack_tz_for_id = NULL
WHERE id = @id
RETURNING slack_member_id, slack_notify, slack_resolved_id, slack_link_confirmed_at;

-- name: SetUserSlackResolvedID :one
-- Cache an email auto-match result as the effective resolved id, resetting
-- confirmation so a link DM is (re)sent. Skips users who set a manual override
-- (slack_member_id NOT NULL) — the override is authoritative. The unique index
-- rejects a collision. Clears the cached Slack time zone like SetUserSlackOverride (PRD #4850).
UPDATE users
SET slack_resolved_id = @slack_resolved_id,
    slack_link_confirmed_at = NULL,
    slack_tz = NULL, slack_tz_fetched_at = NULL, slack_tz_for_id = NULL
WHERE id = @id AND slack_member_id IS NULL
RETURNING slack_member_id, slack_notify, slack_resolved_id, slack_link_confirmed_at;

-- name: ConfirmUserSlackLink :execrows
-- Mark the link confirmed (the user hit Confirm in the link DM). Scoped by the
-- effective resolved id so only the confirmed-target user is affected.
UPDATE users SET slack_link_confirmed_at = now()
WHERE slack_resolved_id = @slack_resolved_id AND slack_link_confirmed_at IS NULL;

-- name: ClearUserSlackLink :execrows
-- Drop the resolved id + confirmation (a "Not me" DM press, or an email change). Clears the
-- cached Slack time zone like SetUserSlackOverride (PRD #4850).
UPDATE users
SET slack_resolved_id = NULL, slack_link_confirmed_at = NULL,
    slack_tz = NULL, slack_tz_fetched_at = NULL, slack_tz_for_id = NULL
WHERE slack_resolved_id = @slack_resolved_id;

-- name: GetConfirmedUserBySlackID :one
-- Inbound authz: resolve a Slack member id to its EXACTLY-ONE confirmed, ACTIVE
-- uzi user. The unique partial index guarantees at most one row; the confirmed
-- filter makes it an authorization join (an unconfirmed match resolves to
-- nothing); the is_active filter means a deactivated account cannot act on a run
-- from Slack, mirroring the webui's RequireAuth block. This is the single
-- chokepoint for every inbound Slack action (gate buttons and thread replies).
SELECT * FROM users
WHERE slack_resolved_id = $1 AND slack_link_confirmed_at IS NOT NULL AND is_active = true;

-- name: ListUsersForSlackLink :many
-- Override-free, active users for the email auto-match pass: id + email to look
-- up in Slack, and the current resolved id for the compare-then-write guard (an
-- unchanged match is skipped so a reconnect never un-confirms the user). Manual
-- override users (slack_member_id NOT NULL) are excluded — their id is
-- authoritative and must not be overwritten by an email match.
SELECT id, email, slack_resolved_id
FROM users
WHERE slack_member_id IS NULL AND is_active = true;

-- name: ListSlackNotifiableUsers :many
-- Users eligible for run-notification delivery: notify on, link confirmed. Used
-- to resolve a run owner's delivery target; the notifier still re-checks per run.
SELECT id, email, slack_resolved_id
FROM users
WHERE slack_notify = true AND slack_link_confirmed_at IS NOT NULL AND slack_resolved_id IS NOT NULL;

-- name: GetSlackDeliveryForUser :one
-- The delivery target for one run owner: the confirmed, notify-on resolved id, or
-- no row when the user is unlinked / opted out / deactivated (the notifier then drops
-- silently). is_active matches ListUsersNeedingVaultLockNotice: a deactivated owner is never
-- DMed, so a card can never be posted to or replaced for an inactive account.
SELECT slack_resolved_id
FROM users
WHERE id = $1 AND is_active = true AND slack_notify = true AND slack_link_confirmed_at IS NOT NULL AND slack_resolved_id IS NOT NULL;

-- name: LockSlackActorForShare :one
-- PRD #4846: the Slack card's write-time owner authorization. It requires both predicates on one
-- row: GetConfirmedUserBySlackID (the presser's Slack id is this owner's confirmed, active link) and
-- GetSlackDeliveryForUser (the owner still receives Slack: notify on), evaluated on the NEWEST users
-- row, and it holds that row FOR SHARE until the caller's COMMIT. It is taken as the LAST row lock
-- of the card transaction (worker -> run -> anchor -> users), so a revocation is either committed
-- before this statement (no row: the press is refused) or waits for the caller's COMMIT.
-- Lock order: the revocations (ClearUserSlackLink, SetUserSlackResolvedID, SetUserSlackOverride,
-- SetUserSlackNotify, SetUserActive) all write the users row, and SetUserActive does so inside a
-- larger transaction (the vault's SetUserActive locks the row FOR UPDATE, updates it and supersedes
-- the user's reset links; the handler's setUserActiveSuperseding updates it and supersedes the
-- links). None of these revocation transactions locks a worker, run or slack_run_messages row, so
-- none can invert the card's worker -> run -> anchor -> users order. A future change that makes one
-- of them lock runs must take those locks before the users row. No row means "not this owner's live
-- Slack link".
SELECT id
FROM users
WHERE id = @owner_id
  AND slack_resolved_id = @presser_slack_id
  AND slack_link_confirmed_at IS NOT NULL
  AND is_active = true
  AND slack_notify = true
FOR SHARE;

-- name: InsertSlackRunAnchor :one
-- Record a run's DM anchor: the DM channel + root message ts, plus the first card's render
-- metadata (nullable: a caller that posted without render bookkeeping passes NULLs). INSERT
-- ONLY, never a re-pointer: ON CONFLICT DO NOTHING returns no row (pgx.ErrNoRows) when the run
-- already has an anchor, so a concurrent or redelivered first-post can never repoint an
-- existing anchor at a second message. Moving an anchor goes through SwapSlackRunAnchor, which
-- requires the old anchor to be invalidated first. A first card (card_fingerprint given) is
-- stamped checked now, so the sweep does not see a just-posted card as never checked.
INSERT INTO slack_run_messages (run_id, channel_id, root_ts, card_fingerprint, card_seq,
                                card_rendered_status, card_final_at, card_checked_at, updated_at)
VALUES (@run_id, @channel_id, @root_ts, sqlc.narg('card_fingerprint'), sqlc.narg('card_seq'),
        sqlc.narg('card_rendered_status'), sqlc.narg('card_final_at'),
        CASE WHEN sqlc.narg('card_fingerprint')::text IS NOT NULL THEN now() END, now())
ON CONFLICT (run_id) DO NOTHING
RETURNING *;

-- name: InsertSlackChatAnchor :one
-- The DM anchor for a Slack-originated chat (PRD #191 M2). Distinct from
-- InsertSlackRunAnchor in two ways rooted in Decision 2: root_ts is the USER's
-- top-level message (what a thread reply's thread_ts resolves against), and status_ts
-- is the bot's OWN editable status message (the chat state path edits it; nothing
-- edits a chat row's root_ts). status_ts may be NULL when the status post failed. No
-- ON CONFLICT: a chat is created once, and the (channel_id, root_ts) unique index
-- fail-closes a redelivered open into a single anchor.
INSERT INTO slack_run_messages (run_id, channel_id, root_ts, status_ts, updated_at)
VALUES (@run_id, @channel_id, @root_ts, sqlc.narg('status_ts'), now())
RETURNING *;

-- name: GetSlackRunContext :one
-- Everything the notifier renders into a run DM (content-minimized): owner,
-- status, issue identity + title, the outcome (MR iid / branch / failure reason),
-- and the repo path + web url for the deep link and MR link. One join, keyed by
-- run id.
--
-- repo_agent_names (PRD #37 M7): the detected repo agent NAMES as a text[], for
-- the Slack approval gate's per-source buttons. Computed in SQL so slacksvc never
-- parses the worker's repo_agents jsonb nor duplicates the RepoAgent shape, and
-- descriptions (1024 chars of repo-authored free text) never leave the DB toward
-- Slack. COALESCE collapses BOTH NULL (no worker report) and [] (scanned, found
-- none) to an empty array — Slack renders them identically (single-approve shape).
-- Names ride in roster order (WITH ORDINALITY).
--
-- rate_limit_type / retry_not_before / limit_wait_count (PRD #35 M5) are selected
-- FROM THE RUNS ROW because this query is an explicit column list and there is no
-- other way to reach them: the "paused: usage limit (five_hour); resumes ~<t>" line
-- cannot be built from a run_messages payload, which this query never joins. That
-- is the whole reason rate_limit_type is a column on `runs` rather than living only
-- in the feed message (see 00091's comment).
--
-- rate_limit_type arrives here ALREADY ALLOWLISTED — workersvc coerces anything
-- outside the seven-member vocabulary to 'unknown' before it is stored, and 00091's
-- CHECK is the backstop. The renderer escapes it anyway; that is defence in depth
-- against a writer that bypassed both, which is precisely the population the CHECK
-- exists for.
--
-- milestones_frozen / milestones_completed / milestones_in_progress (PRD #122 M4) are
-- the jsonb the notifier renders the `▶ running · 3/7` root counter and the `✓ 3/7 ·
-- working <title>` thread line from — the frozen {id,title} list (the denominator N),
-- the monotone completed id set (the numerator), and the in-progress id snapshot. Each
-- is NULL for a run with no milestone list, which the Go side decodes to empty so a
-- no-milestone run renders exactly as today. The raw jsonb is decoded in Go (local
-- helpers over apitypes.Milestone), not projected in SQL, because the title IS what the
-- thread line delivers — there is nothing to withhold, unlike repo_agent_names above.
--
-- stop_kind (PRD #634) is selected FROM THE RUNS ROW so the notifier can tell a
-- scope-capped completion (status='completed' AND stop_kind='scope_capped', written by
-- m3 when an operator scope directive narrows the run) from an ordinary one and render
-- the "narrowed by operator scope directive" partial. It carries the same CHECK-backed
-- enum as everywhere else and is NULL for a run that was never stopped; the Go side
-- only reads it in the completed arm, so a NULL renders exactly as today.
--
-- status_since (PRD #1116) is selected as the park-start source for the `▶️ Resumed`
-- resume line: on a limit_wait park the notifier copies it onto slack_run_messages
-- .limit_paused_at, and the waited duration is now − that instant. It is NOT NULL on runs
-- (migration 00163), stamped now() on every status transition including the park.
--
-- checkpoint_tip (PRD #1190) is selected FROM THE RUNS ROW, for the same "explicit column
-- list" reason as stop_kind/rate_limit_type above: the `‖ Paused · checkpoint <short>`
-- line in the paused thread arm needs the last checkpoint-published branch tip, and there is
-- no other way to reach it through this query. It is a nullable TEXT column (00185), NULL/empty
-- for a run that never published a checkpoint, which the Go side omits (the arm's "omit when
-- absent" convention).
--
-- started_at / budget_wall_seconds / budget_paused_seconds / interactive / budget_extension_seconds
-- (PRD #1189) are the exact inputs RunDeadline needs so the near-timeout DM can name the run's
-- deadline and time-left; checkpoint_tip_at (PRD #1189/#1190) is the TIMESTAMP the tip was last
-- published so the DM can say how old the last checkpoint is (checkpoint_tip above is the SHA
-- text, which cannot answer "how long ago"). All ride the same one-row read.
--
-- fail_origin / has_preserved_patch / has_available_capture (issue #1418) are the exact inputs
-- workersvc.DeriveLandingState needs so the run-FINISHED DM can name the "needs landing" bucket
-- for a failed run whose committed work is human-landable. All three are selected FROM THE RUNS
-- ROW (fail_origin and preserved_patch are columns on `runs`; the capture is a correlated EXISTS
-- against recovery_captures) for the same "explicit column list" reason stop_kind/checkpoint_tip
-- above are. Both booleans are cast ::boolean so sqlc types them as usable bools rather than
-- interface{} (an uncast `IS NOT NULL` predicate and an uncast EXISTS both type as interface{}).
-- has_available_capture mirrors runtime.sql's idiom: the correlated EXISTS correlates to the OUTER
-- run row and its owner (run_id, user_id), riding idx_recovery_captures_run_owner. The inner alias
-- c is the subquery's recovery_captures, distinct from the outer forge_connections c below (the
-- same shadowing runtime.sql relies on).
--
-- health_reason (issue #4224) is selected FROM THE RUNS ROW so the root context label can name a
-- queued run at its own custody hold bound (apitypes.ReasonCustodyRunHoldBound) instead of the
-- generic waiting-for-a-worker word; the label compares it to that shared const only.
SELECT r.id, r.user_id, r.status, r.issue_iid, r.issue_title,
       r.mr_iid, r.mr_web_url, r.branch, r.failure_reason, r.stop_kind, r.kind,
       r.health, r.health_reason, r.health_since, r.plan_md,
       r.rate_limit_type, r.retry_not_before, r.limit_wait_count, r.status_since,
       r.recovery_wait_cause, r.recovery_retry_not_before,
       r.provider_park_count, r.provider_park_streak_started_at,
       r.milestones_frozen, r.milestones_completed, r.milestones_in_progress,
       r.checkpoint_tip,
       r.started_at, r.budget_wall_seconds, r.budget_paused_seconds, r.interactive,
       r.budget_extension_seconds, r.checkpoint_tip_at,
       -- PRD #1497 M1: hold_reason lets the Slack reply branch on the wall park ('budget_exhausted')
       -- vs the completion hold; budget_finalize_seconds lets it omit Stop once the allowance is used
       -- and feeds the three-term deadline the Go notifier computes with RunDeadline.
       r.hold_reason, r.budget_finalize_seconds,
       r.fail_origin,
       -- PRD #1795 M5: the run's current plan-gate revision, stamped onto a freshly posted
       -- gate card (SetSlackRunGateGenUnclaimed) so the card's verdicts carry the revision it showed.
       -- Read in this one row with plan_md, so the revision is the one of the plan the card renders.
       r.gate_revision,
       -- PRD #4845 M3 (live run card): last_seq is the run-message high-water mark the card sweep
       -- compares with card_seq; usage_updated_at (newest run_usage row) is one of the timestamps
       -- the card footer's Updated takes the max of, so an unchanged run re-renders byte-identically;
       -- latest_question_id / latest_question_items are the newest kind='question' message's id and
       -- question count (what GetLatestRunQuestion reads), '' and 0 when there is none (the outer COALESCE keeps
       -- the generated Go fields non-nullable), so the card can
       -- say "<k> question(s)" without parsing the payload in Go.
       r.last_seq,
       uu.usage_updated_at,
       COALESCE(lq.latest_question_id, '')::text AS latest_question_id,
       COALESCE(lq.latest_question_items, 0)::int AS latest_question_items,
       (r.preserved_patch IS NOT NULL)::boolean AS has_preserved_patch,
       (EXISTS (SELECT 1 FROM recovery_captures c WHERE c.run_id = r.id AND c.user_id = r.user_id AND c.state = 'available'))::boolean AS has_available_capture,
       rp.path_with_namespace, rp.web_url, c.forge_type,
       COALESCE(
           (SELECT array_agg(elem->>'name' ORDER BY ord)
            FROM jsonb_array_elements(COALESCE(r.repo_agents, '[]'::jsonb)) WITH ORDINALITY AS names(elem, ord)
            WHERE elem->>'name' IS NOT NULL),
           ARRAY[]::text[]
       )::text[] AS repo_agent_names,
       (CASE WHEN r.repo_agents->0->>'folder' = '.codex/agents'
             THEN '.codex/agents'
             ELSE '.claude/agents'
        END)::text AS repo_agent_folder
FROM runs r
JOIN repos rp ON rp.id = r.repo_id
JOIN forge_connections c ON c.id = rp.connection_id   -- forge_type for the MR/PR noun (PRD #65 D2); repo-ful runs only, same rows the repos join already keeps
LEFT JOIN LATERAL (
    SELECT max(u.updated_at)::timestamptz AS usage_updated_at FROM run_usage u WHERE u.run_id = r.id
) uu ON true
LEFT JOIN LATERAL (
    SELECT m.payload->>'question_id' AS latest_question_id,
           CASE WHEN jsonb_typeof(m.payload->'questions') = 'array'
                THEN jsonb_array_length(m.payload->'questions') END AS latest_question_items
    FROM run_messages m
    WHERE m.run_id = r.id AND m.kind = 'question'
    ORDER BY m.seq DESC LIMIT 1
) lq ON true
WHERE r.id = $1;

-- name: GetSlackChatContext :one
-- The repo-less context the notifier renders a CHAT run's status line from (PRD #191
-- M2b). GetSlackRunContext INNER-JOINs repos and forge_connections, so a chat run
-- (repo_id NULL) returns no row there and its terminal transitions — idle-complete,
-- turn-cap complete, failed — were silently dropped. This query joins nothing, is
-- keyed by run id, and is filtered to kind='chat' so a non-chat id returns ErrNoRows
-- (the notifier consults it ONLY on the run-context ErrNoRows fallback). It carries no
-- repo/forge/deep-link fields because a chat has none; the anchor supplies the channel.
-- Content-minimized: the status line names no title/identity, so nothing beyond the
-- status + failure reason is projected.
SELECT id, user_id, status, kind, failure_reason
FROM runs
WHERE id = $1 AND kind = 'chat';

-- name: GetSlackRunMessage :one
-- The DM anchor for a run (threading + edit target). Absent = not yet notified.
SELECT * FROM slack_run_messages WHERE run_id = $1;

-- name: GetSlackRunMessageByRoot :one
-- Reverse lookup for an inbound thread reply (PRD #25 M5): a reply's thread_ts is
-- the run's root message ts, so (channel_id, root_ts) resolves the anchored run.
-- Scoped by channel too so a ts collision across DM channels can't cross runs.
SELECT * FROM slack_run_messages WHERE channel_id = $1 AND root_ts = $2;

-- name: SetSlackRunMilestoneNotified :one
-- Milestone thread-line dedup counter for the Slack notifier (PRD #122 M4). Records the
-- last completed-milestone COUNT the notifier posted a `✓ N/M` thread line for. Guarded
-- like SetSlackRunGateGenUnclaimed but on its OWN column: the update fires ONLY when @count is
-- strictly greater than what is stored (NULL = nothing posted yet, read as 0), so a
-- slow/redelivered `running` report carrying an OLD count can never regress the notified
-- count or re-spam a line the thread already carries. No row returned = the write was
-- refused (an equal-or-newer count already posted), and the caller has nothing to do.
--
-- DISTINCT from gate_generation on purpose: that column is the PLAN gate's own counter
-- (the count of kind='plan' run_messages), actively read/written by handleGate. A
-- milestone advance must not touch it, or it would swallow the next plan version's gate.
-- FENCED (PRD #4845): bound to the caller's anchor and refused on an invalidated delivery.
UPDATE slack_run_messages
SET milestones_notified_completed = @count, updated_at = now()
WHERE run_id = @run_id AND (milestones_notified_completed IS NULL OR milestones_notified_completed < @count)
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: SetSlackRunGateIf :one
-- Compare-and-swap gate-anchor write (PRD #41 Decision 10c): update ONLY when the
-- anchor still shows the expected gate_ts + gate_state the caller read. Exactly one
-- concurrent caller wins (RETURNING a row); losers match nothing and get no row, so
-- they back off. gate_generation is preserved (as by ClearSlackRunGateIf). Used by the
-- replier to make a revise-feedback reply a single-winner accept even though the run
-- stays awaiting_approval (so a plain status guard cannot dedupe two replies).
-- FENCED (PRD #4845): the CAS additionally requires the caller's anchor and a live delivery.
UPDATE slack_run_messages
SET gate_ts = @gate_ts, gate_state = @gate_state, updated_at = now()
WHERE run_id = @run_id AND gate_ts = @expected_gate_ts AND gate_state = @expected_gate_state
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: SetSlackRunLimitPause :one
-- Stamp the pending park's start on the run's anchor (PRD #1116, generalised by PRD #1190):
-- @at is the run's own status_since captured at the park (for a publication-phase forge park,
-- issue #1324, the owner episode's publication_wait_started_at instead), and @park_kind records
-- WHICH park it was ('limit_wait', 'paused', 'forge_publication' or 'forge_publication_hold') so
-- the eventual resume reply can be worded honestly — a usage-limit park clears "· usage limit
-- cleared", an owner pause does not, and only the hold kind posts one. It is its OWN
-- column, not a reuse of the gate/question anchors, for the same reason gate_generation and
-- milestones_notified_completed are their own columns — a distinct dedupe fact (a park awaiting
-- its resume line), so a park can never clear a gate and a gate can never clear a park. Overwrite
-- is the contract, and a set CAN replace a live pending marker: a custodian hold moves a run
-- queued -> recovery_wait without a running report in between, and a timed publication wait's
-- marker is deliberately kept across its automatic retries. The replaced marker's resume line is
-- dropped, which is the intended reading (the newest park is the one the owner must act on).
-- FENCED (PRD #4845): bound to the caller's anchor and refused on an invalidated delivery.
UPDATE slack_run_messages
SET limit_paused_at = @at, park_kind = sqlc.narg('park_kind'), updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: SetSlackRunLimitPauseSuppressed :one
-- SetSlackRunLimitPause for a park whose timed limit_wait thread reply the owner's Card-only
-- preference suppressed (PRD #4849): the same UPDATE, the same SET list and the same fence, plus
-- park_suppressed_at = @at, the park episode whose reply was not posted. One statement on purpose,
-- so the pause marker and the suppression marker commit atomically: a crash can never leave a
-- marker that says the reply was suppressed without the pause it belongs to, nor the reverse.
-- A later delivery of the same park compares park_suppressed_at with the run's status_since (the
-- episode, by equality, never as a boolean) and skips the already-handled pause reply while that
-- reply is still progress-class (an attention reply, e.g. one that gained a weekly-limit fix, posts). The resume
-- line follows its own class and the owner's current preference, and ClearSlackRunLimitPause
-- consumes the pause as usual. SwapSlackRunAnchor resets only the columns it lists, so this
-- marker survives an anchor swap along with limit_paused_at and park_kind.
UPDATE slack_run_messages
SET limit_paused_at = @at, park_kind = sqlc.narg('park_kind'), park_suppressed_at = @at, updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: ClearSlackRunLimitPause :one
-- Consume the park marker on the run's next transition (PRD #1116). The `AND limit_paused_at
-- = @at` guard is the compare-and-swap: no row returned (pgx.ErrNoRows) means the clear was
-- REFUSED because a newer park (a different @at, stamped by a later SetSlackRunLimitPause) or
-- an already-cleared marker (NULL) does not match, so a stale clear can never wipe a newer
-- park's marker. Post-then-clear gives at-least-once delivery: a crash between posting the
-- `▶️ Resumed` line and this clear duplicates one line on the next event rather than losing
-- the resume. Its own column for the same reason SetSlackRunLimitPause states.
-- FENCED (PRD #4845): the @at CAS is kept, and the clear also needs the caller's anchor and a
-- live delivery.
UPDATE slack_run_messages
SET limit_paused_at = NULL, updated_at = now()
WHERE run_id = @run_id AND limit_paused_at = @at
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: CountRunPlanMessages :one
-- Plan-generation signal for the Slack notifier (PRD #41 Decision 10a/e). Each plan
-- version the lead produces appends exactly ONE kind='plan' run_message, flushed
-- before the awaiting_approval state report, so this monotonic count IS the gate
-- generation: the notifier compares it to slack_run_messages.gate_generation to tell
-- a genuinely new plan version (post a fresh gate + plan-in-thread) from a redundant
-- re-broadcast of the same version (no-op, never spam).
SELECT count(*) FROM run_messages WHERE run_id = @run_id AND kind = 'plan';

-- name: GetLatestRunQuestion :one
-- The clarification question a parked run is waiting on (PRD #88 M3): the payload of
-- the newest kind='question' run_message. The worker flushes that message BEFORE it
-- reports awaiting_input, so a run genuinely parked always has one; no row means the
-- notifier saw the state first and should wait for a later event rather than post a
-- park it cannot explain.
--
-- The raw payload is returned and parsed in Go, unlike GetSlackRunContext's
-- repo_agent_names, which is projected in SQL specifically so repo-authored agent
-- DESCRIPTIONS never leave the database toward Slack. That reason inverts here: the
-- question text IS what M3 exists to deliver, so there is nothing to withhold, and
-- building the render in SQL would put string formatting in a query for no gain.
SELECT payload FROM run_messages
WHERE run_id = @run_id AND kind = 'question'
ORDER BY seq DESC LIMIT 1;

-- name: GetLatestCredentialSwitchSince :one
-- The newest 'credential_switch' run_message minted AFTER @since (PRD #1247 M9/D14, task d): the
-- durable, immutable evidence that a token switch was APPLIED during this park cycle. Used by
-- handleLimitResume to name the new token in the ▶️ Resumed DM. @since is the park-cycle anchor
-- (slack_run_messages.limit_paused_at = the run's status_since copied at park), so created_at >
-- @since scopes the message to THIS park cycle — a switch applied in an EARLIER cycle, or a
-- same-generation epoch re-record that refreshed run_credential_epochs.applied_at during a LATER
-- park, cannot re-attribute (the message's created_at is immutable and anchors the cycle, unlike
-- applied_at which RecordRunCredentialEpoch refreshes on a retry). No row = no switch this cycle,
-- so the resume DM is unchanged. The raw payload is returned and parsed in Go (label, then
-- escaped/scrubbed before it reaches Slack), exactly like GetLatestRunQuestion.
SELECT payload FROM run_messages
WHERE run_id = @run_id AND kind = 'credential_switch' AND created_at > @since
ORDER BY seq DESC LIMIT 1;

-- name: SetSlackRunQuestion :one
-- Record which question the run's thread already carries, and the ts of the message
-- that carried it (PRD #88 M3). The two are written together because they are one
-- fact — "this question, on that card" — and either alone is a defect: the id without
-- the ts leaves an inbound reply unbindable, and the ts without the id leaves the
-- notifier unable to tell a re-park from a new question.
--
-- The id makes a re-park a no-op: a worker death re-queues the run and the resumed
-- worker parks again on the SAME question id, so without this the card posts twice.
-- The ts is what an inbound reply is ordered against — see the 00092 migration for why
-- "whichever question is open right now" is the wrong derivation.
--
-- FENCED (PRD #4845): there is no value compare-and-swap here (the notifier drains in one
-- goroutine), but the write is bound to the caller's anchor (@channel_id + @root_ts) and refused
-- on an invalidated delivery, so a write racing an anchor swap cannot land on the new root.
--
-- The id, the ts and the digest are one fact (issue #4869): this question, on this card, showing
-- this payload. @question_digest is the runquestion.Digest of the rendered payload, or the
-- runquestion.NoPayloadDigest sentinel for a card that renders none.
UPDATE slack_run_messages
SET question_id = @question_id, question_ts = @question_ts, question_digest = @question_digest,
    updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: ClearSlackRunQuestionIf :one
-- Retires the recorded question card (issue #4869): compare-and-swap on the shown card, fenced like
-- SetSlackRunQuestion. No row = the anchor moved, was invalidated, or another pass already cleared it.
UPDATE slack_run_messages
SET question_id = NULL, question_ts = NULL, question_digest = NULL, updated_at = now()
WHERE run_id = @run_id AND channel_id = @channel_id AND root_ts = @root_ts
  AND delivery_invalidated_at IS NULL
  AND question_id = @question_id::text AND question_ts = @question_ts::text
RETURNING *;

-- name: ClearSlackRunGateIf :one
-- Close the gate anchor ONLY while it still shows the gate the caller closed (PRD #4845):
-- gate_ts must equal @expected_gate_ts and gate_generation must match
-- @expected_gate_generation (NULL matches a legacy NULL generation). Clears gate_ts, gate_state
-- and gate_close_pending; leaves gate_generation and gate_revision. Fenced to the caller's
-- anchor. No row = the gate moved on (a newer card), the anchor moved, delivery is invalidated, or
-- a claim holds the anchor (PRD #4847: a claimed decision is reconciled first, never cleared over;
-- the claim columns are nulled and gate_decided_revision is never touched).
UPDATE slack_run_messages
SET gate_ts = NULL, gate_state = NULL, gate_close_pending = false,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
  AND gate_state IS DISTINCT FROM 'submitting'
  AND gate_ts = @expected_gate_ts
  AND gate_generation IS NOT DISTINCT FROM sqlc.narg('expected_gate_generation')::int
RETURNING *;

-- name: SetSlackGateClosePendingIf :one
-- Mark a gate close as decided-but-undelivered, bound to the same gate as ClearSlackRunGateIf
-- (gate_ts + gate_generation, NULL-safe) and fenced to the caller's anchor, so a close for an
-- old gate can never flag a newer card. No row = nothing to mark.
UPDATE slack_run_messages
SET gate_close_pending = true, updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
  AND gate_state IS DISTINCT FROM 'submitting'
  AND gate_ts = @expected_gate_ts
  AND gate_generation IS NOT DISTINCT FROM sqlc.narg('expected_gate_generation')::int
RETURNING *;

-- name: InvalidateSlackRunDelivery :one
-- Mark the run's anchor undeliverable (PRD #4845): every fenced write then matches nothing until
-- SwapSlackRunAnchor installs a new root. Idempotent: COALESCE keeps the FIRST invalidation time,
-- and an already-invalidated row still matches (deliberately no invalidated clause), so a retry
-- returns the row instead of looking like a lost race. Bound to the caller's coordinates.
UPDATE slack_run_messages
SET delivery_invalidated_at = COALESCE(delivery_invalidated_at, now()), updated_at = now()
WHERE run_id = @run_id AND channel_id = @channel_id AND root_ts = @root_ts
RETURNING *;

-- name: SwapSlackRunAnchor :one
-- Replace an invalidated anchor with a fresh root (PRD #4845). Requires the OLD coordinates AND
-- delivery_invalidated_at IS NOT NULL, so a live anchor is never repointed. Installs the new
-- channel/root and render metadata, and resets everything bound to the old message: the gate
-- (ts, state, generation, revision, close-pending, claim columns), the question anchor (id, ts and digest) and the card check time,
-- and clears the invalidation. Keeps what describes the RUN rather than the message:
-- milestones_notified_completed, limit_paused_at, park_kind, park_suppressed_at (PRD #4849) and status_ts,
-- and gate_decided_revision (a decision already recorded for a gate revision must survive the move, so the replacement
-- anchor never re-opens it). answer_submission_receipts is a separate table keyed by run and
-- question and is never touched. gate_state is reset whatever it held (open, the legacy
-- revise_pending and reject_pending); a held claim ('submitting') REFUSES the swap (no row): the
-- caller reconciles the claim first so a committed verdict is settled, not discarded.
UPDATE slack_run_messages
SET channel_id = @new_channel_id, root_ts = @new_root_ts,
    card_fingerprint = sqlc.narg('card_fingerprint'), card_seq = sqlc.narg('card_seq'),
    card_rendered_status = sqlc.narg('card_rendered_status'), card_final_at = sqlc.narg('card_final_at'),
    card_checked_at = NULL,
    gate_ts = NULL, gate_state = NULL, gate_generation = NULL, gate_revision = NULL,
    gate_close_pending = false, question_id = NULL, question_ts = NULL, question_digest = NULL,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    delivery_invalidated_at = NULL, updated_at = now()
WHERE run_id = @run_id AND channel_id = @old_channel_id AND root_ts = @old_root_ts
  AND delivery_invalidated_at IS NOT NULL
  AND gate_state IS DISTINCT FROM 'submitting'
RETURNING *;

-- name: RecordSlackCardRender :one
-- Record a delivered card render (PRD #4845): fingerprint, sequence and the composite
-- `status|health` the card now shows, stamping card_checked_at. @final marks the card's final
-- form: card_final_at is set once (COALESCE keeps the first time) and never cleared here.
-- Fenced to the caller's anchor and refused on an invalidated delivery.
UPDATE slack_run_messages
SET card_fingerprint = @card_fingerprint, card_seq = @card_seq,
    card_rendered_status = @card_rendered_status, card_checked_at = now(),
    card_final_at = CASE WHEN @final::boolean THEN COALESCE(card_final_at, now()) ELSE card_final_at END,
    updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: RecordSlackCardCheck :one
-- Record that the card was compared against the run and found current (no edit made): the
-- sequence and composite `status|health`, stamping card_checked_at, with the same @final rule as
-- RecordSlackCardRender. card_fingerprint is deliberately untouched. Same fence.
UPDATE slack_run_messages
SET card_seq = @card_seq, card_rendered_status = @card_rendered_status, card_checked_at = now(),
    card_final_at = CASE WHEN @final::boolean THEN COALESCE(card_final_at, now()) ELSE card_final_at END,
    updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
RETURNING *;

-- name: ListSlackCardRunsForUser :many
-- The user's live-card candidates (PRD #4845 M3): their non-terminal, repo-backed runs whose kind
-- gets a card (@excluded_kinds is chat, cross_check, judge, self_improve, passed from
-- internal/runkind). Used when the user (re)links Slack, so a run that was already awaiting a
-- decision gets its card and gate without waiting for the next event. One page of at most 200,
-- keyset-paged by run id: the caller passes the last id of the previous page as @after_id (the
-- nil UUID for the first page) and reads pages until one is empty, so no run is skipped however
-- many the user has.
SELECT r.id
FROM runs r
WHERE r.user_id = @user_id
  AND r.repo_id IS NOT NULL
  AND r.status NOT IN ('completed', 'failed', 'cancelled')
  AND r.kind <> ALL(@excluded_kinds::text[])
  AND r.id > @after_id::uuid
ORDER BY r.id
LIMIT 200;

-- name: ClaimSlackCardSweep :many
-- The card reconcile sweep's claim (PRD #4845 M4): atomically select up to 100 anchors that need
-- the card writer or the notifier drain, stamp card_checked_at = now() on every one of them
-- (fairness: the oldest-checked go first, NULLS FIRST, and a claimed row sorts last next tick
-- whether or not anything was done for it), and return what the caller needs to mark them. While one
-- claim still holds its row locks (FOR UPDATE SKIP LOCKED) a concurrent claim skips those rows. That
-- is the only exclusion: under READ COMMITTED a claim whose snapshot predates another's commit, or
-- one made later, can claim a row again when it is still eligible through the seq, status, thread or
-- invalidated terms (the stamp falsifies only the staleness term). That is harmless here because
-- the api is a hard singleton (deploy/chart/values.yaml: replicaCount 1, Recreate), and inside it
-- sweeps run one at a time on the card writer goroutine and the notifier drain handles events
-- serially, each handler re-reading state first: the card writer renders the run's latest state
-- (an equal fingerprint makes no edit), handleGate dedupes on generation/revision and
-- handleQuestion on the question id. The guarded writes (SetSlackRunGateGenUnclaimed and the like) protect
-- the record, not the Slack post: two drains in two processes could each post, which the singleton
-- rules out.
--
-- The claim drives from slack_run_messages (m2, one row per anchored run), never from a scan of
-- runs: the work set is ONE array, the live runs (over runs_user_nonterminal_idx; the terminal set
-- is apitypes.IsTerminalRunStatus) UNION the run ids of the anchors that can need work while their
-- run is terminal (an invalidated delivery, a pending gate close, an open gate, a carded card not
-- yet final), and m2 is filtered by a single = ANY against it. The anchor-side terms (m0) mirror
-- the partial index slack_run_messages_sweep_work_idx (migration 00576). Do not split this into
-- "run_id = ANY(live) OR <predicate on m2>": that form lets the planner Seq Scan the anchors and
-- then search the live-run array linearly per row (anchors x live runs).
-- The run row is fetched per anchor by primary key through the lateral subquery r. OFFSET 0 IS
-- LOAD-BEARING: it keeps the planner from flattening r into the join, where the generic plan
-- (plan_cache_mode=auto after five executions) drives from a Seq Scan of runs estimated at one
-- row. Everything else is a settled terminal row with nothing to do.
--
-- Rows of the kinds in @excluded_kinds (chat, cross_check, judge, self_improve, passed from
-- internal/runkind), repo-less runs and runs whose owner is not deliverable (the
-- GetSlackDeliveryForUser predicate: active, slack_notify, confirmed link, resolved id) are never
-- claimed, so a perpetually eligible row of an unlinked owner cannot occupy claim slots. A
-- never-carded terminal anchor (card_fingerprint NULL, not invalidated: a legacy anchor of a run
-- that finished before the card existed) is untouched by every clause below.
-- The NOT (terminal AND never carded AND not invalidated) conjunct in the WHERE is a deliberate
-- belt: the work-set array already excludes those anchors, and the conjunct keeps that true if the
-- array's anchor-side terms change.
--   invalidated   the anchor's delivery was invalidated (replacement recovery), any status, final or not.
--   needs_card    a card candidate: not final (card_final_at NULL), and any of: no card_seq yet or
--                 run-message seq above it, the rendered `status|health` differs from the run's,
--                 or the card was last checked over 10 minutes ago (or never). Also true when invalidated.
--   needs_thread  thread work for the drain whatever the card state: a plan newer than the gate
--                 card's generation or a higher gate revision (handleGate's own test; a NULL stored
--                 revision reads as 0, so a swapped or legacy anchor with no gate card is selected),
--                 unless that revision is already decided (gate_decided_revision), a newer
--                 question than the anchor's, a pending gate close, a gate claim older than 30
--                 seconds (a crashed writer's claim, for the reconciler), a gate card left open
--                 after the run left awaiting_approval, or a question card recorded with no digest
--                 (legacy, pre-#4869), which is untrusted and re-carded by handleQuestion.
--   status_changed the rendered `status|health` differs from the run's (as opposed to telemetry-only
--                 drift: a newer last_seq or the 10-minute re-check), so the caller marks at status
--                 priority only for a real change.
WITH picked AS MATERIALIZED (
    SELECT m2.run_id, r.status::text AS status, f.invalidated, f.needs_card, f.needs_thread, f.status_changed
    FROM slack_run_messages m2
    CROSS JOIN LATERAL (
        SELECT r1.id, r1.user_id, r1.repo_id, r1.kind, r1.status, r1.health, r1.last_seq, r1.gate_revision
        FROM runs r1 WHERE r1.id = m2.run_id OFFSET 0
    ) r
    JOIN users u ON u.id = r.user_id
                AND u.is_active = true AND u.slack_notify = true
                AND u.slack_link_confirmed_at IS NOT NULL AND u.slack_resolved_id IS NOT NULL
    LEFT JOIN LATERAL (
        SELECT count(*) AS n FROM run_messages pm
        WHERE r.status = 'awaiting_approval' AND pm.run_id = r.id AND pm.kind = 'plan'
    ) pc ON true
    LEFT JOIN LATERAL (
        SELECT COALESCE(qm.payload->>'question_id', '') AS id FROM run_messages qm
        WHERE r.status = 'awaiting_input' AND qm.run_id = r.id AND qm.kind = 'question'
        ORDER BY qm.seq DESC LIMIT 1
    ) lq ON true
    CROSS JOIN LATERAL (
        SELECT (m2.delivery_invalidated_at IS NOT NULL) AS invalidated,
               (m2.delivery_invalidated_at IS NOT NULL
                OR (m2.card_final_at IS NULL
                    AND (m2.card_seq IS NULL
                         OR r.last_seq > m2.card_seq
                         OR m2.card_rendered_status IS DISTINCT FROM (r.status || '|' || r.health)
                         OR m2.card_checked_at IS NULL
                         OR m2.card_checked_at < now() - interval '10 minutes'))) AS needs_card,
               (m2.gate_close_pending
                OR (m2.gate_state = 'submitting' AND m2.gate_claimed_at < now() - interval '30 seconds')
                OR (m2.gate_ts IS NOT NULL AND m2.gate_ts <> '' AND r.status <> 'awaiting_approval')
                OR (r.status = 'awaiting_approval' AND COALESCE(pc.n, 0) >= 1
                    AND (pc.n > COALESCE(m2.gate_generation, 0)
                         OR r.gate_revision > COALESCE(m2.gate_revision, 0))
                    AND (m2.gate_decided_revision IS NULL OR r.gate_revision > m2.gate_decided_revision))
                OR (r.status = 'awaiting_input' AND COALESCE(lq.id, '') <> ''
                    AND lq.id IS DISTINCT FROM m2.question_id)
                OR (r.status = 'awaiting_input' AND m2.question_id IS NOT NULL
                    AND m2.question_ts IS NOT NULL AND m2.question_digest IS NULL)) AS needs_thread,
               (m2.card_rendered_status IS DISTINCT FROM (r.status || '|' || r.health)) AS status_changed
    ) f
    WHERE m2.run_id = ANY (ARRAY(SELECT r0.id FROM runs r0
                                 WHERE r0.status NOT IN ('completed', 'failed', 'cancelled')
                                 UNION
                                 SELECT m0.run_id FROM slack_run_messages m0
                                 WHERE m0.delivery_invalidated_at IS NOT NULL
                                    OR (m0.card_fingerprint IS NOT NULL
                                        AND (m0.gate_close_pending
                                             OR (m0.gate_ts IS NOT NULL AND m0.gate_ts <> '')
                                             OR m0.card_final_at IS NULL))))
      AND r.repo_id IS NOT NULL
      AND r.kind <> ALL(@excluded_kinds::text[])
      AND NOT (r.status IN ('completed', 'failed', 'cancelled')
               AND m2.card_fingerprint IS NULL AND m2.delivery_invalidated_at IS NULL)
      AND (f.invalidated OR f.needs_card OR f.needs_thread)
    ORDER BY m2.card_checked_at NULLS FIRST, m2.run_id
    LIMIT 100
    FOR UPDATE OF m2 SKIP LOCKED
)
UPDATE slack_run_messages m
SET card_checked_at = now()
FROM picked p
WHERE m.run_id = p.run_id
RETURNING m.run_id, p.status, COALESCE(p.invalidated, false)::boolean AS invalidated,
         COALESCE(p.needs_card, false)::boolean AS needs_card, COALESCE(p.needs_thread, false)::boolean AS needs_thread,
         COALESCE(p.status_changed, false)::boolean AS status_changed;

-- name: ClaimSlackRunGate :one
-- PRD #4847 m4: the ONE atomic claim every Slack gate decision (approve, direct reject, the
-- Request-changes and Reject modals, the legacy reply) competes for. A compare-and-set on the
-- anchor: gate_state moves from one of @allowed to 'submitting', fenced on the exact gate_ts and
-- gate revision (a legacy NULL gate_revision reads as 0), and refused while a decision for this
-- revision (or a lower one) is already recorded (gate_decided_revision). It records what was
-- claimed, the state to restore, when, and the fresh @claim_id the winner passes to the service
-- write as the verdict input's client_ref. No row returned = the claim was lost or refused.
--
-- FENCED (PRD #4845): bound to the caller's anchor (@channel_id + @root_ts), refused on an
-- invalidated delivery and refused while a gate close is pending (a close and a claim exclude each
-- other: SetSlackGateClosePendingIf refuses a held claim, and a claim refuses a pending close), so
-- a decision can never be claimed on a card whose delivery is gone or whose gate is closing.
UPDATE slack_run_messages
SET gate_state = 'submitting', gate_claim_prior_state = gate_state, gate_claim_kind = @kind::text,
    gate_claim_id = @claim_id::uuid, gate_claimed_at = now(), updated_at = now()
WHERE run_id = @run_id::uuid
  AND channel_id = @channel_id::text AND root_ts = @root_ts::text
  AND delivery_invalidated_at IS NULL AND NOT gate_close_pending
  AND gate_ts = @gate_ts::text
  AND COALESCE(gate_revision, 0) = @gate_revision::bigint
  AND gate_state = ANY(@allowed::text[])
  AND (gate_decided_revision IS NULL OR COALESCE(gate_revision, 0) > gate_decided_revision)
RETURNING *;

-- name: SettleSlackRunGateClaim :one
-- The claim's verdict landed: record the decided revision and clear the gate anchor (gate_ts and
-- gate_state, as a terminal resolve or a revise does) together with the claim columns. Fenced on
-- the claim id, so only the claim's owner (or a reconciler that found its input) can settle;
-- 0 rows (pgx.ErrNoRows) means the claim is no longer held and the caller must not edit Slack.
UPDATE slack_run_messages
SET gate_decided_revision = COALESCE(gate_revision, 0),
    gate_ts = NULL, gate_state = NULL, gate_close_pending = false,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id::uuid AND gate_state = 'submitting' AND gate_claim_id = @claim_id::uuid
RETURNING *;

-- name: RestoreSlackRunGateClaim :one
-- The claim's verdict provably did not land: put gate_state back to the state it was claimed
-- from and drop the claim columns. Fenced on the claim id like SettleSlackRunGateClaim.
UPDATE slack_run_messages
SET gate_state = gate_claim_prior_state,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id::uuid AND gate_state = 'submitting' AND gate_claim_id = @claim_id::uuid
RETURNING *;

-- name: ClearSlackRunGateClaim :one
-- The gate moved on under the claim (the run left awaiting_approval, or a newer revision exists):
-- clear gate_ts and gate_state and the claim columns WITHOUT recording a decided revision, since
-- no decision of this claim is known to have landed. Fenced on the claim id only; also resets
-- gate_close_pending so no stale close flag outlives the cleared gate.
UPDATE slack_run_messages
SET gate_ts = NULL, gate_state = NULL, gate_close_pending = false,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id::uuid AND gate_state = 'submitting' AND gate_claim_id = @claim_id::uuid
RETURNING *;

-- name: RecordSlackGateDecidedRevision :execrows
-- PRD #4845: stamp the decided revision from INSIDE the claimed verdict's own transaction (a
-- post-write hook the claimed path alone passes), so a committed verdict can never exist without
-- its decided revision, whichever of the writer, the reconciler or a crash gets there first. Fenced
-- on the held claim; the caller requires exactly one row and rolls back otherwise.
UPDATE slack_run_messages
SET gate_decided_revision = COALESCE(gate_revision, 0), updated_at = now()
WHERE run_id = @run_id AND gate_state = 'submitting' AND gate_claim_id = @claim_id::uuid;

-- name: ClearSlackGateClosePendingIf :one
-- Clear ONLY the gate_close_pending flag of the gate a close was marked for (PRD #4845), bound to
-- the same closed gate as SetSlackGateClosePendingIf (gate_ts + gate_generation, NULL-safe), the
-- caller's anchor and a live delivery, and only while the flag is set. Never touches
-- gate_decided_revision, gate_ts or the claim columns. No row = the gate moved on or the flag is
-- already clear.
UPDATE slack_run_messages
SET gate_close_pending = false, updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
  AND gate_close_pending
  AND gate_ts = @expected_gate_ts
  AND gate_generation IS NOT DISTINCT FROM sqlc.narg('expected_gate_generation')::int
RETURNING *;

-- name: ResetSlackGateForRepost :one
-- A pending-close gate card that can no longer be edited back to open (PRD #4845): clear the gate
-- so the notifier posts a fresh one. Resets gate_ts, gate_state, gate_close_pending,
-- gate_generation, gate_revision and the claim columns; never touches gate_decided_revision, so a
-- decided gate is not re-posted. Bound to the closed gate (gate_ts + gate_generation, NULL-safe),
-- the caller's anchor and a live delivery, and only while the close is pending and no claim holds
-- the anchor (a held claim is reconciled first, never wiped).
UPDATE slack_run_messages
SET gate_ts = NULL, gate_state = NULL, gate_close_pending = false,
    gate_generation = NULL, gate_revision = NULL,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
  AND gate_close_pending
  AND gate_state IS DISTINCT FROM 'submitting'
  AND gate_ts = @expected_gate_ts
  AND gate_generation IS NOT DISTINCT FROM sqlc.narg('expected_gate_generation')::int
RETURNING *;

-- name: SetSlackRunGateGenUnclaimed :one
-- Generation-guarded fresh-gate anchor write (PRD #41 Decision 10d): stamp gate_ts +
-- gate_state AND the plan generation, but ONLY when this generation is newer than
-- what is stored: a slow notifier drain writing generation N can never clobber an
-- anchor another drain already advanced to N+1. No row returned = the write was
-- refused (a newer gate already exists, a claim holds the anchor, or the anchor moved), and the
-- caller backs off.
--
-- gate_revision (PRD #1795 M5) is the run's plan-gate revision the card was posted for,
-- written in the SAME guarded statement so the card's ts and the revision its buttons and
-- replies bind to can never belong to two different gates. NULL = the run had no allocated
-- revision (a pre-#1795 publication); a verdict from such a card sends no expected revision.
-- DISTINCT from gate_generation, which counts plan messages, not gate presentations.
--
-- CLAIMED (PRD #4847): refused while a claim holds the anchor ('submitting'), so a re-card can
-- never overwrite a claim whose verdict may be in flight. Nulls the claim columns and never
-- touches gate_decided_revision.
--
-- FENCED (PRD #4845): also bound to the caller's anchor (@channel_id + @root_ts) and refused on an
-- invalidated delivery. A fresh gate card supersedes any pending close, so gate_close_pending is
-- cleared in the same statement.
--
-- An EQUAL generation is also admitted when it carries a higher revision than the stamped one
-- (PRD #1795 M5 review): a state event read between the worker saving plan N+1's message and
-- reporting the N+1 gate stamps a plan-N card at generation N+1, and the real N+1 gate re-cards
-- at that same generation. A NULL stamped revision (legacy card) reads as revision 0, and a NULL
-- incoming revision reads as 0 too, so a legacy anchor is re-carded by the first real revision
-- at the same generation, and an older or equal revision at an equal generation is still refused.
-- The Go twin is gateRevisionAdvanced in slacksvc/notifier_state.go; keep them equivalent.
UPDATE slack_run_messages
SET gate_ts = @gate_ts, gate_state = @gate_state, gate_generation = @gate_generation,
    gate_revision = sqlc.narg(gate_revision)::bigint, gate_close_pending = false,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
  AND gate_state IS DISTINCT FROM 'submitting'
  AND (gate_generation IS NULL OR gate_generation < @gate_generation
       OR (gate_generation = @gate_generation
           AND COALESCE(sqlc.narg(gate_revision)::bigint, 0) > COALESCE(gate_revision, 0)))
RETURNING *;

-- name: ClearSlackRunGateUnclaimed :one
-- SetSlackRunGate's clear (NULL gate_ts and gate_state) for the notifier, refused while a claim
-- holds the anchor, and nulling the claim columns. gate_decided_revision is never touched.
UPDATE slack_run_messages
SET gate_ts = NULL, gate_state = NULL,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id AND gate_state IS DISTINCT FROM 'submitting'
RETURNING *;

-- name: ClearSlackRunGateObserved :one
-- Clears the gate anchor fenced on the gate the caller OBSERVED: only while the anchor still holds
-- the same gate_ts and the same gate_state (NULL-safe) and no claim holds it ('submitting'), so a
-- close edit on a card that was re-carded or re-claimed meanwhile never clears the newer gate.
-- No row = refused. Nulls the claim columns; gate_decided_revision is never touched.
-- FENCED (PRD #4845): also bound to the caller's anchor (@channel_id + @root_ts), refused on an
-- invalidated delivery, and clears gate_close_pending with the gate.
UPDATE slack_run_messages
SET gate_ts = NULL, gate_state = NULL, gate_close_pending = false,
    gate_claim_kind = NULL, gate_claim_prior_state = NULL, gate_claimed_at = NULL, gate_claim_id = NULL,
    updated_at = now()
WHERE run_id = @run_id
  AND channel_id = @channel_id AND root_ts = @root_ts AND delivery_invalidated_at IS NULL
  AND gate_ts = @gate_ts
  AND gate_state IS NOT DISTINCT FROM @gate_state
  AND gate_state IS DISTINCT FROM 'submitting'
RETURNING *;

-- name: GetRunUserInputByClientRef :one
-- The verdict input a Slack gate claim enqueued (PRD #4847 m4): run_user_inputs.client_ref is
-- the claim id, unique across all runs by run_user_inputs_client_ref_key. Absent = the verdict did not land.
SELECT * FROM run_user_inputs WHERE run_id = @run_id AND client_ref = @client_ref;
