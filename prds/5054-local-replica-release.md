# PRD #5054: Releasing a recovery final archive for expiry while its original worker exists

**Issues:** #5054
**Status:** Draft (design; awaiting owner decisions D1–D5)
**Priority:** Medium

Refs [ADR-2417](../adr/2417-guarded-local-retention.md) and #2625. This PRD changes an ADR-2417 decision, so implementation starts only after the owner approves the design.

## Progress

Proposed milestones for a future run, blocked on D1–D5 (details in [Proposed implementation milestones](#proposed-implementation-milestones)):

- [ ] M1 Store: the sole-copy trigger replacement, report and list queries, and their LiveDB tests
- [ ] M2 API: the report route, its lock ordering and reply classes
- [ ] M3 Worker: phased cleanup sync, the report intent store and its drains, and the D-op journal-less mode
- [ ] M4 Docs and changelog: the ADR-2417 amendment and dependent docs

## Questions this PRD answers

Issue #5054 asks:

- Should a recovery final capture become eligible for ready-retention expiry while its original worker row still exists, and on what evidence?
- What invariant does each option rely on?
- How do existing captures whose local journals are already gone qualify?
- How does a failed or cancelled run's final archive stay protected for as long as it is the only copy that matters?

Out of scope: published-redundancy early expiry (#2625) and retention or budget defaults.

## Current mechanism

All citations were verified at base `ea2ff44f9`. Migrations live under `api/internal/store/migrations/` and are cited by file name; queries are under `api/internal/store/queries/`.

### Sweep

- `ExpireReadyCaptures` is `recovery.sql:216-230`. It filters `local_replica_worker_id IS NULL` at `:219` and again at `:230`, and excludes captures with a pending or claimed fresh resume at `:220`.
- The sweep runs only while `RecoveryReadyRetention > 0` (`api/internal/workersvc/sweep.go:492-494`). The default is 7 days (`api/internal/config/config.go:1690`).

### Guard

- `00374_recovery_available_guard.sql:49-52` refuses to expire a hold's final capture while the marker is set or `expires_at > clock_timestamp()`:
  `) AND (OLD.local_replica_worker_id IS NOT NULL OR OLD.expires_at > clock_timestamp()) THEN`
- Its identity-stamped completion predicate (the redundancy branch) is `00374_recovery_available_guard.sql:26-38`, including `r.mr_iid::text = h.completion_identity->>'mr_iid'`.

### Completion stamps and schema facts

- Completion stamps head, MR and `report_only` independently (`api/internal/workersvc/service.go:5989-6001`).
- `runs.report_only` is `NOT NULL DEFAULT false` (`00114_run_report_only.sql:10`).
- `runs.worker_id` is `ON DELETE SET NULL` (`00020_workers_runs.sql:39`).
- `completion_identity` is immutable (`00318_completed_publication.sql:95`).
- `ready_retention_seconds` has `CHECK (ready_retention_seconds > 0)` (`00305_recovery_inventory.sql:11`).
- The marker column `local_replica_worker_id` has no foreign key (`00305_recovery_inventory.sql:10`).

### Marker writers

- `ProtectFinalInventoryCapture` (`recovery.sql:984`) and `ProtectFinalClosureCapture` (`recovery.sql:1040`) set the marker.
- Each runs in the same transaction as the hold release (`api/internal/recovery/final_inventory.go:179,190,201`; `api/internal/recovery/final_closure.go:428,441,453`).
- Released holds are frozen (`00409_repo_agent_source_hold_settle.sql:13-27`).

### Worker-delete trigger

- `recovery_inventory_worker_delete` (`00305_recovery_inventory.sql:115-142`) is the live body.
- It locks every final capture marked to the deleted worker, then renews and clears each one: `expires_at = GREATEST(expires_at, clock_timestamp() + retention)`, marker `NULL`.

### Worker DELETE paths

All of these fire the trigger. Worker ids are never reused.

- `hosted_workers.sql:220`, through `maybeTeardownEphemeral` (`api/internal/workersvc/service.go:6518`) and `api/internal/workersvc/job_sweeps.go:84`.
- The reaper, `hosted_workers.sql:386`.
- Lease eviction, `hosted_workers.sql:558`, through `api/internal/hostedsvc/ephemeral.go:593`.
- `runtime.sql:548`, through `api/internal/workersvc/service.go:8412`.
- The users `ON DELETE CASCADE` (`00020_workers_runs.sql:11`).

### Other marker behaviour

- Redundancy expiry clears the marker (`recovery.sql:1124-1128`).
- Owner discard ignores the marker, frees bytes and quota, and leaves the marker set (`recovery.sql:174-193`; `api/internal/recovery/service.go:939-967`).
- A precedent for a Down that keeps a compatible function body: `00436_intake_pause_string_body.sql:13`.

### Worker cleanup

`forgetGenerationWithinCycle` (`agent/src/recovery.ts:6860`) runs in this order:

1. Bare refs and owed/refusal metadata (`cleanupRecoveryGeneration`, called at `:6957`, defined at `agent/src/git.ts:32965`). Metadata removal is directory-fsynced (`removeOwedFile`, `git.ts:31566-31575`). Ref deletion is not: `deleteRef` (`git.ts:33052-33057`) runs `update-ref -d` through `deleteRefSettled` (`git.ts:30283-30285`).
2. Bundles (`:6969`).
3. All other journals of the generation, guarded or not (`selected` at `:6894`; unlinks at `:6972-6973`).
4. The covering ACK, last (`:6974`).
5. A best-effort `rmdir` (`:6975`), then `return "forgotten"` (`:6979`).

None of those unlinks are fsynced.

Related facts:

- The pending-report exit unlinks bundles only (`:6935-6947`). ADR-2652 relies on this (`adr/2652-report-only-retirement.md:141-142`).
- A surviving guarded sibling without its ACK is `pending: missing_ack`; only non-guarded survivors are `legacy` (`recovery.ts:8148-8155`).
- Cleanup authority comes from authenticated journals (`evaluateCleanupState`, `recovery.ts:8148`).
- Boot discovery reads every `recoveryRoot` entry as a run dir (`recovery.ts:5241-5250`).
- Sibling stores live in the data root, `path.dirname(recoveryRoot)` (`git.ts:6627`). Example: terminal-preservation (`recovery.ts:1577`).
- The hibernation census marks unknown data-root names as blockers (`agent/src/hibernation-census.ts:86,425-458`).
- Some paths delete without a journal: owed-ref reconcile, pin deletion after release, and clone discard or epoch reclaim (`git.ts:17576-17604,18102`). The last is authorized by zero open holds plus a terminal lifecycle. None of them consult archive state.
- Strict readers: `checkedRecordDirectory` (`recovery.ts:8241`) and `checkedRecords` (`recovery.ts:8275`).
- Durable-write pattern: `terminalWriteUnlocked` (`recovery.ts:1626-1664`).
- Case B describe derives its candidates from local journals (`recovery.ts:7361-7377`).
- Closed holds never rematerialize (`recovery.ts:4464-4466`; `recovery.sql:658`).

### Other surfaces

- `RequireWorker` snapshots the worker by `token_hash` (`api/internal/middleware/worker_auth.go:37-60`).
- ADR-2417 `:402-414`, especially `:411-413`: "Local ACK cleanup leaves that marker and expiry unchanged".
- [docs/run-recovery.md](../docs/run-recovery.md) `:1849-1856` states the same rule for users.
- Hibernation dry-run blocker: `hibernation.sql:547-551`, which only receives live worker ids.
- [docs/recovery-storage-diagnosis.md](../docs/recovery-storage-diagnosis.md) `:121,319-322`, plus its embed mirror `api/internal/uzidocs/embed/recovery-storage-diagnosis.md`.
- `prds/4208-worker-hibernation-volume-retirement.md:104` cites stale lines (`recovery.sql:945,1001`; now `:984,1040`).
- Fresh resume: `fresh_resume.sql:146,457`. Start requires `recovery_wait` (`fresh_resume.sql:247`).
- Quotas: `api/internal/recovery/service.go:137-143,376-381`. Instance bytes are shared across owners.
- Teardown skips a worker whose hold is open (`hosted_workers.sql:228-237`).
- Same-primary DB failure model: `api/internal/store/module_user_data.go:16-19`.
- Enumeration: `git grep -F local_replica_worker_id` and `git grep LocalReplicaWorkerID` find nothing in `agent/`, `web/`, `e2e/` or `api/cmd/`.

## Problem

The marker is the server's proxy for "the original worker may still hold local inventory". Only worker deletion ends it, so a long-lived worker blocks expiry of its final archives indefinitely. Issue-reported figures: 164 captures, 667 MB, held across 12 workers, the oldest due 2026-10-15, and one owner at 80% of quota.

## Invariants

### I1: released for expiry

A final archive whose hold and run satisfy the I1 predicate may start an expiry clock while its original worker exists. It keeps at least one stamped window, measured from a DB time read after the locks are held.

The I1 predicate:

```sql
-- hold
h.id = c.hold_id AND h.state = 'released' AND h.inventory_guarded
AND h.completion_identity->>'hold_id' = h.id::text
-- run
AND r.status = 'completed' AND NOT r.report_only
AND r.claim_generation = h.generation AND r.worker_id = h.original_worker_id
-- head
AND r.completion_final_head IS NOT NULL
AND r.completion_final_head = h.completion_identity->>'final_head'
-- MR
AND h.completion_identity->>'mr_iid' IS NOT NULL AND r.mr_iid IS NOT NULL
AND r.mr_iid::text = h.completion_identity->>'mr_iid'
```

Monotonicity:

- I1 never reverts while the original worker row exists. A completed run is never re-completed (`SetRunCompleted`, `runtime.sql:6318-6319`, excludes `completed`, `failed` and `cancelled` rows), the identity is immutable, and the hold is frozen.
- Deleting the worker sets `runs.worker_id` to NULL and makes I1 permanently false. So every reader evaluates I1 before the delete's SET NULL action (in the BEFORE ROW trigger) or under the worker lock.
- The completion binding lives at four sites: 00374, `ExpireRedundantCapture`, the trigger, and the report route. The two existing #2625 sites are not edited: they lack `NOT r.report_only` and the explicit `IS NOT NULL` clauses, and `ExpireRedundantCapture` binds the MR through `h.completion_identity = @identity::jsonb` (`recovery.sql:1132-1136`). A parity test therefore pins the shared core (hold, generation, original worker, final head and MR binding) across all four sites, and pins the I1-only clauses at the two new sites.

**Disclosure (D1).** An identity-stamped completion does not prove the archive's content is reachable from the published head. Only the #2625 ancestry proof does.

### I2: sole copy

Every other released final archive: failed, cancelled, report-only and null-MR runs, superseded generations, and archives whose original worker was already deleted.

## D3: the sole-copy boundary

Options:

- **(a)** Today's rule: one window after worker deletion. This loses a sole copy after any deregistration.
- **(b)** Protect until owner decision.
- **(c)** Today's rule plus an owner notice. Loss is still possible.

**Recommendation: (b).** It is the only option that keeps a failed or cancelled run's archive protected for as long as it is the only copy that matters. Owner discard already warns about a possible only copy (ADR-2417 `:429-431`).

### Costs of (b)

**Quota pinning.** I2 archives pin bytes and count until owner discard. This applies to every I2 class, on ephemeral workers and on deleted persistent workers.

- They count toward the per-owner count, owner bytes and the shared instance bytes (`api/internal/recovery/service.go:137-143,376-381`), so one owner can affect other tenants.
- At quota a new final capture fails with `ErrQuota`, its hold stays open, and ephemeral teardown skips that worker (`hosted_workers.sql:228-237`).
- Only the owner can discard. There is no admin path.
- Owner-run, read-only sizing query, to be run only with permission:

  ```sql
  SELECT r.status, r.report_only, r.mr_iid IS NULL AS mr_null,
         r.claim_generation = h.generation AS same_gen,
         count(*), sum(c.byte_size)
  FROM recovery_custody_holds h
  JOIN recovery_captures c ON c.id = h.final_capture_id
  JOIN runs r ON r.id = h.run_id
  WHERE h.final_disposition = 'archive' AND c.state = 'available'
  GROUP BY 1,2,3,4;
  ```

- Parked mitigation: an operator storage signal in healthsvc (`api/internal/healthsvc/recovery_storage.go` exists today).

**Hibernation dry-run blocker.** It persists while a live worker has I2 captures marked to it.

**Redundancy early expiry.** It can never match after the worker is deleted.

**Pinned runs stay visible.** They stay listed as recoverable indefinitely through the `has_available_capture` readers.

### Mechanism

One `CREATE OR REPLACE FUNCTION recovery_inventory_worker_delete`. It does not re-create the trigger, so it takes no SHARE ROW EXCLUSIVE lock on `workers` and does no scan or rewrite.

- Keep today's lock-every-capture-first `PERFORM` and loop. Each capture gets one UPDATE:
  - `expires_at = GREATEST(expires_at, clock_timestamp() + make_interval(secs => c.ready_retention_seconds))` for every selected capture. Renewal only extends, and keeps fresh resume reachable (`fresh_resume.sql:146,457`).
  - `local_replica_worker_id = CASE WHEN c.state <> 'available' OR <I1> THEN NULL ELSE local_replica_worker_id END`.
- A non-available marked final capture can only be `discarded`. Clearing its marker passes the 00374 guard.
- An I2 capture keeps a marker naming the deleted id. The existing sweep filter and guard then protect it until owner discard.
- I1 is evaluated in the BEFORE ROW trigger, before the referential SET NULL. The trigger's plain reads take no row locks, so it cannot deadlock with the report route, which also locks the worker first.

Why a smaller variant fails:

- An unchanged trigger is option (a).
- Clearing the marker and adding a new protection column is not rollback-safe: an old sweep would select the row.
- Not renewing I2 rows loses fresh-resume reachability.
- A three-arm split is unnecessary; one CASE expression is enough.

### Schema rollback

Fail-closed, with no prerequisite.

- Down deliberately keeps the new function body, with a comment saying so (precedent: `00436_intake_pause_string_body.sql:13`). Old app code never depends on the trigger body.
- So after rollback a sole archive stays protected even if its worker is deleted later.
- Down never runs an orphan-marker repair.
- Restoring the 00305 body would let post-rollback deletions renew and clear sole copies into automatic expiry.
- I2 archives that worker deletions already cleared before deploy are not retroactively protected.

### Tests for (b)

These are LiveDB tests. They must run through `./e2e/run-store-it.sh` with a positive PASS control.

- A failed run's final archive, and separately a cancelled run's, on an ephemeral worker torn down through `maybeTeardownEphemeral`:
  - the delete succeeds and the marker stays;
  - `ExpireReadyCaptures` with `@now` far in the future leaves the archive available with its chunks;
  - a direct expire raises `55000`.
- The same for a persistent-worker delete and for a lease eviction.
- An I1 capture is renewed and cleared, then expires.
- A discarded marked final capture has its marker cleared.
- Owner discard of an orphan-marked row frees bytes and the per-owner count.
- After Down, a sweep and a further worker deletion leave the archive protected, and the function body is unchanged.
- A recovery-wait run whose evidence capture's worker was deleted is still fresh-resumable inside the renewed window.
- An I1 parity test: the shared completion-binding core across the four sites, plus the I1-only clauses at the trigger and the report route.

## Options for release while the original worker exists

### A. Worker report after verified cleanup (recommended)

**Invariant**, narrowed to what is durable. The worker sends the report only when, under the run journal lock:

- every journal of the generation (guarded or not, including the covering ACK) and every bundle of the generation is durably absent; and
- no destructive cleanup retry authority remains.

The report intent may survive and retry the report, but it never authorizes deletion. It lives outside every authority reader.

Outside the guarantee:

- **Bare refs and metadata.** A resurrected ref without its journal carries no cleanup authority (`recovery.ts:8148`). It neither blocks nor invalidates the report.
- **Residual.** A resurrected `refs/uzi-owed/<run>/<sha>` whose fsynced metadata is gone can stall local cleanup across that whole bare repo, either as `retained` (`git.ts:32989-32991`) or as an enumeration throw (`git.ts:32671`).
  - This fails in the retain direction. The exposure already exists today, because ref deletion is not fsynced.
  - Fix parked: fsync ref deletions before the metadata removal.
- **Clone disposal.** Clone discard and epoch reclaim (`git.ts:17576-17604,18102`) are authorized by holds and lifecycle, not by archive state. Local journals block them while present (`decide()` answers `resolve_local_record`) but never authorize them, so once A's cleanup removes the journals, a clone can be disposed without consulting the archive.
  - Under I1 an archive can expire while a retained clone exists, and that clone may later be disposed. This is accepted under the D1 disclosure.
  - Under I2 nothing changes.

**Phased sync.** This changes `forgetGenerationWithinCycle`:

1. Unlink the bundles and all non-ACK journals.
2. fsync the run dir. On failure, abort with the ACK retained.
3. Unlink the ACK.
4. fsync the run dir.
5. `rmdir` the run dir:
   - `ENOTEMPTY`: done.
   - Success: fsync the data root.
   - Any other error: no send.

The pending-report exit sends nothing; a later `"forgotten"` pass syncs.

Why a smaller variant fails: without the syncs, power loss can resurrect the ACK after the window started, and a later cleanup then deletes after expiry. Ordering alone can leave a sibling without its ACK.

**Report intent.**

- One MAC-authenticated entry per generation, bound to the covering ACK's capture id and the generation.
- Written with the `terminalWriteUnlocked` pattern, under the run journal lock, before the first destructive step.
- Stored in a new sibling store in the data root named recovery-replica-reports. It does not exist yet.
- Registered in the hibernation census `RECOVERY_STORES` (`hibernation-census.ts:86`). Otherwise it blocks hibernation as an unknown path.
- Never read by boot discovery or by the cleanup and authority readers.
- Reportable only when the invariant holds on a strict re-read under the lock, after the present run dir (or the data root) is fsynced.
- Drained at three points: right after `"forgotten"`; a boot step that lists the store; and each live maintenance pass.
- Removed only on a definitive reply: `renewed`, `already_clear` with matching identity, `retained`, or `refused`.

Why a smaller variant fails: without an intent, a crash or API 5xx between the ACK unlink and the reply strands the capture (safely) until a manual D-op.

**Server.** A new worker route behind `RequireWorker`, at READ COMMITTED. Lock order:

1. The worker `FOR UPDATE`, by id and the authenticated `token_hash`, so a revocation that committed earlier wins with 401.
2. The run `FOR SHARE` (user-scoped).
3. The hold.
4. The capture `FOR NO KEY UPDATE`, as its own statement, last.

Then, only if I1 holds, one UPDATE: `expires_at = GREATEST(expires_at, clock_timestamp() + make_interval(secs => ready_retention_seconds)), local_replica_worker_id = NULL`.

- Predicate: the binding (user; `original_worker_id` = caller = marker; a released guarded hold with `final_capture_id` = this capture at the generation) plus `ready_retention_seconds > 0`.
- The capture is already locked, so the clock is read after every wait.
- Otherwise the route answers `retained` and writes nothing.
- It replies after COMMIT. A replay answers `already_clear`.

Why a smaller variant fails:

- A bare UPDATE computes `clock_timestamp()` before waiting on a lock-only conflict (fresh-resume `FOR SHARE`, discard `FOR UPDATE`), so the wait eats the window.
- The middleware snapshot alone lets a revocation race still start a clock.

**Failure model.**

- Process kill: SIGKILL at each boundary.
- Storage loss: journals, bundles and the ACK only. Ordering-trace and sync-failure tests block dispatch.
- DB: same primary, `synchronous_commit` and `fsync` on, no failover. An acknowledged-then-lost commit is not replayed; the capture stays protected.

**Trust.** This is a new authority. The original worker's attestation starts a clock, only for its own I1 archives, and never shorter than one window.

### B. Server-only time rule (rejected)

It needs "the sole-copy interval starts by `released_at + L`". No bound L on cleanup latency exists: `cleanup_pending`, `source_protected`, the #2854 pending-report deferral, and offline or hibernated workers all delay it. ACK cleanup also does not consult archive state.

### C. Lease or heartbeat (rejected)

It needs "lease expiry proves the worker holds no guarded copy and cannot act on one without re-reading archive state". An offline worker still holds a copy, and when it returns it cleans up without asking.

### D. Legacy backfill (journals gone, no intent)

**D-op (recommended).** A new journal-less operator mode on the retained-source channel (the #3885 describe/resolve channel; see ADR-2417's Case B amendment). It is separate from the hibernation retirement inventory feed (`api/internal/workersvc/hibernation_retirement.go:75`).

- Candidates come from a new server list of final captures marked to this worker, keyset-paged, not derived from local journals.
- Census, under the claim gate held through dispatch, then the journal lock:
  - the data root and recovery root are present as directories, with dev:ino and mount id bound into the digest;
  - a strict read finds no run dir, or an empty one;
  - no sibling store has an entry for the run.
- Anything unknown refuses. The operator affirms this is the original storage.
- Resolve recomputes the census, then uses the same route: I1 decides; I2 answers `retained`.

Why a smaller variant fails: without root identity, a replaced root reads as absent. The census matches A's narrowed invariant: refs and clones without journals carry no cleanup authority over recovery inventory.

**D-auto (rejected).** The same census without the operator. A replaced root reads as absent.

**D-none.** Legacy captures wait. Under (b), I2 stays protected through worker deletion.

### E. Status quo (rejected)

It is the pain the issue reports.

## Parked

None of these is needed for D1–D5.

- **Guard hardening** (a guard-computed renewal). The report UPDATE and the trigger already renew after their locks, and the existing guard blocks marked expiry. The only other marker clear without renewal is the proof-backed redundancy expiry, which is intended.
- **A `local_replica_released_at` column.** Only a column-based sole-copy design needed it.
- **Sweep clock-skew restructure.** Pre-existing: the app's `@now` against the DB clock can abort a sweep tick. No bytes are lost, because the guard rolls the statement back.
- **Partial index on the marker.** Neither the marker nor `final_capture_id` is indexed, and (b) accumulates marked rows. Measure the table size first.
- **An owner "release to normal retention" action.**
- **An operator quota signal.**
- **fsync for ref deletion.**
- **A hibernation reader change.**
- **The discarded-capture marker** (an incidental finding was filed). Under (b), worker deletion clears it.

## Answers to the issue's questions

- **Existing captures whose journals are gone** qualify through D-op. I1 archives get a fresh window, never immediate expiry, so budget relief arrives about one window later. I2 answers `retained` and stays protected.
- **A failed or cancelled run's final archive** is never released by a report. Under (b) it survives worker deletion and later sweeps until owner discard, and schema rollback keeps it protected.
- Renewal does not by itself make an archive fresh-resumable: Start requires `recovery_wait`.

## Decision points

- **D1:** A against the alternatives, including the I1 disclosure and the new attestation authority.
- **D2:** D-op, D-auto or D-none.
- **D3:** (a), (b) or (c). Recommended: (b).
- **D4:** Un-park guard hardening? Recommended: keep it parked.
- **D5:** Backfill expiry smoothing (jittered renewal or a batched sweep), since a backfill can make many captures expire in one sweep tick.

## Proposed implementation milestones

For a future run, after the owner decides D1–D5.

1. **Store.**
   - The (b) trigger replacement in a new goose migration (number assigned at merge; Down keeps the body).
   - The report and list queries.
   - Every test from [Tests for (b)](#tests-for-b).
   - Base-failing I1 tests on a retained worker: renewal; inclusion and exclusion for null-MR, mismatched-MR, report-only and failed runs; concurrency with every delete path, the sweep, redundancy, discard and Start.
2. **API.**
   - The route, its feature token, and the capture-lock ordering.
   - A token revalidation race test (rotation or deletion between the middleware and the lock).
   - The reply classes, and a double-send test that asserts exactly one renewal.
3. **Worker.**
   - Phased sync, the sibling store and its census registration, and the three drain points.
   - SIGKILL at each boundary, including after a sibling unlink but before the ACK: no report until the ACK is gone, then exactly one.
   - A resurrected ref without its journal neither blocks the report nor grants cleanup.
   - The store is not read by boot discovery or the authority readers.
   - Sync-failure tests block dispatch.
   - D-op: a successful journal-less resolve; refusals for a missing or replaced root and for any run-dir entry.
4. **Docs and changelog.**
   - An ADR-2417 amendment that reverses `:411-413` for I1 archives, and a note in ADR-2652.
   - [docs/run-recovery.md](../docs/run-recovery.md) and [docs/recovery-storage-diagnosis.md](../docs/recovery-storage-diagnosis.md), plus `task docs:sync` for the embed mirror.
   - The stale citation in `prds/4208-worker-hibernation-volume-retirement.md`, [specs/human.md](../specs/human.md), the E2E literal sweep, and a changelog fragment.

**Mixed versions.** An old worker sends nothing. An old API is capability-gated. The trigger is schema-side.

## Out of scope

- #2625 published-redundancy early expiry.
- Retention and budget defaults.

## Owner checks

- The hosted sizing query above and the issue's measurement are owner-run.
- The effective DB durability settings on hosted (`synchronous_commit`, `fsync`, failover) are unverified.

## Decision Log

- Owner decisions on D1–D5 are pending.
