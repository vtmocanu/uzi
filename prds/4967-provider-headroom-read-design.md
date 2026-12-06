# PRD #4967: Provider headroom read design (follow-up to #4894)

**Issue**: #4967
**Builds on**: PRD 4894 (`prds/4894-capacity-provider-headroom-read.md`). Refs #4894, which stays open until its API lands.
**Evidence**: the M1 prototype and every measurement below, `prds/4967-m0/README.md` (cited by section name).
**Status**: Open, negative result: nothing measured in M1 meets the M1 decision rule (section 2); a miss of the unchanged #4894 live gate is predicted for admin 90d in Asia/Kolkata (+05:30), the only non-whole-hour zone timed (Asia/Kathmandu, +05:45, was checked for exactness only; no other non-whole-hour zone was run as a case zone); retention (b) fails. The provisional design (6HQ) is subject to an open maintainer decision (Decision Log). The PR carrying this PRD is non-closing: #4967 stays open as the tracking issue for that decision and the retention redesign.

> **Negative result.** Nothing measured in M1 meets the M1 decision rule on both reads (c) and maintenance (b). Where it ran: read timings, exactness passes A and B and part C in the 0.5-scale database `proto`, except part C's C4 chunk replacement and the HOT / insert-cost diagnostic; the copy benchmark, the contended sub-runs, retention B, C4 and that diagnostic in the separate maintenance database `proto_maint` (120 users × 10 identities per provider (10 Claude tokens, 10 Codex accounts) = 1,200 identities per provider, 26 h of history; README, "C. Maintenance in the 0.5-scale compared database", the C4 row and the HOT diagnostic); D1b correctness at 0.02 scale. "Projected" means measured × 2 and only screens candidates. Nothing was measured at full scale. Section 4 is the best measured candidate. It is *provisional*: no migration lands until the open maintainer decision is taken and the section 6(a) full-scale run passes.

## 1. Problem

The #4894 readers (four sqlc statements over the raw five-minute sample tables) are too slow for the Capacity route. #4894's M1 measured at 0.1 scale (`prds/4894-capacity-provider-headroom-read.md`, Decision Log, "M1 measurement and the go/no-go"):
- admin all-users 7d: median 7.68 s, of which the Codex statement took about 7.0 s;
- admin 30d and 90d hit the 8 s snapshot deadline.

A full-scale miss was **predicted, not measured**: admin 90d for Codex came to about 100 s by linear extrapolation, about 120 s at the instrumented per-row cost. The stored pass came to about 4 min 47 s by extrapolation, so neither a pass nor a miss was established. The maintainer stopped #4894 before the API (2026-12-01).

The cost is per raw row: the Codex statement expands each row's jsonb and sorts a large intermediate. Admin 90d reads about 5.2M rows per table at full scale.

## 2. Outcome

If the maintainer decision allows it, the implementation delivers:
- an exact, trigger-maintained rollup of the provider sample tables;
- the four #4894 statements rewritten to read it.

It changes no API. #4894's API milestone then proves the gates.

**Exactness invariant.** For every scope, calendar, time zone and clock, a rewritten statement returns the same rows, in the same order, as the #4894 raw statement over the same snapshot. That covers non-whole-hour offsets (+05:30, +05:45, +12:45), DST days, partial edge buckets, the grain containing `now`, and retention cutoffs.

**Gates: unchanged**, quoted from `prds/4894-capacity-provider-headroom-read.md`:
- :92: "**Live:** owner and admin all-users at 7d, 30d and 90d, plus the owner at `window=all`. Pass is each p95 at most 4 s, on top of the worker-slot reader."
- :93: "**Stored build:** one full scheduled all-time pass within 5 minutes, with the time this PRD adds reported."
- Option (1) of the open maintainer decision would change the live gate for one case (Decision Log).

**M1 decision rule** (the screen M1 applied; README, "Compare harness", "E. Rule (b)"):
- **(a) Exactness.** Every rewritten statement returns the raw oracle statement's rows, content and order, in one REPEATABLE READ snapshot with strict readiness: pass A (14 calendars × 3 zones × 4 clocks × 2 providers = 336 comparisons) and pass B after maintenance (84 at one off-grid clock), 0 differences, and `m0r.verify()` 0 / 0.
- **(b) Maintenance.**
  - copy p99 over the inserting copies, chunk waits included, ≤ 250 ms;
  - each contended sub-run: max over inserting copies ≤ 250 ms, with ≥ 100 inserting copies per provider;
  - zero errors, zero 55P03 and zero unknown (deadline) outcomes; an unknown is settled afterwards by payload and still counts;
  - 10,000 inserting copies per provider within the cap (cap: 15,000 attempts or 60 minutes per provider);
  - every `DeleteExpired*` batch commits (zero 57014, 55P03, cancellations, unknowns), max ≤ 300 ms, overlap batches included. For implementation M1 (section 6(a)) this retention clause must hold on both the full-scale seed and a fixture with ≥ 1,000 distinct identities in one expired bucket (the `proto_maint` 26 h shape), unless the maintainer records a supported identity count per instance.
- **(c) Reads.** Per-case limit = 4 s minus that case's #4893 p95 (`docs/usage-analytics.md`:840-846; a whole-route p95 through the mounted router, which includes the history start, bounds, capacity, slots and gauges, not the slot statement alone) minus a 0.27 s margin. The margin and the limits below are the approved M1 decision rule (the plan of the #4967 M1 run), as the README timing tables apply them; they are not derived elsewhere: owner 7d 3.56, 30d 3.13, 90d 3.14, `window=all` 2.64 s; admin 7d 3.34, 30d 2.15, 90d 1.0 s. Admin all-users `window=all` ≤ 60 s, inside what the 5-minute stored gate leaves after the ~2m58s folded pass (`docs/usage-analytics.md`:848-849). (c) was M1's screening budget, applied to measured × 2 projections; it is not the gate.

## 3. Out of scope

- The API: handler, DTO, web, docs of the Capacity route, `specs/human.md`, and its changelog. They stay with #4894.
- Pollers, cadence, admission, retention policy and the copy statements' guards, beyond the isolation pin in section 4.
- The run that authored this PRD changed no product code and added no migration.

## 4. Design (PROVISIONAL: 6HQ)

This section is the PRD's chosen design. It is provisional: subject to the open maintainer decision (Decision Log) and to the section 6(a) full-scale run.

**Shape.** The rollup is three tiers, 6h, 1h and 15m; the 5m grain is the raw table. The rewritten statements use the round-3 "v3q" shape, with extended statistics and covering rollup reads. Each piece is measured in the README, "Round 3", "Best candidate and what is installed".

### 4.1 Tables

- One table per provider and tier, `<provider>_usage_rollup_<tier>` (names final at implementation).
  - Every grain is `date_bin(tier, bucket_start, '2000-01-01 00:00:00+00')`.
  - Every tier divides the 1-day lock chunk. A unit test asserts both properties for every tier.
- **Codex.**
  - PK `(user_id, provider_account_id, grain_start, window_id, slot, window_seconds_null, window_seconds)`, where:
    - `window_id text COLLATE "C" CHECK (octet_length(window_id) BETWEEN 1 AND 99)`;
    - `slot smallint CHECK (slot IN (1, 2))`;
    - `window_seconds_null boolean`, `window_seconds bigint`, with the one-way `CHECK (NOT window_seconds_null OR window_seconds = 0)`.
  - Values: `samples > 0`, `reported BETWEEN 0 AND samples`, `max_used numeric`, `approx boolean`, with `CHECK ((reported = 0) = (max_used IS NULL))`.
  - The read applies `COALESCE(max, 0)::float8` and `COALESCE(bool_or, false)`, as the raw statement's expressions require.
- **Claude.** `samples`, `five_n`, `five_max`, `seven_n` (always equal to `samples`) and `seven_max`.
  - Composing maxima across tiers relies on the 0..100 CHECKs on `five_hour_pct` and `seven_day_pct` (`api/internal/store/migrations/00547_provider_usage_samples.sql`). Relaxing them breaks the composition; the ADR records this.
- Both providers' tables carry `REFERENCES users ON DELETE CASCADE` and `fillfactor 80`.
- **Covering reads** are kept, as `PRIMARY KEY (...) INCLUDE (<payload columns>)`, not as a second index.
  - Measured cost (README, "C. Maintenance in the 0.5-scale compared database", the HOT diagnostic run in `proto_maint`): with covering indexes, **0 HOT updates** on every rollup table, against 91 to 100 percent without. A direct insert's p50 rises 0.04 to 0.15 ms and its p99 0.4 to 1.0 ms.
  - A PK INCLUDE is expected to lose HOT the same way, because INCLUDE columns are indexed. It saves the second index write. Not measured.
  - Its read effect is not measured either: M1 measured a secondary covering index (README, "Lever 3: covering rollup indexes"), and B-tree deduplication is disabled on INCLUDE indexes. Measurement 6(a) measures the PK INCLUDE form.
  - Per-table autovacuum reloptions on the rollup tables: **flag for the infra owner.** The index-only reads depend on the visibility map.
- `CREATE STATISTICS (ndistinct, dependencies) ON user_id, <identity>` per table, shipped in the creating migration. Without them the pair estimate is about 50 times too low; with them the Codex statement was 25 to 40 percent faster (34 to 65 percent slower without; README, round 2 "Timings", "Design notes for the PRD").
- **Unchanged raw reads.** `first_sample`, `in_window` and the outside-calendar count stay raw primary-key probes, as in #4894.

### 4.2 Conversion (Codex)

The rollup applies the raw reader's rules, or poisons the provider. Per window of a row's `buckets`:
- **Validity tests.** Each is `pg_input_is_valid` on the text the reader casts:
  - `w`: numeric, then the bigint range of `round(n)`;
  - `p`: numeric;
  - `rd`: boolean.
  - NULL passes.
- **On failure**, or a `window_id` outside 1..99 bytes:
  - the window contributes nothing;
  - the provider's state becomes `ready = false, poisoned = true, generation + 1` in the same transaction;
  - the event is logged.
  - It never raises, so a sample copy never fails on a bad payload.
- `pg_input_is_valid` needs **PostgreSQL ≥ 16**, which uzi already requires: migration `api/internal/store/migrations/00378_account_cooldown_projection.sql`:24 and the queries `codex_binding.sql`:235, `runtime.sql`:1843 and `owner_steering.sql`:62 use it.

### 4.3 Lock protocol (single-statement writers)

- **Key.** Advisory transaction locks, with a class distinct from `HistoryRetentionLockClass` and every other `*LockClass` in `api/internal/store`. The key is `hash(user_id, identity, date_bin('1 day', bucket_start, origin))`. Keys are taken sorted; rollup rows are written in one total order.
- **INSERT trigger.** A statement-level trigger, `REFERENCING NEW TABLE`, with a VOLATILE function:
  1. fail closed unless the transaction is READ COMMITTED;
  2. take shared chunk locks;
  3. run one grouped increment upsert per tier.
- **DELETE trigger.** `REFERENCING OLD TABLE`, same isolation check:
  1. skip users whose `users` row is already deleted in this transaction (the FK cascade removes their rollup rows);
  2. take exclusive chunk locks;
  3. recompute the affected grains from a fresh READ COMMITTED snapshot by UPSERT, deleting keys that reach zero.
- **UPDATE** of a sample row is rejected for any change, by replacing the body of the 00547 trigger function `provider_usage_samples_immutable_owner()` with `CREATE OR REPLACE FUNCTION` (no `DROP TRIGGER`). The migration's Down restores the 00547 body.
- **AFTER TRUNCATE**, same isolation check, deletes the provider's rollups. Under REPEATABLE READ its DELETE would use the transaction snapshot and miss a tier row committed after it, so a truncate outside READ COMMITTED fails closed like the other writers.
- **Lock counts per statement.**
  - Copy: ≤ 1 chunk lock (one row maps to one chunk key).
  - Retention: ≤ min(1000, distinct (identity, day) pairs in the batch). 1000 is the hard bound; 2 × identities holds only in steady state.
  - Owner cascade: 0.
  - Lock-table headroom (`max_locks_per_transaction` × (`max_connections` + `max_prepared_transactions` + background and autovacuum workers)) is a flag for small instances: one retention batch can take up to 1000 advisory locks.
- **One maintenance statement per transaction.** Production writes are single statements. A transaction that inserts and then deletes in the same chunk upgrades shared to exclusive and can deadlock with a peer doing the same (40P01; nothing is corrupted). This is the M1 hammer note, `prds/4967-m0/hammer.sql`. Multi-statement write transactions are unsupported; the ADR states this contract. Optional: a transaction-local marker makes a second maintenance statement fail with a clear error (the owner cascade, which fires both tables' delete triggers in one statement, must still pass).
- **Risk, not demonstrated: retention against an owner cascade.** The delete trigger keeps owners whose delete has not committed, and the rollup tables cascade from `users`. Depending on the RI trigger firing order, a retention batch and a cascade of the same owner may deadlock on rollup rows. A two-session test in both orders is in section 5. Mitigations: rollup tables that do not cascade from `users`, with the delete trigger dropping a gone owner's rows; or document 40P01 with a retry on the user-delete path.

### 4.4 Writer isolation

The triggers refuse anything but READ COMMITTED, so each writer pins it explicitly.
- **Copies.** `CopyAnthropicUsageSample` / `CopyCodexUsageSample`, called from `api/internal/usagepoller/history.go` and `api/internal/codexusagepoller/history.go`, run as one pgx batch:
  1. `BEGIN ISOLATION LEVEL READ COMMITTED`;
  2. `set_config('lock_timeout', '200', true)`;
  3. the INSERT;
  4. `COMMIT`.
  - This only bounds lock waits. The existing "outcome unknown" contract on a deadline is kept.
  - Implementation note: after an error, the single pgx batch (`BEGIN`…`COMMIT`) leaves the connection in an aborted transaction; pgxpool should discard it, which costs a reconnect per 55P03. `pool.BeginTx` at READ COMMITTED with `SET LOCAL lock_timeout` is the conventional alternative. Confirm the choice at implementation.
- **Retention.** The retention session (`api/internal/store/history_retention.go`, its `set_config` line) also sets `default_transaction_isolation = 'read committed'`.
- **Test.** Fresh sessions after `ALTER DATABASE ... SET default_transaction_isolation = 'repeatable read'`, with a probe trigger. Both writers still succeed. A mutation removing either pin must fail the test.

### 4.5 Readiness, backfill, repair, recovery

- **State.** One row per provider: `(ready, poisoned, generation)`.
- **Invariant.**
  - `ready` ⇒ the rollup equals the aggregate of the present raw rows at every commit.
  - Not ready ⇒ the rollup is never read, and nothing falls back to the raw statements: the live route and the stored build both get a typed "not ready" result.
  - The reader reads the state in the same REPEATABLE READ snapshot as the statement.
- **Migration.**
  - Steps:
    1. `SET LOCAL lock_timeout = '5s'`;
    2. lock `users` and both sample tables in SHARE ROW EXCLUSIVE mode (enough for `CREATE TRIGGER` and the rollup FKs to `users`);
    3. create the tables, triggers, state and `CREATE STATISTICS`.
  - It ends **not ready**, with no backfill.
  - The migration number is assigned at merge time.
- **Runner.**
  - Exactly one, on its own connection, with its own timeouts. On each tick it takes the runner's session advisory lock with a try-lock and releases it when the tick's work ends, so an operator (or a repair) can hold the runner off by holding that lock between ticks; a tick that cannot take it does nothing.
  - Starts at boot and retries the pass on every tick while a provider is not ready. A poisoned provider therefore recovers once the offending raw row is gone (retention, the owner's delete, or an operator delete); a pass that finds no poison clears `poisoned`.
- **Pass.**
  1. Capture `generation`.
  2. Enumerate chunks as raw UNION rollup.
  3. Per chunk, one transaction:
     - assert READ COMMITTED;
     - take `users` `FOR KEY SHARE` and the exclusive chunk lock;
     - replace the chunk's rollup rows from a fresh snapshot;
     - delete keys the pass did not produce.
     - A raw row whose owner is missing poisons the provider.
  4. `VACUUM (ANALYZE)` the rollup tables: the measured covering reads relied on an all-visible map and the extended statistics (README, "Design notes for the PRD").
  5. Compare-and-set `ready = true` on the captured generation.
- **Repair** is an operator entry point (form and name at implementation: a CLI subcommand on its own connection that takes the runner's session advisory lock; documented in `docs/provider-usage-history.md`). It is not a SQL function or procedure: a function runs inside one transaction, so it cannot commit the invalidation before the rebuild or run one transaction per chunk, and neither a function nor a called procedure can run `VACUUM`, which must be a top-level statement. Two steps:
  1. **Invalidate.** Commit `ready = false, generation + 1` in its own transaction. Every reader snapshot taken after that commit gets the typed "not ready" result, and a pass already in flight fails its compare-and-set.
  2. **Rebuild.** Run the pass from the same client connection while holding the runner's session advisory lock (or release the lock and let the runner's next tick run it), so two passes never overlap: the chunked pass above, one transaction per chunk, `VACUUM (ANALYZE)`, then the compare-and-set on the new generation.
- **Unsupported bypass.** Disabled triggers, `session_replication_role = replica`, a data-only restore with `--disable-triggers` (or one that restores rollup data without maintenance), and logical-replication apply (which skips statement-level triggers; the initial table sync fires them) bypass maintenance.
  - **Procedure:** hold the runner off (for example by holding its session advisory lock), then invalidate, then bypass, then repair. The hold is taken before the invalidation and kept until the bypass finishes, so no pass can start after the invalidation and set `ready` on a rollup the bypass then makes stale. The invalidation commits before any trigger-bypassing write becomes visible to readers. The final repair invalidates again, as a backstop. The operator releases that hold before running repair, which takes the same lock on its own connection; a runner tick that slips in between is a full rebuild from raw rows, and repair invalidates again.
  - **Bypass without prior invalidation.** Readers may have seen a stale ready rollup from the bypassing commit until the invalidation commits. That window is outside the invariant (bypass is unsupported). Repair always invalidates first, which closes it.
- **Failure model.**
  - Tested:
    - runner or session failure while PostgreSQL survives;
    - takeover once the dead session has left `pg_stat_activity`;
    - an independent snapshot across the flip.
  - **Snapshot contract across the flip.** A reader whose REPEATABLE READ snapshot was taken before the `ready` compare-and-set commits sees `ready = false` and gets the typed "not ready" result for its whole transaction: no rollup read and no raw fallback. A reader whose snapshot is taken after sees `ready = true` and the complete rollup. No reader sees a mix. Section 5 names the test.
  - Not tested: a PostgreSQL crash.
  - Durability is PostgreSQL's configured durability. The design adds atomic visibility with the raw rows only.

### 4.6 Exact segmented read

- **Go segmenter.** Runs only when ready. It splits each route bucket `[start, min(end, now))` into aligned grains, preferring the coarsest tier. Off-grid edges and the grain containing `now` read raw.
- **Output.** Per tier, sorted, disjoint scan-range arrays of equal length: contiguous grains merged across buckets, the round-2 "v2m" ranges. The arrays are asserted in Go before execution. Optional: an SQL-side guard raises unless each tier's arrays have equal cardinality.
- **SQL composition.**
  1. Compose the segments inside the per-pair read: tier rows and raw rows, aggregated per pair.
  2. Rank inside it (v3q).
  3. Apply the caps (`rnk <= 8`, `window_total`).
  4. Aggregate.
  - The identity scan, probes, 200 cap, labels and output are #4894's.
- **Boundary argument (DST and midnight).**
  - Bucket starts and ends are instants that `analytics.ComputeBounds` (`api/internal/analytics/calendar.go`) produces. The segmenter does no calendar arithmetic: it only splits each `[start, min(end, now))` into aligned grains plus raw edges.
  - A rollup grain lies wholly inside one such interval. Its ordinal is `width_bucket(grain_start, bucket_starts)` over the route's `bucket_starts`, the same function the oracle applies to each sample's `bucket_start`, so every sample in the grain gets the grain's ordinal.
  - A 23-hour or 25-hour DST day is just a longer or shorter interval between two instants; grain alignment is to the UTC `date_bin` origin, never to local time.
  - For the day windows, when `now` is exactly a local midnight, `ComputeBounds` makes the last bucket empty (`start = end = now`; today is the latest date whose start is not after `now`). For `window=all` the last bucket starts on its bucket's Monday, so it is empty only when `now` is the midnight that starts a bucket. An empty interval yields no segment, and the oracle reads no sample at or after `now`, so the ordinals and half-open membership agree.
- **Tests.** The Go grain equals `date_bin`. Zones covered: Asia/Kolkata, Asia/Kathmandu, Pacific/Chatham, Australia/Lord_Howe and a US DST zone. Partial edge buckets are covered. A Go property test ports the prototype's tiling check (`segtest.sql`: 860 scenarios, no gap, no overlap, every instant covered once).
  - **Required: calendar differential.** Bounds come from the real Go `ComputeBounds`, not a SQL calendar. Rewritten statement against oracle, content and order, in one snapshot, at: America/New_York spring and fall transition days; Australia/Lord_Howe's 30-minute shift in both directions; and `now` exactly at a local midnight for the day windows (empty last bucket), plus `window=all` with `now` at a bucket-starting Monday midnight, in a whole-hour and a non-whole-hour zone. Fixture samples sit on both sides of each transition and of that midnight.

### 4.7 Known blockers of the provisional design (from M1)

- **(b) Retention** (README, "B. Retention", "C. Maintenance in the 0.5-scale compared database", "E. Rule (b)").
  - In the maintenance database `proto_maint`, whose fixture puts about 1,000 identities in each expired bucket, every 1000-row `DeleteExpired*` batch rolled back on the 300 ms `statement_timeout` (150 of 150, 57014 at about 301 ms).
  - In the 0.5-scale `proto`: R1 committed 6 batches of 1000 per table; at R2, Claude committed 82 of 82 batches of 1000 (max 158 ms) and Codex committed 72 of 82 batches and timed out on 10.
  - The cost scales with the distinct identities per expired bucket. The uncapped per-batch costs (0.5 s Claude, 5.0 s Codex) are diagnostic, at `statement_timeout` 0. The cause of the superlinear growth is OPEN.
  - (b) still fails.
- **(b) Copies under contention.** Some contended copy sub-runs miss their deadline or fail with 23503, within the scope the README states. Attribution of the 23503s is OPEN: the control ran with the rollup triggers installed and the constraint that fired was not recorded; the copy-versus-owner-delete race exists without rollups too (the raw tables reference `users`).
- **(c) Reads.** Admin 90d in Asia/Kolkata (+05:30), the only non-whole-hour zone timed, is a predicted miss of (c) and of the unchanged gate itself: projected 1.715 s for the two headroom statements plus #4893's 2.73 s whole-route p95 (history start, bounds, capacity, slots and gauges; not the slot statement alone) is an estimated 4.45 s, over 4 s. Asia/Kathmandu (+05:45) was checked for exactness only; no other non-whole-hour zone was run as a case zone.

Figures are in the Decision Log.

**Unmeasured levers** (none built or timed):
- Retention (README, "Levers for retention (not measured)"):
  1. hierarchical recompute (finest tier from raw, coarser from the next finer);
  2. decrement the additive columns and recompute only the maxima that need it;
  3. a 6h lock key instead of the 1-day chunk;
  4. retention-horizon semantics (a product decision);
  5. a deferred maintenance queue;
  6. a smaller maximum batch (a fallback, not a fix).
- Owner cascade: an early return in the delete trigger when no surviving owner is left in `old_rows`.
- Kolkata reads:
  - a per-tier scan mode chosen by density (coalesce ranges whose gap is cheaper to read than to probe);
  - running Claude and Codex in parallel on two connections sharing an exported snapshot. This is a route-level change.

## 5. Tests and mutations

- **Plan.** A ready-path plan-shape test: rollup range reads on the PK, extended statistics present, no raw jsonb expansion outside the edge ranges. It updates the `Params` structs and the plan guard (`api/internal/store/analytics_capacity_headroom_plan_livedb_test.go:162-170`, `hrStatementCalls`).
- **Named failing tests** (each written red first):
  - maintenance disabled (triggers off) without repair;
  - a stale aggregate;
  - premature readiness (flip before the pass ends, or without `VACUUM (ANALYZE)`). Observable, asserted before the `ready` compare-and-set commits: statistics rows exist (via `pg_stats_ext`, readable by the table owner; `pg_statistic_ext_data` needs a superuser) for each rollup table's statistics object, and `pg_class.relallvisible > 0` on every non-empty rollup table;
  - a segmentation gap or overlap.
- **Fixtures** exercise both segment kinds: rollup grains, and raw edges plus the grain containing `now`.
- **Oracle differential.** The PR #4929 raw statements become the `_test.go` oracle. Each rewritten statement is compared with the oracle in one snapshot, on content and order. Cases include conversion cases and poison.
- **Poison and ownership.**
  - Poison under retention and under the owner cascade.
  - A missing owner (poison) is distinguished from an obsolete key (deleted).
- **Two-session interleavings:**
  - a new Codex key against retention;
  - a copy against a chunk replacement;
  - retention against a copy at the chunk boundary;
  - the owner cascade;
  - retention against an owner cascade of the same owner, in both RI trigger firing orders (the section 4.3 risk);
  - a re-appearing identity;
  - a REPEATABLE READ writer rejected (INSERT, DELETE and TRUNCATE).
- **Append-only regression.** The test makes a real `enablement_rev + 1` change and asserts the error and the unchanged value. This replaces the "non-identity update allowed" case at `api/internal/store/provider_usage_history_livedb_test.go:829-832`. Adjust L817-827 if the error message changes.
- **Isolation pin** test, as in 4.4.
- **Copy error versus lost commit** (named test). Two cases on the pinned copy batch of 4.4, each asserted separately:
  - a server-confirmed 55P03 (a peer holds the exclusive chunk lock past `lock_timeout`): the rollback is known, the copy reports a failure (not "unknown"), and no sample row and no rollup change exist;
  - a lost COMMIT reply (the client connection is cut after `COMMIT` is sent and before its reply is read): the copy reports "outcome unknown", and settlement by reading the row (by payload) returns the actual outcome. Run it once where the commit landed (row present, rollup incremented) and once where it did not (no row, no rollup change).
  - A mutation that reports the 55P03 as unknown, or the lost reply as a failure, turns it red.
- **Calendar differential**, as required in 4.6 (real Go `ComputeBounds` at DST transitions and at `now` on a local midnight).
- **Runner failure model**, as in 4.5.
- **Snapshot across the flip** (named test, the 4.5 contract). One session opens a REPEATABLE READ transaction and takes its snapshot while the provider is not ready; the pass then commits the compare-and-set. Inside that held snapshot, every read returns the complete old outcome: typed "not ready", no rollup read, no raw fallback. A fresh snapshot then returns the complete new outcome: the rollup result equal to the oracle. Both providers.
- **Mutations**, each turning a named test red:
  - drop the READ COMMITTED check;
  - take shared locks in the delete trigger;
  - skip the generation compare-and-set;
  - flip `ready` before `VACUUM (ANALYZE)` (red on the premature-readiness observable: no `pg_stats_ext` rows, or `relallvisible` 0 on a non-empty rollup table, before the compare-and-set commits);
  - shift the date_bin origin;
  - drop the segment-array assertion;
  - drop a pin from 4.4;
  - read the readiness state outside the statement's snapshot (red on the snapshot-across-the-flip test).

## 6. Measurement plan

**(a) Implementation M1 go/no-go.** This is decision evidence, not gate proof.
- **Seeds, exactly:**
  - store seed ≥ 100,000 runs (`hevSeedMinRuns`, `api/internal/store/analytics_capacity_headroom_evidence_unit_test.go:60`);
  - worker-slot seed of exactly 14,011,200 rows (`hevSlotSeedRows`, :74);
  - provider seed of exactly 5,394,240 rows per table (`hevFullRowsPerProvider`, :69).
- **Settings:** `shared_buffers` 128MB and `max_parallel_workers_per_gather` 2, as #4893; `work_mem` 4MB (the route's default).
- **Run:**
  - the pass completed (`VACUUM (ANALYZE)`, then `ready` flipped);
  - 20 timed runs per case (`hevMinRuns`, :59), each case timed twice: freshly vacuumed, and after a copy write load without vacuum;
  - the M1 timing-hygiene items still open (README, the "Timing hygiene" table): `CHECKPOINT` and an autovacuum-idle wait before each timed batch, cases interleaved rather than back to back, the OS page cache controlled or its state recorded, and the sampler's presence recorded;
  - the seven #4894 gate cases, plus admin 90d in Asia/Kolkata and admin 30d and 90d in Asia/Kathmandu, with the same metric and criterion (the #4894 gate names no zone).
- **Pass metric, per case.** All three must hold:
  1. the #4894 harness's combined p95 ≤ 4 s (`hevP95Limit`). "Combined" is the route's database work in route order: the owner check (owner cases), history start, bounds, capacity, the worker-slot reader on the exact 14,011,200-row slot seed, both headroom statements and the gauges. This is the unchanged gate as the harness measures it;
  2. rule (a) at full scale (section 2);
  3. rule (b) at full scale (section 2).
  - Kolkata admin 90d is a predicted miss of item 1 (an estimated 4.45 s, section 4.7). Under option (1) of the open maintainer decision, this case (and any other relaxed case) takes the relaxed criterion the maintainer sets in PRD 4894 instead of item 1's 4 s.
- **Maintenance controls of M1, rerun at full scale** on the product copy path as changed in section 4.4 (the pinned READ COMMITTED batch with `lock_timeout` 200 ms; a 55P03 counts under (b)):
  - the copy benchmark with per-copy rowcount and outcome attribution;
  - the contended sub-runs, each reaching ≥ 100 inserting copies per provider. M1 fell short in two: S1w 74 (Codex only) and S2x 99 / 98 (README, "Contended sub-runs");
  - the owner-cascade sub-run with a no-rollup control, to attribute 23503;
  - retention at batch 1000 under the retention session's settings, on both the full-scale seed and a fixture with ≥ 1,000 distinct identities in one expired bucket (the `proto_maint` 26 h shape), unless the maintainer records a supported identity count per instance.
- **Exactness passes A and B** at full scale.
- **Reporting.** Every timeout, lock timeout and unknown outcome, each settled. The largest admissible Codex row is informational (`prds/4894-capacity-provider-headroom-read.md`:87-90).
- **Resources.** The prototype's disk rule and owned-resource protocol apply (`prds/4967-m0/README.md`, "Disk safety", "Owned-resource protocol").
  - Measured at 0.5 scale: `proto` was 4.49 GB with 6HQ, statistics and covering indexes installed and 4.71 GB after part C (decimal; README, "C. Maintenance in the 0.5-scale compared database"); peak `pgsql_tmp` 1.5 GiB (pass A).
  - Full-scale disk estimates derive from these measured peaks scaled by row count, never from pre-phase estimates.
  - The store and slot seeds were not in that database. Their sizes come from the #4894 and #4893 harnesses, which log them (`TABLE` lines, `pg_database_size`); no figure is recorded in these PRDs.
  - **Precondition:** a host whose Docker data root holds the full-scale run under the disk rule. This worker's could not (maintainer answers in the #4967 run).
- **A miss of any pass-metric item stops the run before the migration lands.**

**(b) #4894's API milestone: the gate proof.**
- The same seeds.
- Whole-route p95 through the integrated handler with real encoding.
- The actual scheduled stored build, against a matched folded base on the same fixture and database (the #4966 method, `prds/done/4892-analytics-pr-history-read.md`, "Stored pass fold check"). Report fold coverage, both wall times and the delta.

## 7. Milestones

**M1: exact provider headroom rollup and rewritten statements.**
- **Blocked by:** the open maintainer decision (Decision Log), and a revision of this PRD that applies that decision and writes a chosen and measured retention design (passing (b), measured on both the full-scale seed and the ≥ 1,000-identity expired-bucket fixture of section 6(a), unless the maintainer records a supported identity count per instance) into section 4. M1 cannot be dispatched as written.
- **Scope:**
  - Section 4, in a new migration (number at merge).
  - The section 5 tests and mutations.
  - Measurement (a).
  - An ADR for the rollup invariant, the lock protocol and the one-statement contract: ADR-4967, a new file under adr/ with its slug chosen at implementation. Link it from `ARCHITECTURE.md`.
  - Stale comments:
    - the `api/internal/store/queries/provider_usage_history.sql` header ("no advisory lock");
    - `00547_provider_usage_samples.sql` (the immutability trigger comment);
    - `docs/provider-usage-history.md` (locking and writers).
  - A changelog fragment (`scripts/lib/shipping-paths.sh`, `scripts/check-changelog-entry.sh`).
- **Acceptance:** the section 5 tests green, the mutations red, and measurement (a) passing its pass metric (section 6(a): the harness's combined p95 ≤ 4 s per case, rules (a) and (b) at full scale). A miss of any item stops the run before the migration lands.
- **In-run boundary:**
  - `task check:api`;
  - `go test -race -count=1` on the affected packages;
  - the touched LiveDB tests via `./e2e/run-store-it.sh` with zero skips;
  - the migration checks;
  - `task docs:sync` with `task check-docs:web`;
  - `task check:changelog-entry`;
  - measurement (a).
- Nothing under `.github/workflows/`.

**Then #4894's API M1**, with measurement (b). It is blocked by this M1.

**Landing obligations:** exact-head PR CI (full `test:api`, both LiveDB sweep jobs, `gate:repo`).

**Tracking.** The PR carrying this PRD (a negative result) is non-closing: #4967 stays open as the tracking issue for the open maintainer decision and the retention redesign.

## 8. Fate of the four statements

- `AnalyticsOwnerAnthropicHeadroom`, `AnalyticsAllAnthropicHeadroom`, `AnalyticsOwnerCodexHeadroom` and `AnalyticsAllCodexHeadroom` (`api/internal/store/queries/analytics_capacity.sql` at :702, :851, :999 and :1196) are **rewritten in place**.
  - Kept: names, loose identity scan, probes, caps, ranking, labels and outputs.
  - Added: the segment-array parameters.
- Their PR #4929 raw form moves to a `_test.go` oracle.
- This is the PRD's chosen disposition, subject to the open maintainer decision (Decision Log). If the maintainer chooses redesign, this fate is revisited. Until M1 lands the statements stay unused, as #4894 left them.

## 9. Decision Log

- **0.5 scale (maintainer answers in the #4967 run, 2026-12-05).** M1 ran at 0.5 scale, because the Docker data root could not hold full scale under the disk rule.
  - Rule (c) read limits apply to measured × 2 projections.
  - A projection only nominates a PROVISIONAL candidate. Full-scale measurement (a) is the go/no-go before any migration.
  - The #4894 gates are unchanged.
- **Lever 1, per-pair aggregation / work_mem (2026-12-05, measured).** Codex admin medians, raw → lever 1 at 4MB:
  - 7d 6.17 → 4.41 s;
  - 30d 41.2 → 31.2 s;
  - 90d 59.6 → 47.1 s.
  - At 256MB, 90d is 45.5 s. Projected admin 90d is 103 to 107 s against the combined admin 90d limit (1.0 s). Rejected: the per-row jsonb expansion stays (README, "P0 screening").
- **Lever 2, typed Codex child table (diagnostic).** Codex admin 7d median 3.77 s UTC, 3.99 s Kolkata. Projected combined is 8.9 / 9.4 s against 3.34 s; the per-bucket sort still spills. Rejected.
- **Lever 4, index alone (diagnostic).**
  - A Claude covering index takes admin 90d from 5.78 to 1.07 s, so Claude alone projects to 2.14 s against the combined 1.0 s limit.
  - A Codex `INCLUDE (buckets)` index measured 7.06 s against 6.17 s raw: no gain.
  - Rejected: an index cannot remove the jsonb work.
- **Lever 3, tiers (2026-12-05/06, measured).** Projected admin 90d UTC / Kolkata:
  - round 1 (first shape): H 5.76 / 9.92, HQ 5.69 / 6.82, 6HQ 4.69 / 9.10 s;
  - round 2 (segment arrays as parameters, per-pair range reads "v2m", extended statistics): H 2.21 / 6.05, HQ 2.21 / 3.07, 6HQ 0.83 / 2.41 s.
  - Single-scan "range" mode is far worse where segments are sparse (H Kolkata 32.96 s).
  - Round 1 rollup size at 0.5 scale: H 236 MB, HQ 1180 MB, 6HQ 1220 MB.
  - Round 1: the 6HQ backfill pass took 43 s (Claude) and 8 min 37 s (Codex).
- **Round 3, bounded (maintainer answers in the #4967 run, 2026-12-06).** One more round of levers, then pass A on the final shape and maintenance (b); "if nothing qualifies after this round: do not ask again; write the PRD as a negative result… leave the choice (relax that case for non-whole-hour zones vs redesign) as an open maintainer decision". Measured:
  - **30-minute tier, 6H30.** Kolkata rows −17 percent, the same 54,000 probes, time within noise, rollup 748 MB against 1220 MB. 6H30 is the cheaper design if :15/:45 zones may read raw edges; that is a maintainer call.
  - **Outer ranking v3q.** Admin 90d combined median UTC / Kolkata 0.421 / 1.201 → 0.253 / 1.014 s.
  - **Covering rollup reads.** v3q 0.253 / 1.014 → 0.248 / 0.828 s.
  - **Final installed candidate** (v3q6HQ + statistics + covering):
    - admin 90d Kolkata: median 0.852, max 0.857, projected 1.715 s against 1.0 s;
    - admin 90d UTC: projected 0.488 s;
    - seven of eight cases pass in both zones.
  - **Remaining Kolkata cost** (instrumented): Codex per-pair read 714 of 735 ms (54,000 probes, 423,540 rows), Claude 268 ms.
- **Exactness (a): PASSES.**
  - Pass A at 0.5 scale on the final shape: 336 of 336, 0 differences (strict readiness, 14 calendars × 3 zones × 4 clocks × 2 providers).
  - Pass B after maintenance: 84 of 84.
  - `m0r.verify()` 0 / 0.
  - Both passes ran at `work_mem` 256MB. The 4MB equivalence is an analytical argument: the ORDER BY keys are unique (README, "Pass A at 0.5 scale on the exact final shape").
  - **Not demonstrated in M1: DST and an empty last bucket.** The prototype calendar (`prds/4967-m0/bounds.sql`, `m0.case_bounds`) covers non-DST zones only (its LIMITATION note: UTC, Asia/Kolkata, Asia/Kathmandu), and its structural check raises on any bucket with `start >= end`, so `now` at a local midnight was never compared. Exactness at DST transitions and at an empty last bucket rests on the section 4.6 argument until the required calendar differential (section 4.6) passes.
- **Maintenance (b): FAILS** (README, "E. Rule (b)").
  - **Copies, uncontended:** 10,004 inserting copies per provider; p99 2.2 / 3.7 ms; guard about 0.2 ms at p50 (Codex).
  - **Retention:** in `proto_maint` (about 1,000 identities per expired bucket) all 150 batches of 1000 rows rolled back on 57014 at about 301 ms; in the 0.5-scale `proto`, Claude committed 82 of 82 batches of 1000 (max 158 ms) and Codex 72 before 10 timed out. The cost scales with the distinct identities per expired bucket and is superlinear in batch size, cause OPEN; the uncapped per-batch costs (0.5 s Claude, 5.0 s Codex) are diagnostic, at `statement_timeout` 0. With the product's controller in `proto_maint`, commits happen at 50 to 968 rows (`B_ret_adaptive` and S3) and every sixth to eighth batch still times out (`B_ret_adaptive`: 12 of 100 Claude, 101 of 674 Codex), with commits up to 311.6 ms there; in `proto` (`C_ret_r2_adaptive`) Codex commits reach 340.1 ms, with 55 × 57014.
  - **Contended copies:**
    - S3 deadline misses at batch 1000: 76 / 74 of 600. They are conditional on retention R below about 25 h 05 min, within about 65 minutes after a chunk boundary.
    - 23503 on 33 copies during owner cascades (attribution OPEN, section 4.7).
    - Deadline unknowns: 16 in the 30-day cascade, 61 in an adversarial worst-case chunk replacement.
  - **Cascade:** cost multiplied by 4.6 to 4.8 against a single unlogged baseline.
  - **Retention must be solved before any migration lands.**
- **Triggers rather than a watermark or background rollup (2026-12-06), qualified by (b).**
  - The reasons for triggers: a background rollup leaves a lagging tail that must be read raw, and that raw jsonb read is the cost being removed; retention deletes the old end every tick, so a watermark would need invalidation anyway.
  - The qualification: uncontended copies stayed within budget (p99 2.2 / 3.7 ms), and so did the inserting copies of the contended S1, S1h and S2 sub-runs (max 64.7 ms, S1h Codex; README, "Contended sub-runs"). The misses were S1w (61 deadline outcomes), S3 (76 / 74 deadline outcomes at batch 1000, max 250.3 ms; 3 / 3 with the controller) and the cascade cases (S2 and S2h: 33 × 23503; S2x: 16 deadline outcomes). Every (b) failure except the unattributed 23503 errors stems from synchronous maintenance in the triggers (the retention recompute, the chunk locks, the cascade cost). The copy statement takes no lock on `users` in its guards (plain reads; only the FK check's `FOR KEY SHARE`, `api/internal/store/queries/provider_usage_history.sql` header), so the 23503 race with an owner delete can occur without any trigger.
  - Contrast ADR-4700 (`adr/4700-run-usage-model-folds.md`), which rejected per-row triggers on a hot upsert table and folds a non-fresh remainder live. An asynchronous fold with a watermark read in the same snapshot, in that style, avoids the synchronous maintenance and stays exact; the cost of its raw tail is unmeasured. It is a candidate for option (2), redesign, not rejected.
- **Online backfill, not in the migration.** Backfill inside the migration would hold the `users` and sample-table locks for minutes: the 6HQ Codex pass took 8 min 37 s at 0.5 scale (round 1). The api startup probe allows 5 minutes (`deploy/chart/values.yaml`, `startupProbe`). Rejected.
- **1-day lock chunk.** Every tier divides it, which bounds retention's lock count at min(1000, distinct (identity, day) pairs), with the lock-table caveat of section 4.3. Cost: retention's exclusive chunk locks meet copies in the same chunk (S3). A 6h key is an unmeasured lever.
- **Exclusive delete locks, shared insert locks.** Increments commute, but a recompute needs a stable chunk to be exact.
- **Maintenance-mode trigger bypass declined.** It would add a second state that every writer must read. Bypass is unsupported; the operator invalidates before it and repairs after it (section 4.5), which restores the invariant.
- **Durability scope.** The rollup is derived data. It is visible atomically with its raw rows, durable as PostgreSQL is configured. A PostgreSQL crash was not tested.
- **M1 disk-fill incident (disclosure).** A `m0r.verify()` at default `work_mem`, with no temp cap and outside the sampler, filled the Docker filesystem after 14 minutes. The transaction aborted and its temp files were removed. Fixed: `work_mem` 1GB, `temp_file_limit` 5GB, a disk check and the sampler. Full-scale estimates must derive from the measured peaks (README, "Mistakes made here").
- **OPEN MAINTAINER DECISION (2026-12-06).** Choose one:
  - **(1)** relax the admin 90d case where it is predicted to miss: Asia/Kolkata (+05:30), the only non-whole-hour zone timed; Asia/Kathmandu (+05:45) was checked for exactness only, and no other non-whole-hour zone was run as a case zone, so which zones a relaxation covers is part of the decision. This changes the #4894 live gate for that case (an edit of PRD 4894 by the maintainer); it is not "gates unchanged". Or
  - **(2)** redesign the read (candidates include the asynchronous fold above).
  - Either way, retention (b) must be solved and measured before any migration lands.
  - 6HQ is recorded as the best measured candidate, with Kolkata admin 90d as a predicted miss. Any provisional selection in this PRD is subject to this decision.
  - Context: retention is opt-in and off by default, and uzi never deletes a `users` row (an operator does, by hand; `docs/provider-usage-history.md`), so the owner-cascade cases arise only from operator SQL.
- **PostgreSQL ≥ 16 (settled, 2026-12-06).** Already required by existing migrations and queries (section 4.2).
- **Open: 6HQ or 6H30** (raw :15/:45 edges; maintainer).
- **Open: infra-owner flags.** Autovacuum reloptions on the rollup tables, and the WAL and backup volume the rollup tables add.
- **Open: replication and data-only restore.** A data-only restore with `--disable-triggers` (or one that restores rollup data without maintenance), and logical-replication apply (which skips statement-level triggers; the initial table sync fires them), bypass maintenance; the section 4.5 procedure applies (invalidate first, repair afterwards). To be confirmed for the supported topologies.
- **Open: what the route shows while a provider is not ready.** The store returns a typed "not ready" result and runs no headroom statement; the rendering is #4894's DTO decision.
