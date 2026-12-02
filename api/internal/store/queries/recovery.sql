-- PRD #1296 M1 (D2/D4/D5): the durable-recovery store contract. These queries are the
-- COMPLETE store-query layer M2 (upload/owner API), M3 (worker capture/retry) and M5
-- (owner UX) consume, frozen here so those parallel milestones never edit this file.
-- Custody holds are opened atomically with the claim (runtime.sql ClaimRun); everything
-- below operates on the already-open hold and its captures.

-- name: BindCaptureManifest :one
-- D2/D4: compare-and-set the byte manifest ONCE. The first bind (manifest_bound=false)
-- always wins; a retry with the SAME byte_size+checksum+ordered prerequisites is idempotent (the second
-- disjunct matches and re-stamps updated_at); a DIFFERENT manifest under the same
-- capture_id matches neither disjunct and returns zero rows (a conflict the caller must
-- surface, never an overwrite of bound bytes). Manifest size/checksum/prerequisites need
-- not exist at reserve time; this binds them before chunks are accepted.
UPDATE recovery_captures
SET manifest_bound = true,
    byte_size = @byte_size,
    checksum = @checksum,
    chunk_count = @chunk_count,
    prerequisite_shas = @prerequisite_shas,
    updated_at = now()
WHERE id = @id
  AND (manifest_bound = false OR (byte_size = @byte_size AND checksum = @checksum
    AND COALESCE(prerequisite_shas, '{}'::text[]) = COALESCE(@prerequisite_shas::text[], '{}'::text[])))
RETURNING *;

-- name: InsertCaptureChunk :exec
-- D4: one ordered, AAD-sealed byte chunk. Inserted inside the single bounded upload
-- transaction M2 owns, alongside the ready transition, so chunks and ready become durable
-- together. sealed is the ciphertext; length is the plaintext byte count for that chunk.
INSERT INTO recovery_capture_chunks (capture_id, chunk_index, length, sealed)
VALUES (@capture_id, @chunk_index, @length, @sealed);

-- name: MarkCaptureReady :one
-- D4: the atomic ready transition to 'available', stamping the expiry that begins at
-- durable capture (never at the earlier reservation). Gated on a bound manifest so a
-- capture can never be advertised ready without its verified byte identity (returns zero
-- rows otherwise).
UPDATE recovery_captures
SET state = 'available', expires_at = @expires_at, updated_at = now()
WHERE id = @id AND manifest_bound = true AND state = 'uploading'
RETURNING *;

-- name: MarkCaptureState :one
-- D4: move a capture to a non-ready lifecycle state (uploading / needs_action /
-- discarded) with an optional bounded reason. Used to record a bounded, sanitized
-- oversized/quota/transport/integrity reason on needs_action, or to mark an upload in
-- progress. reason is nullable (sqlc.narg) so a state with no reason clears it.
UPDATE recovery_captures
SET state = @state, reason = sqlc.narg('reason'), updated_at = now()
WHERE id = @id
RETURNING *;

-- name: MarkCaptureFailed :one
-- The upload-failure write: needs_action with a bounded reason, but ONLY from a state an upload can
-- still be in. The state guard is the write's own compare-and-set, so a discard, expiry or success
-- that commits between the caller's read and this write is never overwritten (and a discarded
-- capture is never revived by a later retry). Zero rows: the capture moved on; nothing was written.
UPDATE recovery_captures
SET state = 'needs_action', reason = sqlc.narg('reason'), updated_at = now()
WHERE id = @id AND state IN ('preparing', 'uploading', 'needs_action')
RETURNING *;

-- name: GetCaptureForOwner :one
-- D6: strict owner-scoped by-id read of one capture. The (id, run_id, user_id) triple is
-- the owner-authorization seam every metadata/download path funnels through — an admin
-- viewing a foreign run is refused because user_id will not match.
SELECT * FROM recovery_captures
WHERE id = @id AND run_id = @run_id AND user_id = @user_id;

-- name: ListCapturesForRunOwner :many
-- D7: every retained capture for one run, owner-scoped, oldest-first. Feeds the run's
-- Recovery archives section (all states shown, not gated on availability).
SELECT sqlc.embed(c), p.id AS closure_id, p.state AS closure_state,
    p.reason AS closure_reason, p.pin_ref, p.pin_tip, p.absent_since,
    p.cleanup_exhausted_at, p.updated_at AS closure_updated_at
FROM recovery_captures c
LEFT JOIN recovery_prerequisite_closures p
    ON p.capture_id = c.id AND p.user_id = c.user_id AND p.run_id = c.run_id
    AND p.hold_id = c.hold_id
    AND p.repo_id = (SELECT h.repo_id FROM recovery_custody_holds h WHERE h.id = c.hold_id)
    AND p.checksum = c.checksum AND p.prerequisite_shas = c.prerequisite_shas
WHERE c.run_id = @run_id AND c.user_id = @user_id
ORDER BY c.created_at;

-- name: ListCaptureChunks :many
-- D4: the ordered chunk inventory for a download stream. The caller reads chunks in
-- chunk_index order, decrypts each with its AAD, and streams the plaintext without
-- buffering the whole bundle. Owner authorization is enforced upstream by
-- GetCaptureForOwner before this read.
SELECT capture_id, chunk_index, length, sealed
FROM recovery_capture_chunks
WHERE capture_id = @capture_id
ORDER BY chunk_index;

-- name: GetRecoverySummaryForRun :one
-- D7: the per-run recovery aggregate, returning ONE row even when the run has zero
-- captures (aggregate query over recovery_captures = single group). `supported` is true
-- iff any custody hold ever existed for the run (a hold means a recovery-capable worker
-- claimed it; its absence is the legacy/unsupported case M5 renders honestly).
-- `has_open_hold` is the pending-custody signal. The per-state counts let M5 render the
-- section without gating on captures.length>=1. The EXISTS results are cast to boolean so
-- sqlc types them as usable bools (an uncast EXISTS types as interface{}).
SELECT
    (EXISTS (SELECT 1 FROM recovery_custody_holds h
        WHERE h.run_id = @run_id AND h.user_id = @user_id))::boolean AS supported,
    (EXISTS (SELECT 1 FROM recovery_custody_holds h
        WHERE h.run_id = @run_id AND h.user_id = @user_id AND h.state = 'open'))::boolean AS has_open_hold,
    count(c.id) AS capture_count,
    count(*) FILTER (WHERE c.state = 'preparing') AS preparing_count,
    count(*) FILTER (WHERE c.state = 'uploading') AS uploading_count,
    count(*) FILTER (WHERE c.state = 'available') AS available_count,
    count(*) FILTER (WHERE c.state = 'needs_action') AS needs_action_count,
    count(*) FILTER (WHERE c.state = 'expired') AS expired_count,
    count(*) FILTER (WHERE c.state = 'discarded') AS discarded_count
FROM recovery_captures c
WHERE c.run_id = @run_id AND c.user_id = @user_id;

-- name: RunHasAvailableCapture :one
-- issue #1418: does this run (owner-scoped) have a recovery capture ready to export? The
-- needs_landing derivation's capture half; keyed on the run's OWNER, riding
-- idx_recovery_captures_run_owner (run_id, user_id).
SELECT EXISTS (
    SELECT 1 FROM recovery_captures c
    WHERE c.run_id = @run_id AND c.user_id = @user_id AND c.state = 'available'
)::boolean;

-- name: ReleaseCustodyHold :execrows
-- D3: the PER-HOLD RELEASE mechanism. Nulls both live FKs (dropping the ON DELETE RESTRICT
-- that blocks worker/run teardown), flips state to 'released' and stamps released_at, for the
-- ONE hold named by @id. Idempotent: a second call moves zero rows (the hold is no longer
-- open). Captures survive (hold_id -> capture is ON DELETE RESTRICT, and this never deletes
-- the hold). The immutable provenance columns are untouched. This is the reconciler's release:
-- it releases EXACTLY the hold ListReleasableCustodyHolds qualified, so a sibling
-- older-generation orphan hold on the same run is never collaterally released (the multi-hold
-- hazard documented on ListReleasableCustodyHolds).
--
-- PRD #1392 M1 (D3): release_evidence records WHY this release was warranted — the
-- reconciler passes the per-hold class ListReleasableCustodyHolds now computes ('publication'
-- for a completed-run backstop, 'archive' for a ready capture). CHECK-constrained to the five
-- classes (migration 00232).
-- Worker retry exhaustion and memory pressure require an owner decision even with an available archive.
-- Lock the run before updating its hold, matching the lifecycle's run-before-hold order.
-- Read status from the locked tuple: if exhaustion commits while this statement waits,
-- locked_run observes it and the delayed reconciler candidate moves zero rows.
WITH locked_run AS MATERIALIZED (
    SELECT r.id, r.status, r.recovery_wait_cause, r.recovery_retry_not_before
    FROM runs r
    JOIN recovery_custody_holds h ON h.run_id = r.id
    WHERE h.id = @id
    FOR UPDATE OF r
)
UPDATE recovery_custody_holds AS target
SET live_worker_id = NULL, live_run_id = NULL, state = 'released',
    release_evidence = @release_evidence,
    released_at = now(), updated_at = now()
WHERE target.id = @id AND target.state = 'open' AND NOT target.inventory_guarded
  AND NOT EXISTS (
      SELECT 1 FROM locked_run r
      WHERE r.status = 'recovery_wait'
        AND (r.recovery_wait_cause IN ('worker_requeue_exhausted', 'worker_memory_pressure', 'retained_recovery_exhausted', 'retained_recovery_adoption_failed', 'retained_continuation_unwitnessed')
             OR (r.recovery_wait_cause IN ('data_volume_full', 'anthropic_spend_limit') AND r.recovery_retry_not_before IS NULL))
  );

-- name: LockCaptureForOwner :one
-- #4628: the capture row lock the owner discard takes as its OWN statement, before it asks
-- CaptureHasActiveFreshResume. A fresh-resume Start takes the capture FOR SHARE and commits a pending
-- row; the EXISTS guard inside DiscardCaptureForOwner shares one snapshot with its FOR UPDATE, which
-- was taken before the wait, so it could not see that row. Locking first and checking in a following
-- statement reads a post-wait snapshot.
SELECT rc.id FROM recovery_captures rc
WHERE rc.id = @id AND rc.run_id = @run_id AND rc.user_id = @user_id
FOR UPDATE;

-- name: DiscardCaptureForOwner :one
-- #4628: a capture a pending or claimed fresh resume references is not discarded (0 rows). The
-- NOT EXISTS here is only a backstop: it is not race-free on its own (see LockCaptureForOwner), so
-- the service locks the capture and checks CaptureHasActiveFreshResume in separate statements first.
-- D7: owner-initiated explicit discard of one capture. Deletes its byte chunks (freeing
-- storage) and marks the capture 'discarded' in ONE statement — the data-modifying del CTE
-- always runs to completion, and :execrows reports the capture UPDATE's row count (1 when
-- owned, 0 for a foreign/absent id). The capture row is retained (audit), only its bytes go.
WITH owned AS (
    SELECT rc.id FROM recovery_captures rc
    WHERE rc.id = @id AND rc.run_id = @run_id AND rc.user_id = @user_id
      AND NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.capture_id = rc.id AND frt.state IN ('pending', 'claimed'))
    FOR UPDATE
), discarded AS (
    UPDATE recovery_captures c SET state = 'discarded', updated_at = now()
    WHERE c.id IN (SELECT id FROM owned) RETURNING c.id
), del AS (
    DELETE FROM recovery_capture_chunks WHERE capture_id IN (SELECT id FROM discarded)
)
SELECT count(*)::bigint FROM discarded;

-- name: ExpireReadyCaptures :execrows
-- D4: the retention-enforcement sweep. Moves 'available' captures past their expires_at to
-- 'expired' AND reclaims their bytes — the encrypted chunk rows of the expired captures are
-- deleted in the SAME statement, so a capture past its retention window no longer costs the
-- instance/owner byte storage. Scoped to available+expired-at-past so it NEVER touches an open
-- hold, a pending (preparing/uploading) capture, or a needs_action capture — a ready
-- artifact's TTL must not expire uncaptured custody. The capture METADATA row is kept in state
-- 'expired' (audit + an honest owner-visible state); only its bytes go.
--
-- #4628: the NOT EXISTS below reads the statement snapshot, which a FOR UPDATE wait does not
-- refresh, so unlike the owner discard it is not race-free against a Start that commits a pending
-- row while this statement waits. It does not need to be: Start only selects a capture whose
-- expires_at is more than 30 minutes ahead, and this sweep only touches expires_at < now.
--
-- Ordered exactly like DiscardCaptureForOwner so the whole thing is ONE atomic statement:
-- `expiring` SELECTs the target ids under one snapshot, `del` deletes their chunks, and the
-- final UPDATE flips exactly those ids to 'expired'. Because every CTE reads that same
-- snapshot, a partially-expired capture can never leave orphan chunks or a chunk-less
-- 'available' row, and :execrows reports the capture UPDATE's row count (not the chunk
-- deletes'). Custody is NEVER touched — expiry is a capture-artifact operation, never a custody
-- release (an expired capture whose hold is still open stays retained per D3).
WITH expiring AS (
    SELECT rc.id AS capture_id FROM recovery_captures rc
    WHERE rc.state = 'available' AND rc.expires_at IS NOT NULL AND rc.expires_at < @now
      AND rc.local_replica_worker_id IS NULL
      AND NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.capture_id = rc.id AND frt.state IN ('pending', 'claimed'))
    ORDER BY rc.id FOR UPDATE
),
del AS (
    DELETE FROM recovery_capture_chunks
    WHERE capture_id IN (SELECT expiring.capture_id FROM expiring)
)
UPDATE recovery_captures c
SET state = 'expired', updated_at = now()
WHERE c.id IN (SELECT expiring.capture_id FROM expiring)
  AND c.state = 'available' AND c.local_replica_worker_id IS NULL AND c.expires_at < @now;

-- name: ExpireStalledUploads :execrows
-- PRD #1296 D3/D4: the upload-retry-window sweep — the LIVE consumer of
-- UZI_RECOVERY_UPLOAD_RETRY_WINDOW. A healthy upload advances a reserved capture from
-- 'preparing' to 'available' within seconds, so a capture still in a NON-TERMINAL upload
-- state (preparing/uploading) whose reserve time is older than the operator's window has
-- genuinely stalled. created_at is the reserve anchor (the upload never restamps it), so a
-- capture unreserved-to-ready for longer than the window is the stall this surfaces. It flips
-- the capture to 'needs_action' with a specific reason so the owner sees a retain-and-decide
-- artifact, stamping updated_at.
--
-- RETAINS THE SOURCE (D3): needs_action is a NON-RELEASING state and this query NEVER touches
-- the custody hold, so the last copy is held until capture succeeds or the owner explicitly
-- discards — ListReleasableCustodyHolds does not qualify a needs_action-only hold. Scoped to
-- the two non-terminal upload states so it NEVER touches an available/expired/discarded/
-- already-needs_action capture. The caller DISABLES this pass when the window is non-positive
-- (the sweep's >0 guard); the query itself is always time-bounded by @retry_window.
UPDATE recovery_captures
SET state = 'needs_action', reason = 'upload_retry_window_exhausted', updated_at = now()
WHERE state IN ('preparing', 'uploading')
  AND created_at < now() - @retry_window::interval;

-- name: ListReleasableCustodyHolds :many
-- PRD #1296 M4 (D3): the custody-release RECONCILER's candidate set — OPEN holds whose
-- release is now WARRANTED but was never applied (e.g. the best-effort terminal release in
-- SetState failed after a full publication, leaving the live FKs set and blocking teardown).
-- Release is warranted ONLY when the recorded disposition proves THIS hold's work is durable.
--
-- MULTI-HOLD HAZARD (why this is PER-HOLD and generation-aware): a run can carry MORE THAN
-- ONE open hold. A cross-worker re-claim after a transient worker loss opens a second hold
-- (generation 2, a different live_worker_id) while the crashed worker's generation-1 hold
-- stays open and never released. Generation 2 typically reseeds from the default branch, so
-- generation 1's committed work is NOT in generation 2's tree — the generation-1 hold
-- protects the ONLY copy of that work. So a per-hold candidate set must never qualify an
-- OLDER-generation orphan on the strength of a NEWER generation's disposition:
--   (a) the hold's run is 'completed' AND h.generation = r.claim_generation — only the
--       generation that actually completed/published published its head (full publication,
--       D3). runs.claim_generation is the LATEST generation; an older orphaned hold on the
--       same completed run has h.generation < claim_generation and is NOT releasable via this
--       path (its uncaptured committed work would otherwise be dropped); or
--   (b) a READY capture ('available') exists for THIS hold (c.hold_id = h.id) — the source
--       covered by THIS hold is durably archived, which releases THIS hold's custody (D3).
--       This is already a strict per-hold test, so a sibling hold's ready capture never
--       qualifies it.
-- Source-only failed/cancelled/partial/running/queued holds remain open. A ready capture
-- qualifies its exact legacy hold via (b), even before run completion.
-- Returns oldest-first for stable reconcile order;
-- the reconciler releases the SPECIFIC selected hold by id (ReleaseCustodyHold), so selection
-- and release agree per-hold and a sibling hold is never collaterally released.
--
-- PRD #1392 M1 (D3): `reason` is the per-hold RELEASE-EVIDENCE class the reconciler stamps
-- when it releases this hold, so the stored evidence matches the qualifier that selected it:
-- 'publication' when the completed-run backstop (a) qualifies it (the generation that
-- published its head), else 'archive' (its source is durably captured). The CASE mirrors the
-- WHERE's two disjuncts and prefers publication when both hold; a selected hold always
-- satisfies at least one disjunct, so `reason` is never a spurious 'archive' on a hold that
-- only the completed backstop qualified.
SELECT h.*,
    CASE
        WHEN EXISTS (SELECT 1 FROM runs r
                       WHERE r.id = h.run_id
                         AND r.status = 'completed'
                         AND h.generation = r.claim_generation)
            THEN 'publication'
        ELSE 'archive'
    END::text AS reason
FROM recovery_custody_holds h
WHERE h.state = 'open' AND NOT h.inventory_guarded
  -- Archive readiness cannot implicitly resolve an owner-held recovery decision,
  -- including an older available capture alongside a newer upload for this hold.
  AND NOT EXISTS (SELECT 1 FROM runs r
                    WHERE r.id = h.run_id
                      AND r.status = 'recovery_wait'
                      AND (r.recovery_wait_cause IN ('worker_requeue_exhausted', 'worker_memory_pressure', 'retained_recovery_exhausted', 'retained_recovery_adoption_failed', 'retained_continuation_unwitnessed')
                           OR (r.recovery_wait_cause IN ('data_volume_full', 'anthropic_spend_limit') AND r.recovery_retry_not_before IS NULL)))
  AND (
      EXISTS (SELECT 1 FROM runs r
                WHERE r.id = h.run_id
                  AND r.status = 'completed'
                  AND h.generation = r.claim_generation)
      OR EXISTS (SELECT 1 FROM recovery_captures c
                   WHERE c.hold_id = h.id AND c.state = 'available')
  )
ORDER BY h.created_at ASC;

-- name: CountOpenCustodyHoldsForWorker :one
-- PRD #1296 M4 (D3): the DeleteWorker custody guard's predicate — how many OPEN custody
-- holds name this worker as their LIVE holder. Non-zero refuses the delete (deleting the
-- worker cascades hosted_worker_tokens, and a preauthorized upload may still need that
-- token to authenticate), so the caller surfaces the count of affected captures and
-- requires an explicit discard decision before the source's last authenticated retry path
-- is destroyed. Reads the same live_worker_id FK the M4 teardown DELETE skip predicate does.
-- OWNER-SCOPED (@user_id): the hold carries user_id, and DeleteWorker runs this BEFORE the
-- owner-scoped DeleteWorkerForUser, so without the owner filter a FOREIGN owner's held worker
-- would return a non-zero count and leak its existence + hold count as a 409 instead of the
-- 404 every other sibling ownership check yields. A non-owner therefore counts 0 and falls
-- through to the 404 (ErrWorkerNotFound) path.
SELECT count(*) FROM recovery_custody_holds
WHERE live_worker_id = @worker_id::uuid AND user_id = @user_id AND state = 'open';

-- name: ListOpenCustodyHoldsForWorker :many
-- #3921: names the holds CountOpenCustodyHoldsForWorker counts, for the DeleteWorker 409
-- body. The predicate is byte-identical to the count's (live holder, owner-scoped, open),
-- so the listing and the total cannot disagree about which holds block the delete. Capped at
-- 10, oldest first (the #3390 ListWorkerNonTerminalRuns precedent); the caller's total comes
-- from the count. recovery_custody_holds.run_id has no FK to runs, so the join is LEFT and
-- owner-scoped: a missing run yields empty kind/title instead of dropping the hold.
SELECT h.id, h.run_id, h.generation,
       COALESCE(r.kind, '')::text AS run_kind,
       COALESCE(r.title, r.issue_title, '')::text AS run_title
FROM recovery_custody_holds h
LEFT JOIN runs r ON r.id = h.run_id AND r.user_id = h.user_id
WHERE h.live_worker_id = @worker_id::uuid AND h.user_id = @user_id AND h.state = 'open'
ORDER BY h.created_at, h.id
LIMIT 10;

-- ════════════════════════════════════════════════════════════════════════════════════════
-- PRD #1349 M1: the ADDITIVE exact-generation and owner-disposition store contract. These
-- queries are the COMPLETE store-query layer M2 (park capture/post-clone evidence), M4
-- (server generation-safe lifecycle), M5 (owner hold API/CLI disposition) and M6 (web
-- surface + owner Slack episode alert) consume. They were introduced strictly ADDITIVELY by
-- M1 (existing queries UNTOUCHED, so M1 compiled standalone). M4 has since flipped every
-- capture-reserve/custody-release call site onto these exact-generation names and DELETED the
-- superseded generation-blind ReserveCapture / ReleaseCustodyForRunWorker queries, so those no
-- longer exist above (ReleaseCustodyHold, the reconciler's per-hold release, remains).
-- ════════════════════════════════════════════════════════════════════════════════════════

-- name: ReserveCaptureExact :one
-- PRD #1349 M1 (D1/D2): the GENERATION-EXACT reserve. Identical to ReserveCapture except the
-- hold-selection WHERE ALSO matches @generation, so a capture is bound to the ONE hold this
-- worker took at that exact claim generation (never a newer same-worker hold on the run). No
-- open hold owned by @original_worker_id AT @generation -> zero rows -> pgx.ErrNoRows -> not
-- authorized (fail closed), enforcing the D1 exact-identity invariant in-SQL. The ON CONFLICT
-- idempotency is unchanged: retrying the SAME (hold_id, idempotency_key) re-stamps updated_at
-- and returns the existing row, so a lost ACK re-reserves the same capture and a changed
-- source_sha under the same key never overwrites the frozen source. M2/M4 flip capture
-- reservation onto this in place of the generation-blind newest-hold ReserveCapture.
INSERT INTO recovery_captures
    (hold_id, run_id, user_id, original_worker_id, original_worker_identity,
     source_sha, attempted_head_sha, idempotency_key, state, coverage_digest)
SELECT h.id, @run_id, @user_id, @original_worker_id, @original_worker_identity::text,
       @source_sha, sqlc.narg('attempted_head_sha'), @idempotency_key, 'preparing', sqlc.narg('coverage_digest')::text
FROM recovery_custody_holds h
JOIN runs r ON r.id = h.run_id AND r.kind <> 'eval_holdout'
WHERE h.run_id = @run_id
  AND h.user_id = @user_id
  AND h.original_worker_id = @original_worker_id
  AND h.generation = @generation
  AND h.state = 'open'
ORDER BY h.created_at DESC
LIMIT 1
ON CONFLICT (hold_id, idempotency_key) DO UPDATE SET updated_at = now()
WHERE recovery_captures.coverage_digest IS NOT DISTINCT FROM EXCLUDED.coverage_digest
  AND recovery_captures.source_sha = EXCLUDED.source_sha
RETURNING *;

-- name: ReleaseCustodyHoldExact :execrows
-- PRD #1349 M1 (D1/D2/D3): the GENERATION-EXACT worker release. Nulls both live FKs (dropping
-- the ON DELETE RESTRICT that blocks worker/run teardown), flips state to 'released' and
-- stamps released_at, for the ONE open hold on @run_id at @generation held live by
-- @worker_id. Unlike ReleaseCustodyForRunWorker (which matches EVERY open hold on the run for
-- the worker), this settles EXACTLY the named generation — so a newer same-worker generation
-- can never release an older generation whose source it did not inherit (the D2 hazard). The
-- caller must have already established this generation's durable evidence (published head,
-- available archive, or verified no-output). Idempotent: a second call moves zero rows.
-- Captures survive; the immutable provenance columns are untouched.
--
-- PRD #1392 M1 (D3): release_evidence records WHY this release was warranted. The caller
-- supplies the class: the terminal-completion release passes 'publication'; the worker
-- Release endpoint passes an allowlisted request value ('publication' or 'forge_no_output');
-- the forge pre-clone park passes 'no_adopted_source' (a generation that never adopted a
-- source has nothing to prove against the forge). CHECK-constrained to the five classes
-- (migration 00232).
-- Recheck owner holds under the run lock before any legacy worker release.
WITH locked_run AS MATERIALIZED (
    SELECT r.id, r.status, r.recovery_wait_cause, r.recovery_retry_not_before
    FROM runs r WHERE r.id = @run_id
    FOR UPDATE OF r
)
UPDATE recovery_custody_holds
SET live_worker_id = NULL, live_run_id = NULL, state = 'released',
    release_evidence = @release_evidence,
    released_at = now(), updated_at = now()
WHERE run_id = @run_id
  AND generation = @generation
  AND live_worker_id = @worker_id::uuid
  AND state = 'open' AND NOT inventory_guarded
  AND NOT EXISTS (SELECT 1 FROM locked_run r WHERE r.status = 'recovery_wait'
      AND (r.recovery_wait_cause IN ('worker_requeue_exhausted', 'worker_memory_pressure', 'retained_recovery_exhausted', 'retained_recovery_adoption_failed', 'retained_continuation_unwitnessed')
           OR (r.recovery_wait_cause IN ('data_volume_full', 'anthropic_spend_limit') AND r.recovery_retry_not_before IS NULL)));

-- name: GetCustodyHoldForSettle :one
-- Issue #1582 M1: the exact hold the predecessor-settle endpoint names, scoped to its run so a
-- hold id from another run never resolves. The service checks generation / original worker /
-- state against the request and, for an already-released hold, compares the stored ancestry
-- audit identity for the idempotent acknowledgement. Read-only; the release itself is the
-- guarded single-statement ReleasePredecessorCustodyHoldByAncestry below.
SELECT * FROM recovery_custody_holds
WHERE id = @hold_id AND run_id = @run_id;

-- name: ReleasePredecessorCustodyHoldByAncestry :execrows
-- Issue #1582 M1: release ONE older-generation hold on a COMPLETED run whose work the api has
-- PROVEN (via the forge compare API, never the worker's opinion) is contained in the completed
-- branch head. The audit columns record the candidates the proof covered: pushed_sha is the
-- SUCCESSOR generation's acknowledged pushed head (what the completing generation pushed and
-- landed), source_sha the PREDECESSOR generation's journaled source, adopted_sha the tip the
-- successor adopted. Every guard is re-asserted in this one statement so a change between the
-- proof and the write moves ZERO rows (the caller then re-reads and answers state_changed):
--   * the hold: exact id + run + predecessor generation, taken by the caller worker, still open,
--     and strictly older than the successor generation;
--   * the run: still 'completed', still at the successor claim generation, still held by the
--     caller worker, on the SAME branch and the SAME completion instant (status_since) the
--     service captured before it asked the forge.
-- Stamps release_evidence='ancestry' with all six audit columns (migration 00251's CHECK
-- refuses an 'ancestry' row missing any of them). Nulls both live FKs like every release.
-- Never touches a sibling hold: the WHERE names exactly one id.
WITH cutoff AS (
    -- The successor generation's claim instant: its hold's created_at (ClaimRun inserts the
    -- hold in the same statement that bumps claim_generation), else, for a run whose successor
    -- took no hold, runs.claimed_at (ClaimRun stamps it with that same bump; the run guard
    -- below pins claim_generation to the successor, so it is that claim's instant). With
    -- neither, 'infinity' binds every capture.
    SELECT COALESCE(
        (SELECT min(s.created_at) FROM recovery_custody_holds s
         WHERE s.run_id = @run_id AND s.generation = @successor_generation::bigint),
        (SELECT r.claimed_at FROM runs r WHERE r.id = @run_id),
        'infinity'::timestamptz
    ) AS at
)
UPDATE recovery_custody_holds h
SET state = 'released',
    live_worker_id = NULL,
    live_run_id = NULL,
    release_evidence = 'ancestry',
    released_at = now(),
    updated_at = now(),
    release_pushed_sha = @pushed_sha::text,
    release_source_sha = @source_sha::text,
    release_adopted_sha = @adopted_sha::text,
    release_final_head_sha = @final_head_sha::text,
    release_successor_generation = @successor_generation::bigint,
    release_branch = @branch::text
WHERE h.id = @hold_id
  AND h.run_id = @run_id
  AND h.generation = @predecessor_generation::bigint
  AND h.original_worker_id = @worker_id::uuid
  AND h.state = 'open' AND NOT h.inventory_guarded
  AND h.generation < @successor_generation::bigint
  AND EXISTS (
      SELECT 1 FROM runs r
      WHERE r.id = h.run_id
        AND r.status = 'completed'
        AND r.claim_generation = @successor_generation::bigint
        AND r.worker_id = @worker_id::uuid
        AND r.branch = @branch::text
        AND r.status_since = @completed_since::timestamptz
  )
  -- The server-held candidate binding (issue #1582 M1 rework), re-asserted here with the SAME
  -- binding set as ListCaptureSourceShasForHold: when any BINDING capture exists under this
  -- hold, one of them must carry the source_sha being stamped. A binding capture is one
  -- created strictly before the successor generation's claim (the cutoff CTE); a capture
  -- reserved after it, a completion included, is ignored entirely, so a late reservation with
  -- a planted source can neither satisfy nor block the binding.
  AND (
      NOT EXISTS (SELECT 1 FROM recovery_captures c, cutoff
                  WHERE c.hold_id = h.id AND c.created_at < cutoff.at)
      OR EXISTS (SELECT 1 FROM recovery_captures c, cutoff
                 WHERE c.hold_id = h.id AND c.created_at < cutoff.at AND c.source_sha = @source_sha::text)
  );

-- name: ReleasePredecessorCustodyHoldByLiveAncestry :execrows
-- Issue #1751 M2: release ONE older-generation hold while the successor generation of the SAME
-- run is still LIVE on the SAME worker, once the api has PROVEN (via the forge, never the
-- worker's opinion) that the published target the successor pushed, the predecessor's
-- journaled source and the tip the successor adopted are each an ancestor of (or equal to) the
-- target's head. The target is the run's forge checkpoint ref (refs/uzi-checkpoints/<branch
-- authorized checkpoint key>) or the run branch; release_target names which and
-- release_branch the branch name the proof resolved. Every guard is re-asserted in this one
-- statement so a change between the proof and the write moves ZERO rows (the caller then
-- re-reads and answers state_changed):
--   * the hold: exact id + run + predecessor generation + owner, taken by the caller worker,
--     still open, and strictly older than the successor generation;
--   * the run: same owner, still in a LIVE status (the allowlist below), still at the
--     successor claim generation, still held by the caller worker with its claim unreleased,
--     on the SAME runs.branch the service captured before it asked the forge (NULL-safe: a
--     live issue run has none yet), frozen descriptor, kind and issue iid; a checkpoint
--     target must still equal the resolver-authorized key;
--   * the successor generation's OWN hold exists, is still open, and was taken by the same
--     worker: the durability backstop settle_live.go relies on (a live checkpoint ref can
--     still be advanced or, once the run ends with no open hold, deleted (PRD #1810), so the
--     predecessor's work stays in custody only through that hold; claim-time hold creation is
--     conditional on recovery capability, so a live claim alone does not prove it exists);
--   * the same server-held capture binding as ReleasePredecessorCustodyHoldByAncestry.
-- Stamps release_evidence='live_ancestry' with 00251's six audit columns plus release_target
-- (migration 00255's CHECK refuses a 'live_ancestry' row missing any of them). Nulls both live
-- FKs like every release. Never touches a sibling hold: the WHERE names exactly one id.
WITH cutoff AS (
    SELECT COALESCE(
        (SELECT min(s.created_at) FROM recovery_custody_holds s
         WHERE s.run_id = @run_id AND s.generation = @successor_generation::bigint),
        (SELECT r.claimed_at FROM runs r WHERE r.id = @run_id),
        'infinity'::timestamptz
    ) AS at
)
UPDATE recovery_custody_holds h
SET state = 'released',
    live_worker_id = NULL,
    live_run_id = NULL,
    release_evidence = 'live_ancestry',
    released_at = now(),
    updated_at = now(),
    release_pushed_sha = @published_sha::text,
    release_source_sha = @source_sha::text,
    release_adopted_sha = @adopted_sha::text,
    release_final_head_sha = @final_head_sha::text,
    release_successor_generation = @successor_generation::bigint,
    release_branch = @proven_branch::text,
    release_target = @target::text
WHERE h.id = @hold_id
  AND h.run_id = @run_id
  AND h.user_id = @user_id::uuid
  AND h.generation = @predecessor_generation::bigint
  AND h.original_worker_id = @worker_id::uuid
  AND h.state = 'open' AND NOT h.inventory_guarded
  AND h.generation < @successor_generation::bigint
  AND EXISTS (
      SELECT 1 FROM runs r
      WHERE r.id = h.run_id
        AND r.user_id = @user_id::uuid
        AND r.status IN ('claimed', 'running', 'awaiting_approval', 'awaiting_input')
        AND r.claim_generation = @successor_generation::bigint
        AND r.worker_id = @worker_id::uuid
        AND r.claim_released_at IS NULL
        AND r.branch IS NOT DISTINCT FROM sqlc.narg('captured_branch')::text
        AND r.kind = @kind::text
        AND r.issue_iid IS NOT DISTINCT FROM sqlc.narg('issue_iid')::bigint
        AND r.checkpoint_coordinates IS NOT DISTINCT FROM sqlc.narg('captured_coordinates')::jsonb
        AND (r.checkpoint_coordinates IS NULL
             OR fn_checkpoint_coordinates(r) = r.checkpoint_coordinates)
        AND (@target::text <> 'checkpoint' OR (
            (r.kind <> 'task' OR r.checkpoint_coordinates IS NOT NULL)
            AND fn_checkpoint_coordinates(r)->>'checkpoint_key' = @proven_branch::text
        ))
      -- FOR SHARE (here and on the successor hold below): PostgreSQL re-checks a concurrent
      -- change only on the UPDATE's target row, not on rows a subquery merely reads. Locking
      -- them makes a terminal completion (or a successor-hold settlement) either wait for this
      -- release, or, when it committed first, re-evaluate these predicates on the committed
      -- row, so the two can never pass each other.
      FOR SHARE
  )
  AND EXISTS (
      SELECT 1 FROM recovery_custody_holds s
      WHERE s.run_id = h.run_id
        AND s.user_id = @user_id::uuid
        AND s.generation = @successor_generation::bigint
        AND s.original_worker_id = @worker_id::uuid
        AND s.state = 'open'
      FOR SHARE
  )
  AND (
      NOT EXISTS (SELECT 1 FROM recovery_captures c, cutoff
                  WHERE c.hold_id = h.id AND c.created_at < cutoff.at)
      OR EXISTS (SELECT 1 FROM recovery_captures c, cutoff
                 WHERE c.hold_id = h.id AND c.created_at < cutoff.at AND c.source_sha = @source_sha::text)
  );

-- name: ListCaptureSourceShasForHold :many
-- Issue #1582 M1 rework: the source_sha values of the BINDING recovery captures under ONE
-- hold — the server-held facts the predecessor-settle request's source_sha must match (a
-- capture's source_sha is the predecessor generation's committed head H, recorded when the
-- capture was reserved). A binding capture is one created strictly BEFORE the successor
-- generation's claim: that generation's hold's created_at on the same run (the earliest, should
-- there be several), else runs.claimed_at, else no cutoff (every capture binds). A capture
-- reserved after the successor claimed, for example after its completion, is ignored entirely,
-- so the worker cannot plant a source to bind to. Every capture state counts (a discarded or
-- expired capture still records the H the predecessor reserved it for). Empty when no binding
-- capture exists; the service then has nothing to bind to. The guarded
-- ReleasePredecessorCustodyHoldByAncestry re-asserts this exact set.
SELECT DISTINCT c.source_sha FROM recovery_captures c
WHERE c.hold_id = @hold_id
  AND c.created_at < COALESCE(
      (SELECT min(s.created_at) FROM recovery_custody_holds s
       WHERE s.run_id = @run_id AND s.generation = @successor_generation::bigint),
      (SELECT r.claimed_at FROM runs r WHERE r.id = @run_id),
      'infinity'::timestamptz
  )
ORDER BY c.source_sha;

-- name: GetSettleCompletionPermitHead :one
-- Issue #1582 M1 rework: the head of the completion permit an INTERLOCKED run's completion
-- consumed — the server-held fact the predecessor-settle request's pushed_sha (the SUCCESSOR
-- generation's acknowledged pushed head) must match. completeRunWithPermitLease consumes one permit
-- for (run, the LOCKED row's contract_revision, head) in the same transaction that writes
-- 'completed', fenced to the completing worker. InvalidatePriorCompletionPermits also stamps
-- consumed_at, but only on revisions BELOW the one a decision bumped to, so a consumed permit
-- at the run's current revision was consumed by a completion. The ORDER BY/LIMIT only makes
-- the read deterministic; it does not assert that several such permits exist.
-- pgx.ErrNoRows when none exists (a non-interlocked run never has one).
SELECT head FROM run_completion_permits
WHERE run_id = @run_id
  AND contract_revision = @contract_revision
  AND issued_by_worker_id = @worker_id::uuid
  AND consumed_at IS NOT NULL
ORDER BY consumed_at DESC, id DESC
LIMIT 1;

-- name: ListCustodyHoldsForWorkerRun :many
-- PRD #1349 M1 (D3): the caller worker's OWN open holds on a run, for the worker-facing
-- post-clone generation-exact inventory (M2). Scoped to holds this worker ORIGINALLY took
-- (original_worker_id = @worker_id) so a cross-worker reclaim never sees the crashed worker's
-- holds. Returns the hold id + generation plus a per-hold capture summary: has_available_capture
-- (a ready archive already covers this hold's source) and capture_state (the latest capture's
-- lifecycle state, '' when the hold has no capture yet). The worker uses this to decide, per
-- generation, whether its source is already durable before it re-attempts capture/release.
SELECT
    h.id,
    h.generation,
    h.inventory_guarded,
    (EXISTS (SELECT 1 FROM recovery_captures c
        WHERE c.hold_id = h.id AND c.state = 'available'))::boolean AS has_available_capture,
    COALESCE((SELECT c.state FROM recovery_captures c
        WHERE c.hold_id = h.id
        ORDER BY c.created_at DESC, c.id DESC
        LIMIT 1), '')::text AS capture_state
FROM recovery_custody_holds h
WHERE h.run_id = @run_id
  AND h.original_worker_id = @worker_id::uuid
  AND h.state = 'open'
ORDER BY h.created_at ASC;

-- name: CountOpenHoldsForOwnedRun :one
-- Issue #3431: the run-wide count of open custody holds (every worker, every generation) for a
-- run the caller's owner owns. Authorized on runs.user_id; the count deliberately carries no
-- hold-level user filter. pgx.ErrNoRows when the run is unknown or foreign.
SELECT r.id AS run_id,
       (SELECT count(*) FROM recovery_custody_holds h
         WHERE h.run_id = r.id AND h.state = 'open')::bigint AS open_holds
FROM runs r
WHERE r.id = @run_id AND r.user_id = @user_id;

-- name: ListCustodyHoldsForOwner :many
-- PRD #1349 M1 (D7): the owner-scoped, bounded hold list the web Workers surface and the
-- `uzi run recovery` CLI render (M5/M6). OWNER-scoped by @user_id, with OPTIONAL run/worker/
-- state narg filters (a NULL narg disables that filter). It returns the exact hold identity
-- (id, run_id, generation), lifecycle state, timestamps, and the OPAQUE original_worker_id
-- UUID, plus a BOUNDED owner-safe worker display name LEFT-JOINed from workers.name (NULL ->
-- '' when the worker row is gone). It NEVER returns original_worker_identity (raw provenance,
-- D7). The per-hold capture summary (has_available_capture, latest capture_state) lets the
-- surface classify a hold (active protection / capture in progress / archive available /
-- needs attention) without a second query.
--
-- run_status, recovery_wait_cause, attention and decision_needed come from the
-- recovery_custody_hold_facts view, the SQL policy authority (ADR-2445 D2): attention tells
-- `active` (an OPEN hold whose run is still running/claimed, healthy protection, no owner
-- decision) from `source_only` (an OPEN hold whose run is terminal and carries no capture, a
-- source needing an owner decision). Go consumes these facts rather than re-deriving them.
-- run_status is NOT added to the frozen RecoveryCustodyHoldDTO wire shape; it never reaches
-- the SPA/CLI JSON. Ordered oldest-first for a stable list.
--
-- checkpoint_ref/checkpoint_tip/checkpoint_state (PRD #1810 M3, D3) name where the run's
-- published checkpoint lives on origin while it is retained: the branch checkpoint ref, or the
-- run's refs/uzi-recovery/<run id> once supersession moved it. NULL when the run has no live
-- retention record (none, or deleted/abandoned). checkpoint_retentions is keyed by run_id, so
-- the join adds no rows.
SELECT
    h.id,
    h.run_id,
    h.generation,
    h.state,
    h.created_at,
    h.updated_at,
    h.released_at,
    h.original_worker_id,
    h.terminal_record_rejection,
    h.inventory_guarded,
    h.final_disposition,
    h.final_capture_id,
    h.final_source_sha,
    h.final_coverage_digest,
    h.final_publication_id,
    h.completed_publication_receipt,
    h.completed_publication_reason,
    COALESCE(w.name, '')::text AS worker_name,
    f.has_available_capture, f.capture_state, f.run_status, f.recovery_wait_cause, f.attention, f.decision_needed,
    cr.ref AS checkpoint_ref,
    cr.tip AS checkpoint_tip,
    cr.state AS checkpoint_state
FROM recovery_custody_holds h
JOIN recovery_custody_hold_facts f ON f.id = h.id AND f.user_id = h.user_id
LEFT JOIN workers w ON w.id = h.original_worker_id AND w.user_id = h.user_id
LEFT JOIN checkpoint_retentions cr ON cr.run_id = h.run_id AND cr.user_id = h.user_id
    AND cr.state <> 'deleted' AND cr.state <> 'abandoned'
WHERE h.user_id = @user_id
  AND (sqlc.narg('run_id')::uuid IS NULL OR h.run_id = sqlc.narg('run_id')::uuid)
  AND (sqlc.narg('worker_id')::uuid IS NULL OR h.original_worker_id = sqlc.narg('worker_id')::uuid)
  AND (sqlc.narg('state')::text IS NULL OR h.state = sqlc.narg('state')::text)
ORDER BY h.created_at ASC;

-- name: GetCustodyAggregateForOwner :one
-- PRD #1349 M1 (D6/D10): the owner-level custody aggregate the board alert and one-per-episode
-- Slack DM read (M6). open_holds is total open custody; admission_counted_holds is the shared
-- admission-UNIT signal (ADR-2445, issue #4162: one run's holds on one original worker are one
-- unit). blocked_runs counts the owner's QUEUED code-publishing runs the ClaimRun custody
-- predicate currently refuses, i.e. exactly NOT(that clause): a run is blocked when its OWN open
-- holds (every open hold, counted or not) reach @custody_hold_limit (the hard per-run bound,
-- counted even when the owner is below the limit) OR the owner is AT/OVER the limit in units and
-- the run is not continuation-exempt. A non-positive @custody_hold_limit DISABLES the gate
-- exactly like the claim path, yielding 0.
-- The code-publishing kinds match ClaimRun's custody-hold CTE (issue/ci_fix/self_improve/prompt/
-- task/mr_rework). Issue #1751 / ADR-1751: a CONTINUATION-EXEMPT queued run (claim_generation >= 1
-- AND its own owner-scoped open-hold count at least 1 and below @custody_hold_limit, the per-run
-- bound that stops a never-started sweep loop) is NOT blocked by the owner arm — ClaimRun admits
-- it at/over the cap — so the owner arm excludes it with an expression logically equivalent, under the
-- hard per-run bound, to the one ClaimRun and GetCustodyAdmissionForRun use (parity: the aggregate, the pill and the claim agree).
-- Count columns are cast ::bigint so sqlc types them as int64, never interface{}.
-- Every column is table-qualified and @user_id carries an explicit ::uuid cast: this is a
-- SELECT over a single-row CTE, so sqlc's param-type inference cannot pick a single relation
-- for an untyped @user_id when both recovery_custody_holds and runs expose a user_id column
-- (it reports "column reference user_id is ambiguous"). The cast types the param directly.
WITH admission AS MATERIALIZED (
    SELECT fn_custody_admission_count(@user_id::uuid, @heartbeat_cutoff::timestamptz)::bigint AS counted
)
SELECT
    admission.counted::bigint AS admission_counted_holds,
    (SELECT count(*) FROM recovery_custody_holds h
        WHERE h.user_id = @user_id::uuid AND h.state = 'open')::bigint AS open_holds,
    (CASE
        -- Owner at/over the limit in units: a queued run is blocked unless it is continuation
        -- exempt, and a run at its own hold bound is blocked regardless.
        WHEN @custody_hold_limit::int > 0
             AND admission.counted >= @custody_hold_limit::int
        THEN (SELECT count(*) FROM runs r
                WHERE r.user_id = @user_id::uuid
                  AND r.status = 'queued'
                  AND r.kind IN ('issue', 'ci_fix', 'self_improve', 'prompt', 'task', 'mr_rework')
                  AND ((SELECT count(*) FROM recovery_custody_holds oh2
                          WHERE oh2.user_id = r.user_id AND oh2.run_id = r.id AND oh2.state = 'open') >= @custody_hold_limit::int
                       OR NOT (r.claim_generation >= 1
                               AND EXISTS (SELECT 1 FROM recovery_custody_holds oh
                                             WHERE oh.user_id = r.user_id AND oh.run_id = r.id AND oh.state = 'open'))))
        -- Owner below the limit: only the hard per-run bound blocks.
        WHEN @custody_hold_limit::int > 0
        THEN (SELECT count(*) FROM runs r
                WHERE r.user_id = @user_id::uuid
                  AND r.status = 'queued'
                  AND r.kind IN ('issue', 'ci_fix', 'self_improve', 'prompt', 'task', 'mr_rework')
                  AND (SELECT count(*) FROM recovery_custody_holds oh2
                         WHERE oh2.user_id = r.user_id AND oh2.run_id = r.id AND oh2.state = 'open') >= @custody_hold_limit::int)
        ELSE 0
     END)::bigint AS blocked_runs
FROM admission;

-- name: ListCustodyAdmissionMembersForOwner :many
-- Issue #2970: per-hold custody admission membership for the owner hold list, one row per
-- state='open' hold, plus (#4628) one synthetic row per reserved fresh-resume unit whose hold_id is
-- the transfer id and whose reason is fresh_reservation (counted=true). counted mirrors fn_custody_admission_count membership and reason names the
-- first matching cause (closed vocabulary, see migrations 00336 and 00427: same_run_group marks a
-- hold counted once with its run's representative hold on the same worker). Read-only visibility only:
-- admission accounting stays on fn_custody_admission_count. Callers pass the SAME
-- @heartbeat_cutoff as GetCustodyAggregateForOwner so both read one cutoff. Explicit casts type
-- the columns as uuid/bool/string, never interface{}.
SELECT m.hold_id::uuid AS hold_id, m.counted::boolean AS counted, m.reason::text AS reason
FROM fn_custody_admission_members(@user_id::uuid, @heartbeat_cutoff::timestamptz) m
ORDER BY m.hold_id;

-- name: DiscardCustodyHoldForOwner :execrows
-- PRD #1349 M1 (D7): owner-initiated EXACT hold discard. Marks the ONE named open hold
-- 'discarded' and nulls its live worker/run FKs (dropping the ON DELETE RESTRICT so ordinary
-- teardown can proceed), leaving the immutable provenance columns intact for audit. OWNER
-- SCOPE IS VERIFIED IN THE SQL (user_id = @user_id) in ADDITION to the handler's owner-or-404
-- gate, and the run/hold identity (run_id + id) is matched, so a foreign owner or a wrong
-- run/hold id settles zero rows. state='open' makes discard terminal + idempotent: a second
-- call, or a hold already released/discarded, moves zero rows and can never revive it.
-- Captures are settled separately (DiscardNonReadyCapturesForHold); an available archive is
-- NEVER touched here (archive deletion is a distinct owner choice, D7). Sibling holds and
-- generations are left untouched.
--
-- PRD #1392 M1 (D3): release_evidence is stamped 'owner_discard' — the class recording that
-- the owner explicitly discarded this hold's custody. The caller passes it as @release_evidence;
-- CHECK-constrained to the five classes (migration 00232).
UPDATE recovery_custody_holds
SET state = 'discarded', live_worker_id = NULL, live_run_id = NULL,
    release_evidence = @release_evidence, updated_at = now()
WHERE id = @hold_id AND run_id = @run_id AND user_id = @user_id AND state = 'open';

-- name: DiscardNonReadyCapturesForHold :execrows
-- PRD #1349 M1 (D7): the capture-settlement half of an owner hold discard. For ONE hold, marks
-- its preparing/uploading/needs_action captures 'discarded' and deletes their partial byte
-- chunks, NEVER touching an 'available' (ready) capture — a ready archive survives a hold
-- discard so the owner can still export it (D7/D9). Ordered exactly like DiscardCaptureForOwner
-- so the whole thing is ONE atomic statement: `targets` SELECTs the non-ready capture ids under
-- one snapshot, `del` deletes their chunks, and the final UPDATE flips exactly those ids to
-- 'discarded'. Because every CTE reads that same snapshot, a partially-settled capture can never
-- leave orphan chunks or a chunk-less non-terminal row, and :execrows reports the capture
-- UPDATE's row count (not the chunk deletes'). The caller runs this in the SAME transaction as
-- DiscardCustodyHoldForOwner, locking hold then captures in upload order (D7).
WITH targets AS (
    SELECT rc.id AS capture_id FROM recovery_captures rc
    WHERE rc.hold_id = @hold_id
      AND rc.state IN ('preparing', 'uploading', 'needs_action')
),
del AS (
    DELETE FROM recovery_capture_chunks
    WHERE capture_id IN (SELECT targets.capture_id FROM targets)
)
UPDATE recovery_captures c
SET state = 'discarded', updated_at = now()
WHERE c.id IN (SELECT targets.capture_id FROM targets);

-- name: ClaimCustodyEpisodeNotice :one
-- PRD #1349 M1 (D10): atomically claim the one-per-episode owner Slack DM slot, mirroring
-- ClaimVaultLockNotice. Backed by the additive custody_episode_notices table (migration 00226):
-- the FIRST caller to observe a blocked-custody episode for a user INSERTs the row and gets it
-- back; a concurrent second caller conflicts on the user_id PK, DO NOTHING returns no row
-- (pgx.ErrNoRows), so N api pods send EXACTLY ONE DM per episode (at-most-once dedup, the mark
-- is set before Notify runs). ClearCustodyEpisodeNotice re-arms it when the owner drops below
-- the limit, so a later crossing can notify afresh.
INSERT INTO custody_episode_notices (user_id, notified_at)
VALUES (@user_id, now())
ON CONFLICT (user_id) DO NOTHING
RETURNING user_id;

-- name: ClearCustodyEpisodeNotice :exec
-- PRD #1349 M1 (D10): re-arm the owner custody-episode notice by dropping the mark, mirroring
-- ClearVaultLockNotice. Called when the owner falls back below the custody-admission limit
-- (the episode closes), so a later re-crossing sends a fresh DM. Idempotent: a delete of a
-- missing row is a no-op.
DELETE FROM custody_episode_notices WHERE user_id = @user_id;

-- ════════════════════════════════════════════════════════════════════════════════════════
-- PRD #1349 M6: the owner custody-episode reconciler's find-owners reads. The one-per-episode
-- owner Slack DM (slacksvc.CustodyEpisodeReconciler, D10) coalesces the blocked-custody crossing
-- by owner, so it needs (a) the owners currently AT/OVER the admission limit to notify and
-- (b) the already-notified owners who have dropped BELOW it, to re-arm (clear) their episode
-- notice for a later crossing. Both key off the SAME admission-counted signal ClaimRun and
-- GetCustodyAggregateForOwner gate on. Added strictly ADDITIVELY (M1/M4/M5 queries UNTOUCHED).
-- ════════════════════════════════════════════════════════════════════════════════════════

-- name: ListOwnersOverCustodyLimit :many
-- PRD #1349 M6 (D10): the owners whose admission-counted open holds are AT/OVER the
-- admission limit — the crossing set the episode reconciler considers for a one-per-episode DM.
-- Grouped over owners with open holds; fn_custody_admission_count >= @custody_hold_limit
-- is the SAME predicate ClaimRun's custody-admission clause blocks on (ADR-2445), so a
-- notified owner is exactly one whose runs are (or can be) blocked. The reconciler then claims
-- at-most-once and reads GetCustodyAggregateForOwner for the exact DM facts, so this returns only
-- the user_id. Callers pass the custody_hold_limit admin setting (#3150), always 1..1000, and skip
-- the query when it cannot be read; a non-positive limit here would match every owner.
-- Owners with an outstanding fresh-resume transfer row are candidates too: the count carries their
-- reserved units (00535) even when every open hold was discarded.
SELECT o.user_id
FROM (SELECT h.user_id FROM recovery_custody_holds h WHERE h.state = 'open'
      UNION
      SELECT t.user_id FROM run_fresh_resumes t
      WHERE t.state IN ('pending', 'claimed', 'seeded', 'superseded')) o
WHERE fn_custody_admission_count(o.user_id, @heartbeat_cutoff::timestamptz) >= @custody_hold_limit::int;

-- name: ListOwnersWithClearedCustodyEpisode :many
-- PRD #1349 M6 (D10): the already-notified owners whose admission-counted holds have dropped
-- BELOW the admission limit — the episode has closed, so the reconciler clears their notice
-- (ClearCustodyEpisodeNotice) to re-arm a later re-crossing. A row in custody_episode_notices
-- means "already DM'd for this episode"; the shared admission count mirrors the same
-- admission signal, so this returns exactly the owners whose episode should re-arm. Returns only
-- the user_id; the reconciler clears each.
SELECT n.user_id
FROM custody_episode_notices n
WHERE fn_custody_admission_count(n.user_id, @heartbeat_cutoff::timestamptz) < @custody_hold_limit::int;

-- name: LockTerminalRejectionHolds :many
SELECT id FROM recovery_custody_holds
WHERE user_id = @user_id AND original_worker_id = @worker_id
  AND run_id = @run_id AND generation = @generation AND state = 'open'
ORDER BY id FOR UPDATE;

-- name: AnnotateTerminalRejectionHold :exec
UPDATE recovery_custody_holds SET terminal_record_rejection = 'mac_failure', updated_at = now()
WHERE id = @id AND terminal_record_rejection IS DISTINCT FROM 'mac_failure';

-- name: RetroTerminalRejectionReason :exec
UPDATE runs SET failure_reason = 'terminal record rejected after restart (MAC failure); completion is unverified; see run recovery for source custody'
WHERE id = @run_id AND user_id = @user_id AND worker_id = @worker_id
  AND claim_generation = @generation AND status = 'failed' AND fail_origin = 'worker_lost'
  AND failure_reason IS DISTINCT FROM 'terminal record rejected after restart (MAC failure); completion is unverified; see run recovery for source custody';

-- name: TerminalRejectionCustodySnapshot :one
WITH scoped AS MATERIALIZED (
    SELECT id, generation, state FROM recovery_custody_holds
    WHERE user_id = @user_id AND original_worker_id = @worker_id AND run_id = @run_id
), exact AS MATERIALIZED (
    SELECT * FROM scoped WHERE generation = @generation
), siblings AS MATERIALIZED (
    SELECT * FROM scoped WHERE generation <> @generation AND state = 'open'
)
SELECT
    (SELECT count(*) FROM exact)::bigint AS exact_count,
    (SELECT count(*) FROM siblings)::bigint AS sibling_count,
    (SELECT count(*) FROM exact WHERE state = 'open')::bigint AS open_count,
    (SELECT count(*) FROM exact WHERE state NOT IN ('released', 'discarded'))::bigint AS unsettled_count,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', id, 'state', state) ORDER BY id)
      FROM (SELECT * FROM exact ORDER BY id LIMIT 256) limited), '[]'::jsonb)::jsonb AS exact_holds,
    COALESCE((SELECT jsonb_agg(jsonb_build_object('id', id, 'generation', generation) ORDER BY id)
      FROM (SELECT * FROM siblings ORDER BY id LIMIT 256) limited), '[]'::jsonb)::jsonb AS sibling_holds;

-- name: ReleaseClaimCustodyNoAdoptedSource :execrows
-- Only finishRunClaim calls this before it can deliver a payload.
UPDATE recovery_custody_holds h SET
    state = 'released', live_worker_id = NULL, live_run_id = NULL,
    release_evidence = 'no_adopted_source',
    final_disposition = CASE WHEN h.inventory_guarded THEN 'no_adopted_source' ELSE NULL END,
    released_at = now(), updated_at = now()
WHERE h.run_id = @run_id AND h.generation = @generation AND h.live_worker_id = @worker_id::uuid
  AND h.state = 'open'
  AND EXISTS (SELECT 1 FROM runs r WHERE r.id = h.run_id AND r.status = 'claimed'
      AND r.worker_id = @worker_id::uuid AND r.claim_generation = @generation AND r.claim_released_at IS NULL)
  AND NOT EXISTS (SELECT 1 FROM recovery_captures c WHERE c.hold_id = h.id);

-- name: GetFinalInventoryHold :one
-- Serialize custody writers while permitting the upload's hold_id FK KEY SHARE
-- recheck after BindCaptureManifest and MarkCaptureReady in the stream transaction.
SELECT * FROM recovery_custody_holds
WHERE run_id = @run_id AND user_id = @user_id AND original_worker_id = @worker_id::uuid
  AND generation = @generation
ORDER BY id LIMIT 1 FOR NO KEY UPDATE;

-- name: GetFinalInventoryCapture :one
SELECT * FROM recovery_captures
WHERE id = @id AND hold_id = @hold_id AND run_id = @run_id AND user_id = @user_id
  AND original_worker_id = @worker_id::uuid
FOR UPDATE;

-- name: FenceUnacceptedInventoryCapture :execrows
-- The caller holds worker/run/hold/capture locks. Delete bytes only for the
-- guarded update's returned IDs, so a failed ownership/receipt guard deletes none.
WITH fenced AS (
    UPDATE recovery_captures c
    SET state = 'expired', reserved_bytes = NULL,
        reason = 'unaccepted_capture_replaced', updated_at = now()
    WHERE c.id = @id AND c.hold_id = @hold_id AND c.run_id = @run_id
      AND c.user_id = @user_id AND c.original_worker_id = @worker_id::uuid
      AND EXISTS (SELECT 1 FROM recovery_custody_holds h
        WHERE h.id = c.hold_id AND h.run_id = c.run_id AND h.user_id = c.user_id
          AND h.original_worker_id = @worker_id::uuid AND h.generation = @generation
          AND h.live_worker_id = @worker_id::uuid AND h.inventory_guarded AND h.state = 'open'
          AND h.final_disposition IS NULL AND h.final_capture_id IS NULL)
      AND NOT EXISTS (SELECT 1 FROM recovery_custody_holds h WHERE h.final_capture_id = c.id)
      AND NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.capture_id = c.id AND frt.state IN ('pending', 'claimed'))
    RETURNING c.id
), deleted AS (
    DELETE FROM recovery_capture_chunks WHERE capture_id IN (SELECT id FROM fenced)
    RETURNING capture_id
)
SELECT id FROM fenced WHERE (SELECT count(*) FROM deleted) >= 0;

-- name: ProtectFinalInventoryCapture :execrows
UPDATE recovery_captures c SET local_replica_worker_id = @worker_id::uuid,
    ready_retention_seconds = @retention_seconds::bigint, updated_at = now()
WHERE c.id = @id AND c.hold_id = @hold_id AND c.original_worker_id = @worker_id::uuid
  AND c.source_sha = @source_sha AND c.coverage_digest = @coverage_digest
  AND c.manifest_bound AND c.state = 'available' AND c.expires_at > clock_timestamp()
  AND COALESCE(cardinality(c.prerequisite_shas), 0) = 0
  AND EXISTS (SELECT 1 FROM recovery_custody_holds h WHERE h.id = c.hold_id
    AND h.inventory_guarded AND h.state = 'open' AND h.live_worker_id = @worker_id::uuid);

-- name: ReleaseFinalInventoryHold :execrows
UPDATE recovery_custody_holds h SET state = 'released', live_worker_id = NULL, live_run_id = NULL,
    final_disposition = @final_disposition::text, final_capture_id = sqlc.narg('final_capture_id')::uuid,
    final_source_sha = sqlc.narg('final_source_sha')::text, final_coverage_digest = @final_coverage_digest::text,
    release_evidence = @release_evidence::text, released_at = now(), updated_at = now()
WHERE h.id = @id AND h.run_id = @run_id AND h.user_id = @user_id
  AND h.generation = @generation AND h.original_worker_id = @worker_id::uuid
  AND h.live_worker_id = @worker_id::uuid AND h.inventory_guarded AND h.state = 'open'
  AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = h.run_id
    AND r.status = 'recovery_wait' AND r.recovery_wait_cause IN ('data_volume_full', 'anthropic_spend_limit')
    AND r.recovery_retry_not_before IS NULL)
  AND EXISTS (SELECT 1 FROM runs r WHERE r.id = h.run_id AND r.user_id = h.user_id
    AND (r.claim_generation > h.generation OR (r.claim_generation = h.generation AND
      (r.status IN ('completed', 'failed', 'cancelled') OR r.claim_released_at IS NOT NULL
        -- A forge_unreachable pre-clone park keeps its claim; only the worker's settled
        -- forge_no_output proof (empty inventory) may end that exact generation early.
        -- A publication-phase park holds unpublished source and never settles custody.
        OR (r.status = 'recovery_wait' AND r.recovery_wait_cause = 'forge_unreachable'
          AND r.recovery_wait_phase IS NULL
          AND @final_disposition::text = 'settled' AND @release_evidence::text = 'forge_no_output')
        OR (r.status = 'paused' AND r.hold_reason = 'repo_agent_source_unavailable'
          AND r.repo_agent_source_commit IS NULL
          AND @final_disposition::text = 'settled' AND @release_evidence::text = 'forge_no_output')))))
  AND (
    (@final_disposition::text = 'archive' AND @release_evidence::text = 'archive'
      AND EXISTS (SELECT 1 FROM recovery_captures c WHERE c.id = sqlc.narg('final_capture_id')::uuid
        AND c.hold_id = h.id AND c.run_id = h.run_id AND c.user_id = h.user_id
        AND c.original_worker_id = h.original_worker_id AND c.source_sha = sqlc.narg('final_source_sha')::text
        AND c.coverage_digest = @final_coverage_digest::text
        AND c.manifest_bound AND c.state = 'available' AND c.expires_at > clock_timestamp()
        AND COALESCE(cardinality(c.prerequisite_shas), 0) = 0
        AND c.local_replica_worker_id = h.original_worker_id AND c.ready_retention_seconds > 0))
    OR (@final_disposition::text = 'settled' AND sqlc.narg('final_capture_id')::uuid IS NULL
      AND sqlc.narg('final_source_sha')::text IS NULL
      AND @final_coverage_digest::text = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855'
      AND (@release_evidence::text = 'forge_no_output' OR
        (@release_evidence::text = 'publication' AND EXISTS (SELECT 1 FROM runs r
          WHERE r.id = h.run_id AND r.user_id = h.user_id AND r.status = 'completed'
            AND r.claim_generation = h.generation AND r.worker_id = h.original_worker_id))))
  );

-- name: ProtectFinalClosureCapture :execrows
-- Closure-bearing twin of ProtectFinalInventoryCapture: requires prerequisites and an
-- exact still-pinned closure bound to this capture.
-- Precondition: the caller holds the worker and run rows FOR UPDATE, the hold FOR NO KEY UPDATE,
-- the capture FOR UPDATE and the closure FOR UPDATE (closure last). The composite foreign key's KEY SHARE lock does not
-- serialize against closure state changes, so this query is only safe under those locks.
UPDATE recovery_captures c SET local_replica_worker_id = @worker_id::uuid,
    ready_retention_seconds = @retention_seconds::bigint, updated_at = now()
WHERE c.id = @id AND c.hold_id = @hold_id AND c.original_worker_id = @worker_id::uuid
  AND c.source_sha = @source_sha AND c.coverage_digest = @coverage_digest
  AND c.manifest_bound AND c.state = 'available' AND c.expires_at > clock_timestamp()
  AND cardinality(c.prerequisite_shas) > 0
  AND EXISTS (SELECT 1 FROM recovery_prerequisite_closures p WHERE p.id = @closure_id
    AND p.capture_id = c.id AND p.hold_id = c.hold_id AND p.state = 'pinned' AND p.absent_since IS NULL
    AND p.checksum = c.checksum AND p.prerequisite_shas = c.prerequisite_shas)
  AND EXISTS (SELECT 1 FROM recovery_custody_holds h WHERE h.id = c.hold_id
    AND h.inventory_guarded AND h.state = 'open' AND h.live_worker_id = @worker_id::uuid);

-- name: ReleaseFinalClosureHold :execrows
-- Archive-only release of a hold whose capture carries prerequisites, bound to its pinned closure.
-- Runs parked on an owner-only recovery_wait cause never release this way.
-- Precondition: the caller holds the worker and run rows FOR UPDATE, the hold FOR NO KEY UPDATE,
-- the capture FOR UPDATE and the closure FOR UPDATE (closure last). The composite foreign key's KEY SHARE lock does not
-- serialize against closure state changes, so this query is only safe under those locks.
UPDATE recovery_custody_holds h SET state = 'released', live_worker_id = NULL, live_run_id = NULL,
    final_disposition = 'archive', final_capture_id = @final_capture_id::uuid,
    final_source_sha = @final_source_sha::text, final_coverage_digest = @final_coverage_digest::text,
    release_evidence = 'prerequisite_closure', final_closure_id = @closure_id::uuid,
    released_at = now(), updated_at = now()
WHERE h.id = @id AND h.run_id = @run_id AND h.user_id = @user_id
  AND h.generation = @generation AND h.original_worker_id = @worker_id::uuid
  AND h.live_worker_id = @worker_id::uuid AND h.inventory_guarded AND h.state = 'open'
  AND EXISTS (SELECT 1 FROM runs r WHERE r.id = h.run_id AND r.user_id = h.user_id
    AND (r.claim_generation > h.generation OR (r.claim_generation = h.generation AND
      (r.status IN ('completed', 'failed', 'cancelled') OR r.claim_released_at IS NOT NULL)))
    AND NOT (r.status = 'recovery_wait' AND r.recovery_wait_cause IS NOT NULL
      AND (r.recovery_wait_cause IN ('worker_requeue_exhausted',
      'worker_memory_pressure', 'retained_recovery_exhausted', 'retained_recovery_adoption_failed', 'retained_continuation_unwitnessed')
           OR (r.recovery_wait_cause IN ('data_volume_full', 'anthropic_spend_limit') AND r.recovery_retry_not_before IS NULL))))
  AND EXISTS (SELECT 1 FROM recovery_captures c WHERE c.id = @final_capture_id::uuid
    AND c.hold_id = h.id AND c.run_id = h.run_id AND c.user_id = h.user_id
    AND c.original_worker_id = h.original_worker_id AND c.source_sha = @final_source_sha::text
    AND c.coverage_digest = @final_coverage_digest::text
    AND c.manifest_bound AND c.state = 'available' AND c.expires_at > clock_timestamp()
    AND cardinality(c.prerequisite_shas) > 0
    AND c.local_replica_worker_id = h.original_worker_id AND c.ready_retention_seconds > 0
    AND EXISTS (SELECT 1 FROM recovery_prerequisite_closures p WHERE p.id = @closure_id::uuid
      AND p.capture_id = c.id AND p.hold_id = h.id AND p.state = 'pinned' AND p.absent_since IS NULL
      AND p.checksum = c.checksum AND p.prerequisite_shas = c.prerequisite_shas));

-- name: RunHasGuardedInventoryHold :one
SELECT EXISTS (SELECT 1 FROM recovery_custody_holds
WHERE run_id = @run_id AND user_id = @user_id AND original_worker_id = @worker_id::uuid
  AND generation = @generation AND inventory_guarded)::boolean;

-- name: ListOpenCustodyHoldsForWorkers :many
-- Canonical facts for only the authorized input workers' open holds.
SELECT w.id AS worker_id, h.state, h.inventory_guarded,
       f.has_available_capture, f.capture_state, f.run_status, f.recovery_wait_cause, f.attention, f.decision_needed
FROM workers w
JOIN recovery_custody_holds h ON h.live_worker_id = w.id AND h.user_id = w.user_id
JOIN recovery_custody_hold_facts f ON f.id = h.id AND f.user_id = h.user_id
WHERE w.id = ANY(@worker_ids::uuid[]) AND h.state = 'open';

-- name: GetArchiveRedundancyView :one
-- Issue #2625: everything the published-redundancy claim is checked against, in one read: the
-- capture, its hold with the frozen completion identity, and the run. No lock of its own; the
-- service takes the worker, run, hold and capture locks first and reads this under them.
SELECT c.id AS capture_id, c.run_id, c.user_id, c.original_worker_id AS capture_worker_id,
    c.state AS capture_state, c.reason AS capture_reason, c.manifest_bound, c.source_sha, c.coverage_digest,
    COALESCE(c.prerequisite_shas, '{}')::text[] AS prerequisite_shas,
    c.redundancy_proof, c.redundancy_refused_at, c.redundancy_refusal,
    h.id AS hold_id, h.generation AS hold_generation, h.state AS hold_state,
    h.inventory_guarded, h.original_worker_id AS hold_worker_id, h.repo_id,
    h.completion_identity,
    r.status AS run_status, r.claim_generation AS run_generation, r.worker_id AS run_worker_id,
    r.completion_final_head, r.mr_iid AS run_mr_iid
FROM recovery_captures c
JOIN recovery_custody_holds h ON h.id = c.hold_id AND h.run_id = c.run_id AND h.user_id = c.user_id
JOIN runs r ON r.id = c.run_id AND r.user_id = c.user_id
WHERE c.id = @capture_id AND c.run_id = @run_id AND c.user_id = @user_id
    AND c.original_worker_id = @worker_id::uuid;

-- name: ExpireRedundantCapture :many
-- Issue #2625: the ONLY statement that writes reason 'published_redundant'. The caller holds the
-- worker, run, hold and capture locks and has re-verified the claim. Same shape as
-- FenceUnacceptedInventoryCapture: the guarded UPDATE returns the ids it flipped and the DELETE
-- removes chunks for those ids alone, so a row the guard or the WHERE refuses loses no bytes.
-- LEAST keeps expires_at in the past, so later updates of the expired final capture never trip the
-- guard's window arm; the local replica marker is cleared because the proof replaces it.
WITH flipped AS (
    UPDATE recovery_captures c
    SET state = 'expired', reason = 'published_redundant', reserved_bytes = NULL,
        expires_at = LEAST(c.expires_at, now()), local_replica_worker_id = NULL,
        redundancy_proof = @proof::jsonb, updated_at = now()
    WHERE c.id = @id AND c.hold_id = @hold_id AND c.run_id = @run_id AND c.user_id = @user_id
      AND c.original_worker_id = @worker_id::uuid AND c.state = 'available' AND c.manifest_bound
      AND c.coverage_digest = @coverage_digest::text AND c.source_sha = @source_sha::text
      AND EXISTS (SELECT 1 FROM recovery_custody_holds h JOIN runs r ON r.id = h.run_id AND r.user_id = h.user_id
        WHERE h.id = c.hold_id AND h.original_worker_id = @worker_id::uuid AND h.generation = @generation
          AND h.inventory_guarded AND h.state = 'released' AND h.completion_identity = @identity::jsonb
          AND r.status = 'completed' AND r.claim_generation = h.generation AND r.worker_id = h.original_worker_id
          AND r.completion_final_head = h.completion_identity->>'final_head')
      AND NOT EXISTS (SELECT 1 FROM run_fresh_resumes frt WHERE frt.capture_id = c.id AND frt.state IN ('pending', 'claimed'))
    RETURNING c.id
), deleted AS (
    DELETE FROM recovery_capture_chunks WHERE capture_id IN (SELECT id FROM flipped)
    RETURNING capture_id
)
SELECT id FROM flipped WHERE (SELECT count(*) FROM deleted) >= 0;

-- name: RecordArchiveRedundancyRefusal :execrows
-- Issue #2625: remember a forge-derived refusal so a repeat claim inside the cool-down is answered
-- without a forge call. Touches nothing else; the capture stays available under its own TTL.
UPDATE recovery_captures SET redundancy_refused_at = now(), redundancy_refusal = @reason::text
WHERE id = @id AND run_id = @run_id AND user_id = @user_id AND state = 'available'
    AND coverage_digest = @coverage_digest::text;
