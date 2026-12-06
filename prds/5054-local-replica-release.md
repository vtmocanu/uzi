# PRD #5054: Releasing a recovery final archive for expiry while its original worker exists

**Issues:** #5054
**Status:** Draft (design; awaiting owner decisions D1–D5)
**Priority:** Medium

Refs [ADR-2417](../adr/2417-guarded-local-retention.md) and #2625. This PRD changes an ADR-2417 decision, so implementation starts only after the owner approves the design.

## Progress

Proposed milestones for a future run, blocked on D1–D5 (details in [Proposed implementation milestones](#proposed-implementation-milestones)):

- [ ] M1 Store: the sole-copy trigger replacement, report and list queries, the marker-index plan assessment, and their LiveDB tests
- [ ] M2 API: the report route, its lock ordering and reply classes, and the run-gone discharge path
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
- Guarded holds are frozen column by column, each freeze a silent `RETURN NULL` (the UPDATE skips the row without an error):
  - `inventory_guarded` (`00409_repo_agent_source_hold_settle.sql:5-7`);
  - `generation` and `original_worker_id` (`00409_repo_agent_source_hold_settle.sql:9-12`);
  - the `final_*` columns once set, and `state` once the hold is no longer open (`00409_repo_agent_source_hold_settle.sql:13-27`);
  - `completion_identity` once set (`00318_completed_publication.sql:95`).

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
- A precedent for a Down that does not restore the old function body: `00436_intake_pause_string_body.sql:13`.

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
- Some paths delete without a journal. None of them consult archive state.
  - Owed-ref reconcile: `reconcileOwedCandidates` (`git.ts:33139-33172`).
  - Pin deletion after release: `deleteRecoveryPin` (`git.ts:11421`), called at `agent/src/runner.ts:25759-25770` and `agent/src/recovery-settlement.ts:762-765`.
  - Clone discard or epoch reclaim (`git.ts:17576-17604,18102`), authorized by zero open holds plus a terminal lifecycle.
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
- Fresh resume: `fresh_resume.sql:146,457`.
  - Start requires `recovery_wait`. Start calls `freshGates` (`api/internal/workersvc/fresh_resume_start.go:293`), which calls `FreshResumeRunBaseEligible` (`api/internal/workersvc/fresh_resume_select.go:480`; `fresh_resume.sql:405-408`), which evaluates `fn_fresh_resume_run_base` (`00535_run_fresh_resumes.sql:119`, `r.status = 'recovery_wait'`).
  - The claim step, `PrepareFreshResumeClaim`, repeats the check (`fresh_resume.sql:247`).
- Quotas: `api/internal/recovery/service.go:137-143,374-379`. Instance bytes are shared across owners. Recovery bytes also count in the shared stored-files budget (`SharedBytes`, `api/internal/store/storedfiles.go:62`).
- Teardown skips a worker whose hold is open (`hosted_workers.sql:228-237`).
- Same-primary DB failure model: `api/internal/store/module_user_data.go:16-19`.
- Enumeration: `git grep -F local_replica_worker_id` and `git grep LocalReplicaWorkerID` find nothing in `agent/`, `web/`, `e2e/` or `api/cmd/`.

## Problem

The marker is the server's proxy for "the original worker may still hold local inventory". Apart from #2625 proven-redundancy expiry, only worker deletion ends it, so a long-lived worker blocks expiry of its final archives indefinitely. Issue-reported figures: 164 captures, 667 MB, held across 12 workers, the oldest due 2026-10-15, and one owner at 80% of quota.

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

- No run or hold write turns I1 from true to false while the original worker row and the run row both exist. Each column I1 reads:
  - `status`: the property I1 needs is that no writer moves a completed row out of `completed`. Every status-setting `UPDATE runs` in `queries/` guards its source status, either with a terminal exclusion such as `status NOT IN ('completed', 'failed', 'cancelled')` (for example `SetRunAwaitingFollowup`, `runtime.sql:6063`, guard at `:6131`) or with a positive non-completed source status. Two writers move a row into `completed`:
    - `SetRunCompleted` (`runtime.sql:6318-6319`) excludes `completed`, `failed` and `cancelled` rows, except that it admits `status = 'failed' AND fail_origin = 'run_timeout'` (the issue #329 supersede). That arm only moves a row toward I1.
    - `SweepIdleChatRuns` (`chat.sql:176`) completes `kind = 'chat'` runs only, from `claimed` or `running`. It writes no completion head, so a row it completes never satisfies I1.
  - `claim_generation`: advanced only by `ClaimRun` (`runtime.sql:2394`) and `ClaimChatRun` (`chat.sql:91`), both from `queued` (`runtime.sql:2441`, `chat.sql:110`).
  - `worker_id`: on a completed row only the `ON DELETE SET NULL` (`00020_workers_runs.sql:39`) changes it. Every other writer requires a non-terminal status: `ClaimRun` (`runtime.sql:2389`) and `ClaimChatRun` (`chat.sql:87`) from `queued`; `fresh_resume.sql:239` and `memory.sql:180` and `runtime.sql:14726` from `recovery_wait`; `fresh_resume.sql:326` from `claimed` or `running`; `runtime.sql:7411` from `claimed`; `credential_disabled.sql:226,322`, `policy_hold.sql:87` and `runtime.sql:5158,11626,11712` from `paused`. Search: `grep -n "^\s*worker_id\s*=\s*[^=]" api/internal/store/queries/*.sql`. The search also returns `publication_resume.sql:94`, which writes `run_publication_resume.worker_id`, not `runs`.
  - `completion_final_head`: written only by `SetRunCompleted` (`runtime.sql:6160`) and immutable once completed. The live `completed_publication_run_guard` body is `00320_completed_publication_downgrade.sql:10-11`; it carries the same clause as `00318_completed_publication.sql:40-41`.
  - `mr_iid`: changes only through `SetRunCompleted` (`runtime.sql:6171`), which cannot re-run on a completed row, or through `ReconcileRunMR` (`runtime.sql:6321`), whose `COALESCE(mr_iid, @mr_iid)` (`runtime.sql:6331`) fills NULL only. That moves toward I1, never away.
  - `report_only`: set only by `SetRunCompleted` (`runtime.sql:6199`).
  - The identity is immutable and the hold is frozen (see [Marker writers](#marker-writers)). The `00409_repo_agent_source_hold_settle.sql:9-12` freeze also covers `user_id` and `run_id`, which the I1 run↔hold join (`r.id = h.run_id`, `r.user_id = h.user_id`) reads.
- Deleting the worker sets `runs.worker_id` to NULL and makes I1 permanently false. So every reader evaluates I1 before the delete's SET NULL action (in the BEFORE ROW trigger) or under the worker lock.
- Deleting the run row also makes I1 false while the worker still exists. Run rows are removed in these ways:
  - Repo removal, through `runs.repo_id ... ON DELETE CASCADE` (`00020_workers_runs.sql:32`).
  - Connection removal. `DeleteForgeConnectionForUser` (`forge.sql:61-90`) deletes the connection, which cascades its repos (`repos.connection_id ... ON DELETE CASCADE`, `00002_forge.sql:25`) and through them their runs.
  - Migration Downs: `00324_code_cross_check.sql:297`, `00300_cross_check_kind.sql:33` and `00314_cross_check_claude_checker.sql:43` (`cross_check` runs); `00275_run_job_kind.sql:146` (`job` runs); `00137_run_workflow_scope_missing.sql:52` and `00139_run_finalize_base_align_conflict.sql:52` (failed runs, by `fail_origin`).
  - User deletion also cascades runs (`00020_workers_runs.sql:31`) and workers. It removes the owner too, so it is handled by the owner-gone trigger on `users` (see [Mechanism](#mechanism)), not by the owner-discharge path.
  - No query deletes `runs` directly (`grep -n "DELETE FROM runs" api/internal/store/queries/*.sql` finds nothing).

  The hold and capture survive. This fails toward protection, but the archive then needs the [discharge path for archives whose run row is gone](#discharge-path-for-archives-whose-run-row-is-gone).
- The completion binding is enforced at four capture-expiry sites: the 00374 guard, `ExpireRedundantCapture`, the trigger, and the report route.
  - The two existing #2625 sites are not edited. Neither has `NOT r.report_only` or the explicit `IS NOT NULL` clauses.
  - `ExpireRedundantCapture`'s own text (`recovery.sql:1132-1136`) binds the MR through `h.completion_identity = @identity::jsonb`. It has no run-side `r.mr_iid` clause and no `completion_identity->>'hold_id'` self-binding. Both reach that statement only because its UPDATE fires the 00374 guard (`00374_recovery_available_guard.sql:30,37`).
  - The parity test is therefore a behavioural fixture matrix run through each site's real statement, not a text comparison. For example, a mismatched `r.mr_iid` is refused at all four capture-expiry sites. The matrix pins the shared core (hold self-binding, generation, original worker, final head and MR binding) and the run↔hold join (`r.id = h.run_id`, `r.user_id = h.user_id`) at all four, and the I1-only clauses at the trigger and the report route.
  - The binding also appears in `completed_publication.sql:31-45` and in the 00409 hold guard (`00409_repo_agent_source_hold_settle.sql:48-62`). Those are not capture-expiry sites and are out of this test's scope.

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

- They count toward the per-owner count, owner bytes and the shared instance bytes (`api/internal/recovery/service.go:137-143,374-379`), so one owner can affect other tenants.
- Cross-feature effect: they also count in the shared stored-files budget (`SharedBytes`, `api/internal/store/storedfiles.go:62`). That budget also gates job-file uploads (`api/internal/workersvc/jobfiles.go:499`) and CI artifacts (`api/internal/workersvc/ci_artifacts.go:121`), so pinned recovery bytes can refuse those uploads too.
- At quota a new final capture fails with `ErrQuota`, its hold stays open, and ephemeral teardown skips that worker (`hosted_workers.sql:228-237`).
- Only the owner can discard. There is no admin path.
- Owner-run, read-only sizing query, to be run only with permission. "Owner-run" here means the instance operator with DB access. `i1` is the full I1 predicate, including the run↔hold (`r.user_id = h.user_id`) and capture↔hold (`c.hold_id = h.id`) bindings, so it splits I1 from I2 exactly; the runs join stays `LEFT JOIN runs r ON r.id = h.run_id` so that `run_gone` means only a missing row. on a run-gone row `same_gen`, `same_worker`, `status` and `report_only` read NULL and `mr_null` reads TRUE, and no diagnostic column shows the two binding clauses (both frozen in practice, so `i1` false with every diagnostic passing means a binding failed); the other columns say which clause fails.

  ```sql
  SELECT COALESCE(h.state = 'released' AND h.inventory_guarded
                  AND h.completion_identity->>'hold_id' = h.id::text
                  AND r.status = 'completed' AND NOT r.report_only
                  AND r.claim_generation = h.generation AND r.worker_id = h.original_worker_id
                  AND r.completion_final_head IS NOT NULL
                  AND r.completion_final_head = h.completion_identity->>'final_head'
                  AND h.completion_identity->>'mr_iid' IS NOT NULL AND r.mr_iid IS NOT NULL
                  AND r.mr_iid::text = h.completion_identity->>'mr_iid'
                  AND c.hold_id = h.id AND r.user_id = h.user_id, false) AS i1,
         r.id IS NULL AS run_gone, r.status, r.report_only, r.mr_iid IS NULL AS mr_null,
         r.claim_generation = h.generation AS same_gen,
         r.worker_id = h.original_worker_id AS same_worker,
         COALESCE(h.state = 'released' AND h.inventory_guarded
                  AND h.completion_identity->>'hold_id' = h.id::text, false) AS hold_bound,
         COALESCE(r.completion_final_head = h.completion_identity->>'final_head', false) AS head_match,
         COALESCE(r.mr_iid::text = h.completion_identity->>'mr_iid', false) AS mr_match,
         c.local_replica_worker_id IS NOT NULL AS marked, w.id IS NOT NULL AS worker_live,
         count(*), sum(c.byte_size)
  FROM recovery_custody_holds h
  JOIN recovery_captures c ON c.id = h.final_capture_id
  LEFT JOIN runs r ON r.id = h.run_id
  LEFT JOIN workers w ON w.id = c.local_replica_worker_id
  WHERE h.final_disposition = 'archive' AND c.state = 'available'
  GROUP BY 1,2,3,4,5,6,7,8,9,10,11,12;
  ```

- Parked mitigation: an operator storage signal in healthsvc (`api/internal/healthsvc/recovery_storage.go` exists today).

**Hibernation dry-run blocker.** It persists while a live worker has I2 captures marked to it. `ListWorkersWithLocalReplicaCaptures` (`hibernation.sql:547-551`) has no state filter, and owner discard leaves the marker set. So the blocker persists for as long as the worker lives, even after the owner discards the I2 captures. The parked discarded-capture marker item covers only worker deletion, not this.

**Redundancy early expiry.** It can never match after the worker is deleted.

**Pinned runs stay visible.** They stay listed as recoverable indefinitely through the `has_available_capture` readers.

**Run row gone.** A repo or connection removal deletes the run rows of released archives. Without the required (ii) discharge path below, such an archive marked to a worker that is later deleted is pinned forever. Run-gone archives from before deploy that are still marked to a live worker end up the same way once that worker is deleted.

### Discharge path for archives whose run row is gone

This is a required part of (b), a precondition of shipping it.

The problem:

- Repo removal cascade-deletes runs (`00020_workers_runs.sql:32`). Its custody guard counts only OPEN holds (`api/internal/handler/forge.go:1104-1118`; `CountOpenCustodyHoldsForRepo`, `forge.sql:369-379`).
- Connection removal also deletes runs: `DeleteForgeConnectionForUser` (`forge.sql:61-90`) cascades the connection's repos (`00002_forge.sql:25`), and they cascade their runs. `DeleteConnection` (`api/internal/handler/forge.go:599-730`) has no custody-hold guard at all.
- Released holds and their captures survive, because their `run_id` and `user_id` are plain columns (`00223_recovery_archive.sql:23-28,71-74`).
- Owner download and discard call `GetRun` first and answer 404 when the run is gone (`api/internal/handler/recovery.go:421` download, `:459` discard). The service-level paths already authorize from the capture row, scoped on `rc.id`, `rc.run_id` and `rc.user_id`: download through `GetCaptureForOwner` (`recovery.sql:63-68`), and discard through `LockCaptureForOwner` and `DiscardCaptureForOwner` (`recovery.sql:164-193`).
- So under (b): a failed run's archive is marked to W, the owner removes the repo or its connection, then W is deleted. The trigger finds no run, I1 is false, and the marker stays. The sweep skips the archive and discard answers 404, so it is pinned forever and cannot be discharged. Today W's deletion ends that pin.
- Archives orphaned this way before deploy also exist. The sizing query's `run_gone` column counts them.

**(ii) is mandatory.** When the run row is gone, owner discard and owner download authorize from the capture row (`recovery_captures.user_id`, `run_id` and `id`) instead of answering 404 at the handler's `GetRun` (`recovery.go:421` download, `:459` discard).

- The handlers fall back only on `workersvc.ErrRunNotFound`. Zero capture rows still answer 404: download through `ErrCaptureNotFound` (`recovery.go:52-53`), discard at `recovery.go:479`. `GetRun` is owner-scoped, so a foreign run also reads as not found, and the capture queries' `rc.user_id` scope then returns zero rows. The fallback is cross-tenant safe.
- The capture's identity cannot drift. The capture guard freezes `hold_id`, `run_id` and `user_id` with a silent `RETURN NULL` (`00374_recovery_available_guard.sql:57-60`).
- Owners can find these archives. `ListCustodyHoldsForOwner` (`recovery.sql:671`) joins `recovery_custody_hold_facts`, which LEFT JOINs `runs` (`00310_custody_admission_count.sql:38`), so it still returns a hold whose run row is gone, with its `final_capture_id`.
- (ii) also covers the owner-scoped archive summary. `uzi run export` reads the summary before any download, even with an explicit capture id, (`api/cmd/uzi/run_export.go:59-63`). `ListRecoveryArchives` (`recovery.go:379`) must therefore fall back in this order: on `ErrRunNotFound`, read the caller's own captures for that run id; if there is at least one, serve the summary with `admin_debug_read` false; if there are none, take the existing admin-debug path, which keeps today's 404 for everyone else. The summary query always returns one aggregate row (`recovery.sql:96-97`), so the zero-capture check is explicit, or an absent or foreign run id would answer 200 and break `uzi run export`'s 404 ownership gate (`run_export.go:59-62`). The export also needs the size and checksum from that summary (`run_export.go:83-93`). Tests: run gone with own captures, an admin reading a foreign live run, and a random id.
- The implementation must check that the CLI and web surfaces that render or act on these archives do not call `GetRun` first. Known callers that do:
  - the run's recovery summary endpoint, `ListRecoveryArchives` (`recovery.go:379`), which on `ErrRunNotFound` falls through to the admin debug path and refuses the owner;
  - the hold list's `?run=` scope (`recovery.go:576`);
  - hold discard, `DiscardRecoveryHold` (`recovery.go:659`);
  - `uzi run recovery`, which also reads each relevant run through the GET run route (`api/cmd/uzi/run_recovery.go`, header comment). It already degrades on a 404, so the audit checks that this fallback is enough rather than assuming it breaks.
- No lock races. The runs cascade never touches captures, since they have no foreign key to runs. Discard (`LockCaptureForOwner`, `FOR UPDATE`) and the worker-delete trigger (`FOR UPDATE` on each marked final capture, `00305_recovery_inventory.sql:123-130`) both lock the capture row, so they serialize.

A repo- and connection-delete refusal for marked released archives, option (i) in earlier drafts, is not needed because (ii) discharges every archive that survives those removals. It is [parked](#parked) as a proposed scope amendment.

The report route answers a missing run row with `retained` and writes nothing.

Tests (LiveDB), one each for repo removal, connection removal, and a seeded pre-existing run-gone marked row. In each, after the worker is deleted, the owner can read the archive summary, run `uzi run export` (summary then verified download) and discard the archive.

### Mechanism

One `CREATE OR REPLACE FUNCTION recovery_inventory_worker_delete`. It does not re-create the trigger, so it takes no SHARE ROW EXCLUSIVE lock on `workers` and does no scan or rewrite.

- Keep today's lock-every-capture-first `PERFORM` and loop. Each capture gets one UPDATE:
  - `expires_at = GREATEST(expires_at, clock_timestamp() + make_interval(secs => c.ready_retention_seconds))` for every selected capture. Renewal only extends, and keeps fresh resume reachable (`fresh_resume.sql:146,457`).
  - `local_replica_worker_id = CASE WHEN c.state <> 'available' OR <I1> THEN NULL ELSE local_replica_worker_id END`.
- The owner-gone trigger covers account removal. The users cascade deletes workers and runs (`00020_workers_runs.sql:11,31`) but not holds or captures, whose `user_id` is a plain column (`00223_recovery_archive.sql:26,74`). An I2 archive left marked after its owner is gone would count against shared instance quota forever with no actor able to discharge it. A check inside the worker trigger would miss an archive whose worker was deleted before the account (the users cascade only reaches workers that still exist), so the design adds a separate `AFTER DELETE FOR EACH ROW` trigger on `users`: it locks the owner's remaining marked final captures (`WHERE c.user_id = OLD.id AND c.local_replica_worker_id IS NOT NULL AND EXISTS (... h.final_capture_id = c.id) ORDER BY id FOR UPDATE`) and gives them today's renew-and-clear, so they expire one window later. It is a plain, non-deferred row trigger with a lowercase name (for example `recovery_inventory_owner_delete`). Triggers fire in byte order of name, so the RI cascade triggers (`RI_ConstraintTrigger_*`) fire first and the workers are already gone, their capture locks held, when it runs. That order matters for lock order, not for the end state: inverted, it would lock captures before workers and could deadlock with the report route. The report route locks the worker row before any capture, so it waits on the cascade and finds the worker gone after commit (401, or 40001 under REPEATABLE READ). The function should pin `search_path` (house precedent `00559`), as an unqualified `users` could otherwise resolve to a temp table. No product path deletes users today (`00121_repo_guardrail_override.sql:15`: no DeleteUser query or handler), so this covers direct or future deletions.
- A non-available marked final capture can only be `discarded`. Clearing its marker passes the 00374 guard.
- An I2 capture keeps a marker naming the deleted id. The existing sweep filter and guard then protect it until owner discard.
- I1 is evaluated in the BEFORE ROW trigger, before the referential SET NULL. The trigger's plain reads take no row locks, so it cannot deadlock with the report route, which also locks the worker first.

Why a smaller variant fails:

- An unchanged trigger is option (a).
- Clearing the marker and adding a new protection column is not rollback-safe: an old sweep would select the row.
- Not renewing I2 rows loses fresh-resume reachability.
- A three-arm split is unnecessary; one CASE expression is enough.

### Schema rollback

Fail-closed down to migration 00305; below that, a prerequisite applies.

- **Supported floor: 00305.** At any schema at or above 00305, the marker, its sweep filter and the 00374 guard (where applied) exist, and the Down body below keeps every sole archive protected.
- **Below 00305 the protection is gone.** 00305's Down drops the marker columns and their guard (`00305_recovery_inventory.sql:151`), and the older expiry sweep does not check a marker, so a sole archive expires at its deadline. Prerequisite before rolling back below 00305: the owner exports or deliberately discards each sole archive they want kept, or accepts its expiry; the rollback runbook states this.

- Down installs an I1-free body with `CREATE OR REPLACE FUNCTION`. It renews every selected capture, as now, and sets `local_replica_worker_id = CASE WHEN c.state <> 'available' THEN NULL ELSE local_replica_worker_id END`. It also drops the owner-gone `users` trigger and its function, and instead keeps an owner-gone arm in the worker body (`OR NOT EXISTS (SELECT 1 FROM users u WHERE u.id = c.user_id)`), which reads only `users`. Keeping the `users` trigger would break every `DELETE FROM users` after a rollback below 00305 (`42703`, since 00305's Down drops the marker columns, `00305_recovery_inventory.sql:151`) or below 00223 (`42P01`), and a plain `CREATE TRIGGER` would fail with `42710` on Up after Down.
- This differs from the approved plan, which kept the new I1-aware body on Down. It is a proposed amendment for the owner's decision under D3 (see [Decision Log](#decision-log)); review found the kept body raises `42703` after a rollback below 00318.
- Why not keep the new body: it reads columns that 00318's Down drops (`h.completion_identity` and `r.completion_final_head`; `00318_completed_publication.sql:331,334`). After a deeper rollback, every worker DELETE would raise `42703`, a deletion outage.
- The I1-free body depends only on columns present once 00305 is applied. It is strictly more protective: after a rollback to 00305 or above, no archive is auto-released on worker deletion.
- Precedent for a Down that does not restore the old body: `00436_intake_pause_string_body.sql:13`. Old app code never depends on the trigger body.
- So after rollback a sole archive stays protected even if its worker is deleted later.
- Down never runs an orphan-marker repair.
- Restoring the 00305 body would let post-rollback deletions renew and clear sole copies into automatic expiry.
- I2 archives that worker deletions already cleared before deploy are not retroactively protected.

Residuals of the I1-free Down body, disclosed:

- **(a) A worker deleted during a rollback window pins its I1 archives permanently**, even after roll-forward. The I1-free body leaves their markers set. After roll-forward the trigger never fires again for that worker id, and the report route needs a live worker (`RequireWorker`). Their bytes stay in the per-owner, instance and shared stored-files budgets until the owner discards them.
- **(b) During a rollback window, a worker deleted before its owner leaves that owner's I2 archives marked** after the owner is removed: the worker body's owner-gone arm only reaches workers that still exist.
- **(c) After an app rollback, the (ii) fallback code is gone.** Run-gone archives cannot be discharged until roll-forward.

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
- After Down, a sweep and a further worker deletion leave the archive protected, and the function body equals the I1-free body.
- After goose down past 00318, deleting a worker with a marked final capture succeeds (no `42703`) and the marker stays.
- Up, Down, Up of the new migration succeeds, and after Down no owner-gone trigger remains on `users`.
- A recovery-wait run whose evidence capture's worker was deleted is still fresh-resumable inside the renewed window.
- Account removal: (1) deleting the owner's users row cascades a live worker, and its I2 archive gets renew-and-clear; (2) deleting the worker first (I2 stays marked) and then the users row also ends with the marker NULL and the window renewed. Both run at READ COMMITTED and REPEATABLE READ, which take different RI cascade branches.
- An I1 parity test: a behavioural fixture matrix run through each of the four capture-expiry sites' real statements, not a text comparison (for example, a mismatched `r.mr_iid` is refused at all four). It pins the shared completion-binding core and the run↔hold join (`r.id = h.run_id`, `r.user_id = h.user_id`) at all four, plus the I1-only clauses at the trigger and the report route.
- The run-gone discharge tests from [Discharge path for archives whose run row is gone](#discharge-path-for-archives-whose-run-row-is-gone): repo removal, connection removal, and a seeded pre-existing run-gone marked row.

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
   - Success: fsync the recovery root, the run directory's parent (`runDir` is `path.join(recoveryRoot, runId)`, `agent/src/recovery.ts:8336-8337`). If that sync fails: no send; the next drain re-syncs the root before reporting.
   - Any other error: no send.

The pending-report exit sends nothing; a later `"forgotten"` pass syncs.

Why a smaller variant fails: without the syncs, power loss can resurrect the ACK after the window started, and a later cleanup then deletes after expiry. Ordering alone can leave a sibling without its ACK.

**Report intent.**

- One MAC-authenticated entry per generation, bound to the covering ACK's capture id and the generation.
- Written with the `terminalWriteUnlocked` pattern, under the run journal lock, before the first destructive step.
- Stored in a new sibling store in the data root named recovery-replica-reports. It does not exist yet.
- Registered in the hibernation census `RECOVERY_STORES` (`hibernation-census.ts:86`). Otherwise it blocks hibernation as an unknown path.
  - Registration only avoids the `unknown_path` blocker. A non-empty registered store is classified `protected` (`hibernation-census.ts:435-437`), and protected entries block: the api's `entryBlocker` (`api/internal/workersvc/hibernation_retirement.go:424-470`) answers `BlockerProtectedSource` for them (`:466-468`). So a pending intent blocks hibernation until it is drained.
- Never read by boot discovery or by the cleanup and authority readers.
- Reportable only when the invariant holds on a strict re-read under the lock, after the present run dir (or, if it is gone, the recovery root) is fsynced.
- Drained at three points: right after `"forgotten"`; a boot step that lists the store; and each live maintenance pass.
- Removed only on a definitive reply: `renewed`, `already_clear` with matching identity, `retained`, or `refused`.

Why a smaller variant fails: without an intent, a crash or API 5xx between the ACK unlink and the reply strands the capture (safely) until a manual D-op.

**Server.** A new worker route behind `RequireWorker`, at READ COMMITTED. Lock order:

1. The worker `FOR UPDATE`, by id and the authenticated `token_hash`, so a revocation that committed earlier wins with 401.
2. The run `FOR SHARE` (user-scoped). `FOR KEY SHARE` is an optional alternative.
3. The hold `FOR SHARE`. Released holds are frozen, so a shared lock is enough.
4. The capture `FOR NO KEY UPDATE`, as its own statement, last.

Then, only if I1 holds, one UPDATE: `expires_at = GREATEST(expires_at, clock_timestamp() + make_interval(secs => ready_retention_seconds)), local_replica_worker_id = NULL`.

- Predicate: the binding (user; `original_worker_id` = caller = marker; a released guarded hold with `final_capture_id` = this capture at the generation) plus `ready_retention_seconds > 0`.
- The capture is already locked, so the clock is read after every wait.
- Otherwise the route answers `retained` and writes nothing. A missing run row (for example after repo removal) also answers `retained`, with no write.
- It replies after COMMIT. A replay answers `already_clear`.

Why a smaller variant fails:

- A bare UPDATE computes `clock_timestamp()` before waiting on a lock-only conflict (fresh-resume `FOR SHARE`, discard `FOR UPDATE`), so the wait eats the window.
- The middleware snapshot alone lets a revocation race still start a clock.

**Failure model.**

- Process kill: SIGKILL at each boundary.
- Storage loss: journals, bundles and the ACK only. Ordering-trace and sync-failure tests block dispatch.
- DB: same primary, `synchronous_commit` and `fsync` on, no failover. An acknowledged-then-lost commit is not replayed; the capture stays protected.

**Trust.** This is a new authority. The original worker's attestation starts a clock, only for its own I1 archives, and never shorter than one window.

### B. Server-only time rule (recommend rejecting)

It needs "the sole-copy interval starts by `released_at + L`". No bound L on cleanup latency exists: `cleanup_pending`, `source_protected`, the #2854 pending-report deferral, and offline or hibernated workers all delay it. ACK cleanup also does not consult archive state.

### C. Lease or heartbeat (recommend rejecting)

It needs "lease expiry proves the worker holds no guarded copy and cannot act on one without re-reading archive state". An offline worker still holds a copy, and when it returns it cleans up without asking.

### D. Legacy backfill (journals gone, no intent)

**D-op (recommended).** A new journal-less operator mode on the retained-source channel (the #3885 describe/resolve channel; see ADR-2417's Case B amendment). It is separate from the hibernation retirement inventory feed (`api/internal/workersvc/hibernation_retirement.go:75`).

- Candidates come from a new server list of final captures marked to this worker, keyset-paged, not derived from local journals.
- Census, under the claim gate held through dispatch, then the journal lock:
  - the data root and recovery root are present as directories, with dev:ino and mount id bound into the digest;
  - a strict read finds no run dir, or an empty one;
  - no sibling store has an entry for the run;
  - before dispatch, on that storage, the run directory is fsynced if it exists (empty) and the recovery root is always fsynced. Legacy cleanup never synced its unlinks or its `rmdir`, so without this a power loss after dispatch could restore cleanup authority after the archive's clock started. Each sync goes through a directory handle whose `fstat` matches the census-bound dev:ino, so a path swap cannot sync a different directory. Any sync failure refuses.
- Anything unknown refuses. The operator affirms this is the original storage.
- Resolve recomputes the census, then uses the same route: I1 decides; I2 answers `retained`.

Why a smaller variant fails: without root identity, a replaced root reads as absent. The census matches A's narrowed invariant: refs and clones without journals carry no cleanup authority over recovery inventory.

**D-auto (recommend rejecting).** The same census without the operator. A replaced root reads as absent.

**D-none.** Legacy captures wait. Under (b), I2 stays protected through worker deletion.

### E. Status quo (recommend rejecting)

Its invariant: a marked final archive stays protected from normal expiry until worker deletion renews the window and clears the marker (ADR-2417; the worker-delete trigger `00305_recovery_inventory.sql:115-142`, the sweep filter `recovery.sql:219` and the capture guard `00374_recovery_available_guard.sql:49-52`), or until owner discard or proof-backed redundancy expiry (`recovery.sql:1127`) ends it. It holds, but on a long-lived worker it never ends, which is the pain the issue reports.

## Parked

None of these is needed for D1–D5.

- **Repo- and connection-delete refusal for marked released archives** (proposed scope amendment, not part of D1–D5). (ii) already discharges every archive that survives those removals. If revived: refuse removal while a released hold of the repo, or of any repo of the connection, has a final capture with `c.state = 'available' AND c.local_replica_worker_id IS NOT NULL`. Today that removal returns 204 unless another refusal fires; under this item it would be refused until per-archive discard, and there is no bulk path. The existing custody guard is a pre-read outside `withEvalRemovalFence` (repo delete: guard `forge.go:1104`, fence `:1181`; connection delete: fence `:674`, no open-hold guard). Read the open and released conditions in one statement, or open first. The fence's eval-owner advisory lock does not serialize hold release, so an in-fence recheck only narrows the window; (ii) discharges an escape. A stricter lock must take the scoped runs `FOR UPDATE ORDER BY id` before the holds `FOR SHARE` in a sub-select: hold-first would invert release's run-then-hold order (`api/internal/recovery/final_inventory.go:72-125`) against the delete's run locks (`forge.sql:74-79`, `:337-342`) and can deadlock. It must also check that no hold writer takes a run lock after a hold lock, and map the `recovery_custody_holds_live_run_id_fkey` RESTRICT violation (23503 before PostgreSQL 18, 23001 from 18) through `pgerror.IsRestrictViolation` (`api/internal/pgerror/restrict.go`) to a 409.

- **Guard hardening** (a guard-computed renewal). The report UPDATE and the trigger already renew after their locks, and the existing guard blocks marked expiry. The only other marker clear without renewal is the proof-backed redundancy expiry, which is intended.
- **A `local_replica_released_at` column.** Only a column-based sole-copy design needed it.
- **Sweep clock-skew restructure.** Pre-existing: the app's `@now` against the DB clock can abort a sweep tick. No bytes are lost, because the guard rolls the statement back.
- **An owner "release to normal retention" action.**
- **An operator quota signal.**
- **fsync for ref deletion.**
- **A hibernation reader change.**
- **The discarded-capture marker** (an incidental finding was filed). Under (b), worker deletion clears it. It does not lift the hibernation dry-run blocker while the worker lives (see [Costs of (b)](#costs-of-b)).

## Answers to the issue's questions

- **Existing captures whose journals are gone** qualify through D-op. I1 archives get a fresh window, never immediate expiry, so budget relief arrives about one window later. I2 answers `retained` and stays protected.
- **A failed or cancelled run's final archive** is never released by a report. Under (b) it survives worker deletion and later sweeps until owner discard, and a schema rollback to 00305 or above keeps it protected (below 00305, see [Schema rollback](#schema-rollback)).
- Renewal does not by itself make an archive fresh-resumable: Start requires `recovery_wait`.

## Open review questions

Raised by bot review of this PRD (2026-12-06). They are owner decisions required before implementation, settled with D1 to D5; this PRD records them and does not resolve them.

- **Q1. Run deleted after an I1 release.** A report can clear an I1 capture's marker before repository removal deletes its run. I1 then reads false, but the marker stays clear, so the sweep can expire the capture after its window. Decide whether a prior I1 release stays effective after run deletion (and document that exception to I2), or specify how run deletion restores protection before the sweep. Ties to D1 and D3.
- **Q2. Owner discovery after repository removal.** Under D3(b), the owner is the only exit for a pinned archive. The [discharge path](#discharge-path-for-archives-whose-run-row-is-gone) already lets discard accept the original run and capture ids after the run row is gone. The open gap is how the owner discovers such an archive and reaches that discard action once the repository and run UI are gone. Specify that workflow (CLI and web), with tests for discovery and discard after removal. Ties to D3.
- **Q3. Ownerless markers after a rollback window.** A worker deleted during a rollback window, followed by deletion of its owner, leaves a marked capture no owner can discard, consuming shared quota. Specify a safe repair (for example, an operator path limited to captures whose owner row is gone) that leaves archives of remaining owners untouched. Ties to [Schema rollback](#schema-rollback) residual (b).
- **Q4. Orphan bundle after power loss in option A.** Power loss before the first run-directory sync can keep a sibling journal's unlink but restore its bundle. The intent binds only the covering ACK capture id and generation, so the drain cannot attribute that bundle. Specify how the intent binds bundle paths (or how the drain attributes the bundle) so the absence check neither stalls forever nor deletes another generation's bundle. Ties to D1.

## Decision points

- **D1:** A against the alternatives, including the I1 disclosure and the new attestation authority.
- **D2:** D-op, D-auto or D-none.
- **D3:** (a), (b) or (c). Recommended: (b). Under (b), (ii) is required for the [run-gone discharge path](#discharge-path-for-archives-whose-run-row-is-gone). D3 also covers the proposed amendments (rollback body, owner-gone trigger) in the [Decision Log](#decision-log).
- **D4:** Un-park guard hardening? Recommended: keep it parked.
- **D5:** Backfill expiry smoothing (jittered renewal or a batched sweep), since a backfill can make many captures expire in one sweep tick. That tick is one large `ExpireReadyCaptures` statement that deletes every expiring capture's chunks at once (`recovery.sql:195-230`), with the WAL, dead-tuple and vacuum load that brings. The parked sweep clock-skew abort then rolls back the whole batch for that tick.

## Proposed implementation milestones

For a future run, after the owner decides D1–D5.

1. **Store.**
   - The (b) trigger replacement in a new goose migration (number assigned at merge; Down installs the I1-free body).
   - The report and list queries.
   - The marker index decision. No index covers `local_replica_worker_id` today (the `recovery_captures` indexes are `00223_recovery_archive.sql:113-116`), and the table never shrinks (expired and discarded rows are kept). Three readers filter on the marker:
     - the new per-worker keyset list query, on every page;
     - the worker-delete trigger's two `WHERE local_replica_worker_id = OLD.id` selects (`00305_recovery_inventory.sql:124,128`), which run under the worker lock in every worker DELETE;
     - `ListWorkersWithLocalReplicaCaptures` (`hibernation.sql:547-551`).

     Each is expected to scan `recovery_captures` sequentially; EXPLAIN of each at the measured table size settles it. If an index is needed, ship `(local_replica_worker_id, id) WHERE local_replica_worker_id IS NOT NULL` with `CREATE INDEX CONCURRENTLY` in a separate non-transactional migration (precedent: `00208_index_run_recovery_wait.sql`), with a LiveDB plan test.
   - Every test from [Tests for (b)](#tests-for-b).
   - Base-failing I1 tests on a retained worker: renewal; inclusion and exclusion for null-MR, mismatched-MR, report-only and failed runs; concurrency with every delete path, the sweep, redundancy, discard and Start.
2. **API.**
   - The route, its feature token, and the capture-lock ordering.
   - Lock-order tests that include the unserved-job sweep. `LockUnservableEphemeralJobWorkers` locks all candidate workers in one statement (`ORDER BY w.id FOR UPDATE OF w`, `jobs.sql:293-294`, called at `api/internal/workersvc/job_sweeps.go:56`), before any run write. Then, per worker, it writes the run (`FailUnservedJobRun`, `job_sweeps.go:70`) before `DeleteEphemeralWorkerForRun` (`job_sweeps.go:84`), so it holds run locks when a delete's trigger runs. There is no deadlock today: that run is a queued `job` run (`jobs.sql:316`), never the route's completed run. The no-deadlock argument rests on the route taking nothing before its worker lock: while the route waits on a sweep-held worker, it holds nothing the sweep needs. The tests pin that ordering.
   - A token revalidation race test (rotation or deletion between the middleware and the lock).
   - The reply classes, including `retained` for a missing run, and a double-send test that asserts exactly one committed renewal (the replay answers `already_clear`).
   - The [run-gone discharge path](#discharge-path-for-archives-whose-run-row-is-gone): the required (ii) download and discard fallback, plus the audit of the surfaces that call `GetRun` first. LiveDB tests cover repo removal, connection removal and a seeded pre-existing run-gone marked row.
3. **Worker.**
   - Phased sync, the sibling store and its census registration, and the three drain points.
   - SIGKILL at each boundary, including after a sibling unlink but before the ACK: zero dispatches before cleanup is durable. Delivery is at-least-once by design, so the assertion is exactly one committed renewal across retries, including a kill after the server commits and before the intent is durably removed, whose replay answers `already_clear`.
   - A resurrected ref without its journal neither blocks the report nor grants cleanup.
   - The store is not read by boot discovery or the authority readers.
   - Sync-failure tests block dispatch.
   - D-op: a successful journal-less resolve; refusals for a missing or replaced root and for any run-dir entry; a legacy-cleanup scenario (unsynced unlinks and `rmdir`) in which D-op syncs the run directory or the recovery root before dispatch, and an injected sync failure refuses with no dispatch.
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
- Proposed amendments to the approved plan, for the owner's decision under D3. Neither is decided.
  - Schema Down installs an I1-free body (with an owner-gone arm, and drops the `users` trigger) instead of keeping the new I1-aware body, because the kept body raises `42703` after a rollback below 00318. Cost: a worker deleted during a rollback window pins its I1 archives (see [Schema rollback](#schema-rollback)).
  - An owner-gone `AFTER DELETE` trigger on `users` renews and clears the owner's remaining marked final captures, so account removal keeps today's renew-and-clear.
  - Parked scope amendment: the repo- and connection-delete refusal (see [Parked](#parked)).
