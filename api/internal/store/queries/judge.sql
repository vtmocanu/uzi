-- Run-judge queries (PRD #46 M3). The judge is a worker-executed retrospective of a
-- finished run: the API enqueues it at the committed terminal transition, the worker
-- claims it through the normal queue, fetches the reviewed run's trace through a
-- judge-run-scoped endpoint, and posts back a verdict + recommendations.

-- name: CreateJudgeRun :one
-- wait_on_limit is deliberately NOT stamped here: a judge run NEVER parks
-- (PRD #35 Decision 14), and the column's DEFAULT false is the whole mechanism.
-- SetRunLimitWait additionally carries `AND kind <> 'judge'`, so this is the second
-- of two independent guards rather than the only one. Stated because an unstamped
-- column among three stamped siblings otherwise reads as the omission it is not.
-- Enqueue a judge run for a finished target run (Decision 2). Owned by the SAME user
-- as the target (never cross-user). issue_title/description are synthesized — a judge
-- has no issue. The one-active-judge-per-target partial unique index (00057) makes a
-- duplicate raise 23505, which the caller treats as "already being judged" (a no-op).
-- harness (PRD #1429 M1, was #1332 M5A / D2): now the @harness PARAMETER supplied by the M5B
-- create seam (workersvc.createRunAtomic), not the SQL literal 'claude'. The caller passes the
-- judge's resolved harness (#3257): the owner's explicit "Judge runs on" choice when set,
-- otherwise the target run's harness as an explicit selection (PRD #1429 D4).
-- model_provider_* (PRD #4320 M4 / #4322 M1a), class FRESH-RESOLVE: a provider-bound judge is frozen by workersvc's judge policy (PRD #4322 M1a) inside the create transaction; the five columns are NULL for a vendor judge.
INSERT INTO runs (user_id, kind, target_run_id, issue_title, issue_description, status, trigger_source, harness, model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev)
VALUES (@user_id, 'judge', @target_run_id, @issue_title, @issue_description, 'queued', @trigger_source, @harness, sqlc.narg('model_provider_id')::uuid, sqlc.narg('model_provider_revision')::int, sqlc.narg('model_provider_key_mode')::text, sqlc.narg('model_provider_key_secret_id')::uuid, sqlc.narg('model_provider_key_rev')::bigint)
RETURNING *;

-- name: LastJudgeEnqueuedAt :one
-- The most recent judge-run creation time for a user, for the per-user cooldown
-- spend guard (PRD #69 M5 Decision 9, Gate 5). MAX over an empty set is SQL NULL, so
-- the return is a NULLABLE timestamp — NULL means "this user has never had a judge",
-- which the caller reads as "no cooldown in effect". The ::timestamptz cast pins the
-- column type for sqlc (a bare MAX(created_at) is inferred as interface{}).
--
-- No dedicated index: the judge funnel is low-QPS (one read per terminal transition
-- per user), so idx_runs_user already covers this; a partial runs(user_id,created_at)
-- WHERE kind='judge' index would be premature.
SELECT MAX(created_at)::timestamptz FROM runs
WHERE kind = 'judge' AND user_id = @user_id;

-- name: CountJudgesSince :one
-- Count of a user's judge runs created after @since, for the per-user daily-budget
-- spend guard (PRD #69 M5 Decision 9, Gate 5). @since is now-24h at the call site, so
-- this is the rolling-24h judge count. Same low-QPS funnel as LastJudgeEnqueuedAt, so
-- no dedicated index (see its comment).
SELECT COUNT(*) FROM runs
WHERE kind = 'judge' AND user_id = @user_id AND created_at > @since;

-- name: GetActiveJudgeRunForWorkerTarget :one
-- Trace/review authorization (Decision 3, audit H1): the caller's worker must own a
-- NON-TERMINAL judge run whose target_run_id is @target_run_id. This is judge-run
-- -scoped, not user-scoped — a worker can only stream the trace of the run its own
-- active judge run is reviewing, never any of its user's runs at will. Returns the
-- judge run so the caller re-asserts target.user_id == judge.user_id independently.
SELECT * FROM runs
WHERE worker_id = @worker_id
  AND kind = 'judge'
  AND target_run_id = @target_run_id
  AND status NOT IN ('completed', 'failed', 'cancelled')
LIMIT 1;

-- name: GetActiveJudgeRunForTarget :one
-- The ACTIVE judge run for a target, for the run page's pending-judge signal (PRD #119
-- M1). This is GetActiveJudgeRunForWorkerTarget minus the worker scope: no worker owns
-- this read, it answers "is a judge already coming for this run?" for whoever can see
-- the target (owner-or-admin, enforced by GetRunForViewer BEFORE this read, never here).
--
-- The WHERE predicate is the uq_runs_one_active_judge_per_target partial unique index
-- (00058) with its INDEXED COLUMN SPELLED OUT — not a literal copy of the index, which
-- is `ON runs (target_run_id) WHERE kind = 'judge' AND status NOT IN
-- ('completed','failed','cancelled')`. This is that partial WHERE term for term, PLUS
-- the equality on the key column (target_run_id = @target_run_id) that the index carries
-- by being keyed on it rather than by predicating on it. The two are therefore
-- EQUIVALENT in the sense that matters: a row this query returns is exactly a row that
-- would make a fresh judge insert for the same target raise 23505, and no row returned
-- means no 23505. That equivalence is the whole point of the query and is load-bearing:
-- the UI must show "pending" in PRECISELY the set of states where a manual "Run judge"
-- click would hit the index and 23505, and offer the button in precisely the set where
-- the click is the legitimate way to start one. Paraphrase the predicate and the two
-- sets drift apart — the panel either hides a button that would have worked, or offers
-- one that can only produce an error toast, which is the confusion #119 exists to
-- remove. TestJudgeQueriesLiveDB pins the equivalence directly: an active judge found;
-- a completed/failed/cancelled one not; a judge on another target not; and a NON-judge
-- run carrying this target_run_id not.
--
-- Because the index is UNIQUE on target_run_id over exactly that partial predicate, at
-- most one row can ever match; LIMIT 1 is belt-and-braces, not a real narrowing. Only
-- the three columns the panel needs are projected — this is a UI signal, not the judge
-- machinery, so it deliberately does not return the whole run row the way the
-- worker-scoped query does.
SELECT id, status, created_at FROM runs
WHERE kind = 'judge'
  AND target_run_id = @target_run_id
  AND status NOT IN ('completed', 'failed', 'cancelled')
LIMIT 1;

-- name: ListToolTraceForRun :many
-- The tool trace of a run — the agent's tool_use invocations AND their tool_result
-- output — oldest first, capped by @lim. Input to the API-side command-not-found
-- scan (Decision 4) and to its later-ran-green suppression (PRD #121 M3). The scan
-- never decides anything, it just flags missing-executable evidence for the judge.
--
-- WIDENED from tool_result-only (was ListToolResultPayloadsForRun). The COMMAND the
-- agent typed lives ONLY in tool_use ({id, name, input}); tool_result carries
-- {tool_use_id, content, is_error} and no command at all. A successful `tsc --noEmit`
-- prints NOTHING, so no heuristic over tool_result text can tell that tsc ran — the
-- invocation side is the only place that evidence exists.
--
-- seq is projected, not just payload, because "X later ran green" is an ORDERING
-- claim. It used to be expressible only as "a larger slice index", correct solely by
-- virtue of this ORDER BY and unassertable by the pure scan function, which received
-- a bare [][]byte. Shaped exactly like ListRunToolWindow (runtime.sql), ASC not DESC.
SELECT seq, kind, payload FROM run_messages
WHERE run_id = @run_id AND kind IN ('tool_use', 'tool_result')
ORDER BY seq ASC
LIMIT @lim;

-- name: ListRunInputsForRun :many
-- The steering log (follow-ups + plan verdicts + cancels + PRD #88 answers) of a run,
-- oldest first, capped by @lim — part of the judge trace (Decision 3).
--
-- The column list is the table's FULL set (question_id, PRD #88, included), which is
-- what keeps sqlc returning the shared RunUserInput model rather than minting a
-- query-specific row type — dropping one re-types this query and breaks the
-- workersvc.Store interface and its fakes.
SELECT id, run_id, kind, body, consumed_at, created_at, question_id, disposition, consumed_claim_generation, consumed_worker_id, applied_at, gate_binding, gate_revision, included_at, inclusion_reported, client_ref FROM run_user_inputs
WHERE run_id = @run_id
ORDER BY id ASC
LIMIT @lim;

-- name: UpsertRunReviewWithRecommendations :one
-- Persist the judge's verdict + its recommendations for a target run in ONE atomic
-- statement (Decision 5/8): upsert the review (UNIQUE(target_run_id) makes a re-judge
-- REPLACE rather than 23505), clear the old recommendations, and insert the fresh set
-- from a jsonb array. Doing it in a single CTE avoids a partial write without needing
-- a service-level transaction. The recommendation rows arrive already validated +
-- scrubbed in Go; the table CHECK on category/confidence is the backstop. provenance
-- (produced_by_*) is the same judge run + owner for every row, passed as scalars.
--
-- Issue #1423: the write is FENCED on the JUDGE (advice) run's claim, mirroring the
-- InsertRunMessage fence. When @judge_run_id is NOT NULL (every production caller), the
-- review lands ONLY while that judge run is still claimed by the posting worker (@worker_id,
-- checked in this statement so a release + reclaim by another worker between the service's
-- authorize read and this write cannot let a legacy unstamped post through), its claim is
-- UNRELEASED (claim_released_at IS NULL), the run is NON-TERMINAL (status NOT IN
-- ('completed', 'failed', 'cancelled'), the same terminal set as
-- GetActiveJudgeRunForWorkerTarget) and, when the caller stamps @claim_generation, still
-- at that generation. The status conjunct is needed because SetRunCompleted marks a run
-- 'completed' WITHOUT clearing worker_id, claim_generation or claim_released_at, so a
-- delayed post authorized while the judge run was active would otherwise still match after
-- it finished and could overwrite a newer judge run's review. A superseded
-- flight (stale requeue + same-worker reclaim bumped runs.claim_generation), a released
-- one or a finished one therefore writes NOTHING: `upserted` yields no row, `cleared` deletes nothing,
-- `inserted` is guarded by EXISTS(upserted) so no recommendation row lands, and the final
-- SELECT returns no row (pgx.ErrNoRows, which the service maps to ErrStaleClaim). A NULL
-- @judge_run_id is the unfenced seeder path (tests that seed a review with no judge run).
--
-- `live` takes FOR SHARE on the judge run row, a strengthening over the message fence: it
-- serializes against ClaimRun's `claim_generation = claim_generation + 1` row UPDATE, so a
-- reclaim that commits while this statement waits makes Postgres re-check the predicate on
-- the NEW row version (READ COMMITTED EvalPlanQual) instead of passing on the old snapshot,
-- and a reclaim that starts after the lock waits until this write commits. The same lock
-- serializes against a terminal-status UPDATE (SetRunCompleted, a fail or a cancel): one
-- that commits while this statement waits makes the EvalPlanQual re-check see the terminal
-- status and fence the write out; one that starts after the lock waits for this write.
WITH live AS (
    SELECT r.id FROM runs r
    WHERE r.id = sqlc.narg('judge_run_id')::uuid
      AND r.worker_id = sqlc.arg('worker_id')::uuid
      AND r.claim_released_at IS NULL
      AND r.status NOT IN ('completed', 'failed', 'cancelled')
      AND (sqlc.narg('claim_generation')::bigint IS NULL
           OR r.claim_generation = sqlc.narg('claim_generation')::bigint)
    FOR SHARE
),
upserted AS (
    INSERT INTO run_reviews (target_run_id, judge_run_id, user_id, verdict, summary_md, judge_model, status)
    SELECT @target_run_id, sqlc.narg('judge_run_id')::uuid, @user_id, @verdict, @summary_md, @judge_model, @status
    WHERE sqlc.narg('judge_run_id')::uuid IS NULL OR EXISTS (SELECT 1 FROM live)
    ON CONFLICT (target_run_id) DO UPDATE
        SET judge_run_id = EXCLUDED.judge_run_id,
            verdict      = EXCLUDED.verdict,
            summary_md   = EXCLUDED.summary_md,
            judge_model  = EXCLUDED.judge_model,
            status       = EXCLUDED.status,
            updated_at   = now()
    RETURNING id
),
cleared AS (
    DELETE FROM review_recommendations WHERE review_id = (SELECT id FROM upserted)
),
inserted AS (
    INSERT INTO review_recommendations
        (review_id, category, target, rationale_md, confidence, produced_by_run_id, produced_by_user_id)
    SELECT (SELECT id FROM upserted), x.category, x.target, x.rationale_md, x.confidence,
           sqlc.narg('produced_by_run_id'), sqlc.narg('produced_by_user_id')
    FROM jsonb_to_recordset(@recommendations::jsonb)
        AS x(category text, target text, rationale_md text, confidence text)
    WHERE EXISTS (SELECT 1 FROM upserted)
)
SELECT id FROM upserted;

-- name: GetRunReviewForTarget :one
-- The judge's verdict for a target run, for the run-page review panel (Decision 5,
-- M4). Read-side counterpart to the write above; UNIQUE(target_run_id) makes it at
-- most one row. Owner-or-admin visibility is enforced by the caller (GetRunForViewer
-- on the target run) BEFORE this read, not here — this is a plain by-target lookup.
SELECT * FROM run_reviews WHERE target_run_id = @target_run_id;

-- name: GetJudgeRunUsageForTarget :one
-- The judge run's timing + token/cost usage for a target run's review panel (PRD #69
-- M6, Decision 10). Read-side companion to GetRunReviewForTarget: the judge run itself
-- records its cost NOWHERE until it posts its terminal result frame, which the worker
-- now does so foldRunUsage writes a run_usage row keyed on the judge run.
--
-- The three timings come from the judge run row (jr): claimed_at/started_at/finished_at.
-- started_at is stamped only once the worker reports `running` (PRD #69 M6) — NULL for a
-- pre-feature judge that never reported it. The five usage columns come from the
-- run_usage_totals view via a LEFT JOIN, so a judge with no run_usage row (every
-- pre-feature judge) yields NULLs, which the DTO renders as an absent strip — never a
-- fabricated 0. Owner-or-admin visibility is enforced by the caller (GetRunForViewer on
-- the target) BEFORE this read, exactly like GetRunReviewForTarget.
--
-- cost_status (PRD #1429 M3, D7) rides along like the token/cost columns above, so the
-- panel's judge-run strip can tell a real metered dollar total from a subscription/
-- unreported one that cost_usd alone cannot represent — never a fabricated complete $0.
SELECT rr.judge_run_id,
       jr.claimed_at,
       jr.started_at,
       jr.finished_at,
       ru.input_tokens,
       ru.cache_read_tokens,
       ru.cache_creation_tokens,
       ru.output_tokens,
       ru.cost_usd,
       ru.cost_status
FROM run_reviews rr
JOIN runs jr ON jr.id = rr.judge_run_id
LEFT JOIN run_usage_totals ru ON ru.run_id = rr.judge_run_id
WHERE rr.target_run_id = @target_run_id;

-- name: ListRecommendationsForReview :many
-- The structured recommendations of a review, oldest-first, for the run-page panel
-- (Decision 5, M4). Served by idx_review_recommendations_review. Every free-text
-- field was scrubbed + capped at the review POST (M3), so the panel renders them as
-- escaped text; this read adds no trust.
SELECT * FROM review_recommendations
WHERE review_id = @review_id
ORDER BY created_at ASC, id ASC;

-- name: LockRunForJudge :one
-- Issue #3257: the per-target lock that serializes judge creation against the skip writer.
-- It is a transaction-scoped ADVISORY lock keyed on the target, NOT a row lock, so it never
-- conflicts with an FK cascade (runs_codex_secret_fk ON DELETE SET NULL during a credential
-- delete) or any other writer of the run row; a row lock here inverted lock order against
-- that delete and deadlocked. A row returned means the lock is held; no rows means the
-- target run is gone; the lock may or may not be held then (the planner may evaluate it
-- first), which is harmless because the key does not depend on the row and it is XACT-scoped.
--
-- The existence read in this statement uses the snapshot taken before any lock wait, which is
-- fine: the reads that must be fresh are the LATER, separate statements (the skip DELETE and
-- RecordJudgeSkip's NOT EXISTS), which must never be folded into this one. No fencing argument
-- relies on lock-before-read order inside this statement.
--
-- Two-int advisory lock: class 1970956916 = 0x757A6A74 ("uzjt"), the value of
-- store.JudgeTargetLockClass in migrate.go; TestJudgeTargetLockClassMatchesSQL pins this literal
-- to it. XACT-scoped: released on commit or rollback, so it must run on a transaction-bound
-- Queries (on a bare pool it would release immediately).
SELECT r.id
FROM runs r
WHERE r.id = sqlc.arg(id)
  AND pg_advisory_xact_lock(1970956916, hashtext(sqlc.arg(id)::uuid::text)) IS NOT NULL;

-- name: RecordJudgeSkip :execrows
-- Issue #3257: record why the automatic judge was skipped, unless any judge run (active or
-- terminal) already exists for the target. One row per target: a later refusal overwrites
-- the reason. Callers hold LockRunForJudge's lock, in a READ COMMITTED transaction, so the
-- NOT EXISTS sees every judge run committed before the lock was granted. Zero rows means a
-- judge exists and nothing was recorded.
INSERT INTO judge_skips (target_run_id, harness, reason)
SELECT @target_run_id::uuid, @harness::text, @reason::text
WHERE NOT EXISTS (
    SELECT 1 FROM runs WHERE kind = 'judge' AND target_run_id = @target_run_id::uuid
)
ON CONFLICT (target_run_id) DO UPDATE
SET harness = EXCLUDED.harness, reason = EXCLUDED.reason, created_at = now();

-- name: RecordJudgeSkipOnce :execrows
-- #4868: first-writer-wins variant of RecordJudgeSkip for the server-side reject replay: the
-- first recorded refusal for a target stands, so a replayed attempt never overwrites it.
-- Zero rows means a judge run or a skip record already exists.
INSERT INTO judge_skips (target_run_id, harness, reason)
SELECT @target_run_id::uuid, @harness::text, @reason::text
WHERE NOT EXISTS (
    SELECT 1 FROM runs WHERE kind = 'judge' AND target_run_id = @target_run_id::uuid
)
ON CONFLICT (target_run_id) DO NOTHING;

-- name: TargetHasJudgeRunOrSkip :one
-- #4868: whether the target already has a judge decision (a judge run of any status, or a
-- recorded skip). The literal kind lets the partial index runs_judge_target_idx apply.
SELECT (EXISTS (SELECT 1 FROM runs WHERE kind = 'judge' AND target_run_id = @target_run_id::uuid)
    OR EXISTS (SELECT 1 FROM judge_skips WHERE target_run_id = @target_run_id::uuid))::boolean;

-- name: DeleteJudgeSkipForTarget :exec
-- Issue #3257: creating a judge for a target clears its skip record, in the creating
-- transaction (so a rolled-back create keeps the record).
DELETE FROM judge_skips WHERE target_run_id = @target_run_id;

-- name: GetJudgeSkipForTarget :one
-- Issue #3257: the recorded skip for a target, for the review panel. No visibility check
-- here: the caller applies GetRunForViewer first, like GetActiveJudgeRunForTarget.
SELECT target_run_id, harness, reason, created_at FROM judge_skips WHERE target_run_id = @target_run_id;

-- name: CurrentTransactionIsolation :one
-- Issue #3257: the judge creation guard needs READ COMMITTED (see lockJudgeTargetForCreate), and
-- the pool's Begin is the only thing that decides the level, so the transaction asserts it.
SELECT current_setting('transaction_isolation')::text;
