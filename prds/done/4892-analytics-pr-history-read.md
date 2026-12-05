# PRD #4892: Analytics read the recorded PR merge and close history

**Issue**: #4892
**Status:** Done (created 2026-11-30, done 2026-12-02; M1 and M2 implemented, reviewed and measured). M1 measurement (2026-12-01, owned throwaway database `cdr-4892-ev-<random>` created and removed by the run; seed: 140,177 runs with `UZI_EVIDENCE_QUALITY_SEED=1`, plus 20,001 PR heads and 240,346 events, including a 200,002-event heavy PR): every live-route p95 is at most 4 s on base `2e8165c24` and on the candidate (worst: Spend admin 90d, 3.41 s base and 3.89 s candidate), and every candidate Spend and Quality sample matched the independent oracle. The stored all-time pass misses the 5-minute bound already on base: base 5m24.3s (Spend alone 5m04.8s), candidate 5m31.5s (+7.2 s); both COMPLETE, inside the 10-minute `defaultBuildBound`; accepted by the maintainer as a base miss (Decision Log). At default planner settings the owner statement reads runs through `idx_runs_repo` over the owner's repos (about 22,750 rows examined, from EXPLAIN's per-loop averages; the owner has 28,111 runs); accepted by the maintainer (Decision Log). M2 measurement (2026-12-01/02, a second owned throwaway database created and removed by the run; seed: 140,147 runs (140,145 from the store seed with `UZI_EVIDENCE_QUALITY_SEED=1` plus the 2 heavy-PR runs, the same basis as M1's 140,177), plus 20,001 PR heads and 240,346 events): on the final reader every one of the 30 live-route p95s is at most 4 s on base `2e8165c24` and on the candidate (worst: Spend admin 90d, 3.47 s base and 3.90 s candidate; Spend owner `window=all` 2.86 s base and 3.26 s candidate), and every candidate Spend, Quality and Flow sample matched the independent oracles, including all five `run_end_to_merge` members. The stored all-time pass is 5m26.6s on base and 5m23.6s on the candidate (-3.0 s from one run each, the noise floor unmeasured; M1's +7.2 s came from an earlier candidate on a different seed; Spend alone 5m06.9s and 5m03.1s), both COMPLETE inside the 10-minute `defaultBuildBound`, the same accepted base miss. Two M2 candidates missed on the way and were fixed under maintainer decisions (Decision Log): the run-end join (Spend owner `window=all` 5.12 s) and Spend computing an unused run end (Spend admin 90d 4.01 s).
**Builds on**: PRD 4691 (`prds/done/4691-pr-merge-close-history.md`), which records the history and left "any read API" to a later issue.

## 1. Problem

uzi records when each watched PR merged or closed (`pr_history_heads`, `pr_history_events`, migration `00546_pr_history.sql`), but no analytics route reads it.
- Quality's `rework.merge_day_activity` and `rework.run_end_to_merge_seconds` are hard-coded to null with reason `not_tracked` (`api/internal/handler/analytics_quality.go`, `qualityNotTracked()`).
- `docs/quality-analytics.md` still says "the merge moment itself is not recorded", which has been false since 4691.
- Spend and Quality cannot say how many PRs merged or closed per bucket, and Flow cannot say how long a PR waited between the end of its delivery run and its merge.

## 2. Outcome

The Spend, Quality and Flow analytics routes report PR merge and close timing from the recorded history, with explicit coverage, and never invent missing history.

Acceptance examples (owner route; the owner's connection observed every event):
- **Merges by bucket.** Three PRs first merged on Monday, two with forge times and one observed only. Spend for that week has `pr_outcomes.buckets[Monday].merged.value` = 3 and `pr_outcomes.merged_time_sources` = `{provider: 2, observation_fallback: 1}`.
- **Reopened PRs.** A PR closed, reopened and closed again on one day counts as one close that day. Closed on Monday and again on Wednesday, it counts once on each day.
- **Before tracking.** A window starts before `history_start`, and a PR first seen already merged carries a forge merge time inside it. That merge counts in its bucket, whose `merged.coverage` is `pre_tracking`. The bucket containing `history_start` is `partial`.
- **Run end to merge.** Flow's `run_end_to_merge` reports `p50_seconds`, `p90_seconds` and `measured` for PRs first merged in the window. Quality's `rework.run_end_to_merge_seconds` carries the same p50, with reason `no_merge_history` when nothing is measured. Neither field reports `not_tracked` any more.

## 3. Out of scope

- New recording, new forge requests, or changes to how 4691 writes history or retention.
- Backfilling PRs no watcher observed, or history before tracking started.
- Changing the existing merge-witness counts (`merged_prs`, `cost_per_merged_pr`, `pr_units`, `delivery_funnel`).
- The `/api/v1` jobs API, the TUI, the CLI (`api/cmd/uzi` reads no analytics route; no change), and any page.

## 4. Modules and seams

**One shared store reader**, `pr_outcomes`, as one new sqlc statement pair in `api/internal/store/queries/analytics*.sql`.
- It is one owner variant and one all-users variant, kept textually identical except for the scope lines, as the existing analytics statements are.
- It is called by the Spend, Quality and Flow handlers inside the route's existing analytics snapshot, and so by the stored all-time builder, which reuses the live handlers (`api/internal/handler/analytics_precomputed.go`).

**Population.**
- A PR is `(repo_id, mr_iid)`.
- Owner and admin `user=<uuid>`: the PR's repo connection is owned by the scoped user (`repos.connection_id` → connection `user_id`), and at least one of the scoped user's runs references it and passes the route's repo, harness and kind filters (delivery kinds only). The merge witness identifies a PR the same way (repo and MR) but filters by user only (`api/internal/store/queries/analytics.sql` `AND w.user_id = @user_id::uuid  -- owner-only`); this reader additionally requires the scoped user to own the repo's connection. 4691 records only connection-owner observations, so no owner sees timing another owner's connection observed.
- Admin all-users: any run of any user, with the same filters.
- PRs are deduplicated before any event is read. The window filters events, not runs.

**Query plan.**
- The PR set comes from runs. The owner statement reads runs bounded by the owner, through `idx_runs_user` or through `idx_runs_repo` over the owner's repos, with owner and connection scoping intact. On the `idx_runs_user` path each probe is restricted to the owner's runs, and rows examined on runs (counted across all loops, including rows removed by filter) stay within the owner's run count only for a plan that reads each run once. The plan-shape test `api/internal/store/analytics_pr_outcomes_plan_livedb_test.go` disables sequential scans, requires at least one runs node to use `idx_runs_user` (showing that path exists under the test settings; other index paths stay available) and checks the rows budget over all runs nodes on its own small seed; it does not prove the planner picks the path by default. On the `idx_runs_repo` path the scan can also read other users' runs on the owner's connection repos before the user filter removes them; results stay correctly scoped by the owner and connection filters, and only the cost bound differs. The evidence fixture's measurement (Decision Log, 2026-12-01) was taken on the `idx_runs_repo` path and held there because of that fixture's data, not as a general bound. Admin all-users uses a runs scan.
- Then a per-PR lookup on `pr_history_events_pr_idx (repo_id, mr_iid, id)`.
- The `observed_at` partial index is not used: it excludes `first_merge` rows (migration `00555_pr_history_events_observed_at_idx.sql`).

**Event time.**
- `provider_at` when `time_source = 'provider'`, otherwise `observed_at`.
- Buckets use the route's timezone and bucket width.

**Merges.**
- Only `first_merge` events count, so at most one per PR ever (unique index `pr_history_events_first_merge_uq`).
- An observation-only bootstrap first merge is excluded and counted in `bootstrap_without_time`. Its time is when watching started.

**Closes.**
- `to_state = 'closed'` events, counted at most once per PR per bucket.
- A counted close takes the time source of the earliest close event of that PR in that bucket.
- Observation-only bootstrap closes are excluded and counted as above.

**Coverage.**
- `history_start` is `min(pr_history_heads.created_at)` over the in-scope PRs: the first observation. Heads are never trimmed by retention (`history_retention.sql`), so it does not drift.
- A forge-timed event earlier than `history_start` (a bootstrap of an already merged or closed PR) is still a real event. It is counted in its bucket, and a bucket wholly before `history_start` has series coverage `pre_tracking`, which can be an undercount. Such a bucket can also hold later non-bootstrap events timed before `history_start`; see the coverage list below.
- **Retention horizon.**
  - When opt-in retention is on, the horizon is `now - retention` at request time, or `generated_at - retention` for a stored document.
  - The sweep deletes ordinary events with `observed_at < cutoff` and never deletes first merges (`DeleteExpiredPRHistoryEvents`). The reported horizon is computed from the API clock. A sweep can remove closes with event times at or after that horizon if its database cutoff is later and its deletions are visible to the reader's snapshot. complete describes coverage against the reported boundaries.
  - The handler receives the configured retention through the analytics dependencies, from the value `parseHistoryRetention` in `config.go` parses (`analyticsDeps.historyRetention`; before this PRD no analytics dependency carried it).
  - An earlier policy, possibly shorter or since switched off, may already have deleted events inside today's horizon, and the database cannot tell. So every response carries the limitation code `retention_policy_history_unknown`, whether or not retention is configured now. `complete` therefore means complete within the known boundaries.
- **No head in scope.** When no in-scope PR has a head row, `history_start` is null. Every bucket's `merged` and `closed` are then null, with reason and coverage `not_recorded`, so "no tracked PRs" is never shown as zero.
- **Per-series coverage on each bucket**, separately for `merged` and `closed`:
  - `complete`;
  - `partial` (the bucket contains `history_start` or, for closes, the horizon);
  - `pre_tracking` (wholly before `history_start`; the value counts every counted event whose event time falls in such a bucket, and can be an undercount). Sources: a backdated forge-timed bootstrap (a PR first seen already merged or closed), or a later non-bootstrap event, provider-timed or observation-fallback, whose event time precedes `history_start`. An observation-fallback event can do so because a head's `created_at` (the reader's first observation, the database clock at insert, `migrations/00546_pr_history.sql`) is not the event's observation time, which is the watcher's timestamp taken in `api/internal/forgesvc/mr_watch.go`; a provider-timed event can also carry a forge time earlier than the first observation while the head has no provider time yet;
  - `retention_trimmed` (closes wholly before the horizon; value null).
  - First merges are never trimmed, so `merged` is never `retention_trimmed`.
  - Precedence when a closes bucket qualifies twice: `retention_trimmed` over `pre_tracking` over `partial` over `complete`. A bucket wholly before both `history_start` and the horizon is `retention_trimmed` (value null): surviving backdated closes there are not a complete count, because other closes in it may already be deleted.

**Limitation codes.** A closed set, mapped from the `docs/pr-history.md` "Coverage limits" items. "Always" means emitted on every response that has `pr_outcomes`.

| Coverage limit (docs/pr-history.md) | Code | Emitted |
|---|---|---|
| Same-state early return | `reverted_transitions_unseen` | always |
| Terminal states stored before tracking | `pre_tracking_terminal_states` | always |
| Non-owner observations | `connection_owner_observations_only` | always |
| Issue-lane watch rules | `unwatched_prs_not_recorded` | always |
| Board-free self-eviction | `unwatched_prs_not_recorded` | always (same code) |
| Close-edge gap | `close_edge_gap` | always |
| Older, tied and clock-skewed observations | `skewed_observations_dropped` | always |
| Rolling deploy | not surfaced (transient) | never |
| Down migration | not surfaced (the tables are gone) | never |
| Cross-check child delete deadlock | not surfaced (a delete-race outcome on a repo that is then gone, so its PRs leave the scope) | never |
| (retention, from #4695) | `retention_policy_history_unknown` | always |
| (observation-time fallback) | `observation_time_fallback` | when any counted event uses it |

**Run end to merge.**
- Cohort: in-scope PRs whose counted first merge falls in the window.
- For each PR: the seconds from the latest `finished_at` of its delivery runs that pass the same scope and filters and ended at or before the merge, to the merge event time.
- A PR with no such run counts as `no_run_end`.

**DTO** (internal `/api`; optional additive fields per `.claude/rules/go.md` "DTO changes"):
- Spend and Quality gain `pr_outcomes`:
  - `history_start`, `closed_start`;
  - `buckets[]` of `{index, merged, closed}`, where `merged` and `closed` are each a nullable number with a reason plus a `coverage` value;
  - `merged_time_sources`, `closed_time_sources`;
  - `bootstrap_without_time`;
  - `limitations[]`.
- Flow gains `run_end_to_merge` `{p50_seconds, p90_seconds, measured, no_run_end, time_sources}`.
- Quality's `rework.run_end_to_merge_seconds` becomes that p50. Its `rework.merge_day_activity` becomes first merges in the window divided by the days with at least one merge. Both use reason `no_merge_history` when empty.
- Stored all-time documents built before the upgrade lack the new fields until the next build (`specs/human.md` all-time snapshot entry). The new fields are optional, and docs say an absent field means "not yet computed", never zero.

**Resource bounds.**
- The reader adds no stored bytes, connection or background work, and runs inside the existing 8 s snapshot deadline (`store/analytics_snapshot.go`), which it shares with each route's existing statements.
- Pass/fail is measured for the whole route, not the reader, on the 120,000-run seed that `specs/human.md` uses for analytics (an admin all-users `window=all` request already takes about 10 s there, which is why that view is served from the stored snapshot), plus 20,000 PRs with history:
  - **Live requests:** the Spend, Quality and Flow routes, owner and admin all-users, at 7d, 30d and 90d, plus the owner at `window=all`. Pass is each p95 at most 4 s (half the 8 s deadline), measured before and after the change.
  - **Stored build:** one full scheduled all-time pass (`analyticsprecompute`, bounded by `defaultBuildBound` = 10 minutes for all sections). Pass is the whole pass within 5 minutes, with the time this PRD adds reported separately.
- On a miss the run stops and asks the maintainer; it does not add an index or a rollup on its own.

## 5. Testing decisions

- LiveDB tests in `api/internal/handler`:
  - every example in section 2;
  - owner vs admin all-users scoping, plus a cross-owner case: user B's run references a PR on user A's connection, and B sees no timing;
  - a forge-timed bootstrap before tracking, and an observation-only bootstrap;
  - a retention-trimmed close next to a retained first merge;
  - the run-end filters.
- A plan-shape LiveDB test for the reader in the style of `api/internal/store/analytics_capacity_plan_livedb_test.go`.
- `TestAllTimeStoredBytesMatchLiveRouteLiveDB` stays green, with a variant that has non-empty `pr_outcomes`.
- Contract fixtures re-recorded from the Go output (`fixtures/api-contract/analytics_{spend,quality,flow}.{full,zero}.json`), plus the web mirror `web/src/lib/apiTypes.ts` and `web/src/lib/apiContract.test.ts`.
- Mutations, each turning a named test red:
  - drop the `first_merge` filter;
  - count observation-only bootstraps;
  - bucket by `observed_at` only;
  - drop the connection-owner join.
- **In-run boundary:**
  - `task check:api`, the touched LiveDB tests through `./e2e/run-store-it.sh` or a direct handler run with zero skips, and the measurement above;
  - `task docs:sync` + `task check-docs:web`, `task check:changelog-entry`.
- **Exact-head PR CI:** full `test:api`, both LiveDB sweep jobs, `gate:repo`, `test:web`.

## 6. Milestones

**M1: merges and closes per bucket on Spend and Quality, with merge-day activity.** Blocked by: none.
- The reader with population, coverage, retention and limitation codes; `pr_outcomes` on both DTOs; Quality's `merge_day_activity` switches from `not_tracked`.
- Fixtures and web mirror. Docs: `docs/usage-analytics.md`, `docs/quality-analytics.md`, and `docs/pr-history.md` loses "nothing reads this history". `task docs:sync`, a `specs/human.md` AI-synced edit (the Quality line that lists these fields as `not_tracked`, plus Spend), and a changelog fragment.
- Acceptance: examples 1 to 3, the cross-owner test, the plan-shape test, the stored-bytes test, the measurement.

**M2: run end to merge on Flow and Quality.** Blocked by: M1 (same reader and PR set).
- `run_end_to_merge` on Flow; Quality's `run_end_to_merge_seconds` switches from `not_tracked`; docs, `specs/human.md` (Flow) and fixtures.
- Acceptance: example 4; no `not_tracked` left for these two fields in code, fixtures, docs or specs.

## 7. Decision Log

- **Event time is the forge time when present.** That is what a reader means by "merged on Monday". Observation-only events are kept and disclosed, because dropping them hides real merges. Rejected: observation time only, which skews toward poll cadence.
- **Merges count once, on the first merge.** A reopened and remerged PR is one delivery, and the unique index already guarantees one first merge per PR.
- **Closes count once per PR per bucket.** Rejected: every close event (it inflates churny PRs) and only the last close (it loses real later closes).
- **Bootstraps count only with a forge time.** A bootstrap with the forge's own time is a real event (4691 example 3). Rejected: excluding every bootstrap, which drops real merges of PRs first seen already merged.
- **`history_start` comes from the PR heads, and backdated events still count.** Heads are never trimmed, so the start does not drift with retention. A forge-timed bootstrap before it is a real event: it is counted and its bucket is marked `pre_tracking`, not dropped and not shown as complete. Rejected: the earliest retained event (it drifts forward under retention and then excludes real merges), and a cutoff that drops backdated events (it hides the only known merges of those buckets).
- **Connection-owner scoping.** It matches how 4691 records and how the merge witness identifies PRs. Rejected: any referencing run, which exposes another owner's observations.
- **Run end to merge stays in this PRD.** It reads the same PR set and events and is a small second slice. Splitting it would duplicate the population and coverage work.
- **Additive optional fields, not a new route.** The routes are internal and their consumers already read these sections.
- **Merge-witness counts stay as they are.** They answer "is it merged" from the last state, including PRs merged before tracking; the history answers "when".
- **Replacing `not_tracked` on the two Quality fields** changes shipped behaviour; confirmed with the maintainer (2026-11-30).
- **Retention horizon on the API clock (2026-11-30, owner-decided).** The reader's horizon is `now - retention` on the API clock; the sweep's cutoff comes from the database clock (`statement_timestamp()`, `api/internal/store/history_retention.go`). A sweep with a later cutoff can remove closes at or after the reported horizon once its deletions are visible to the reader's snapshot. Disclosed under `retention_policy_history_unknown` rather than closed with a database-clock read; `complete` describes coverage against the reported boundaries. Supersedes the earlier "every close at or after the horizon is retained" claim.
- **`closed_start` is the later of `history_start` and the horizon (2026-11-30).** It is the reported coverage boundary for closes (the later of the first observation and the retention horizon), not a guarantee that every later close is stored, since an earlier policy or a later database-clock sweep can remove some; it equals `history_start` when retention is off.
- **`history_start` is the earliest stored head creation timestamp (2026-11-30).** That is the start time of the transaction that first observed the PR. It is not the envelope's `history_start` (Monday of the earliest run's week), and the docs say so.
- **Inclusive bucket boundary (2026-11-30).** A bucket that starts exactly at `history_start` or the horizon "contains" it and is `partial`.
- **Day starts are computed in Go; SQL only tests membership (2026-11-30).** Same rule as the calendar, so DST and skipped dates need no calendar arithmetic in SQL.
- **Result-preserving window prefilter (2026-11-30).** The reader probes only heads and events observed at or after the window start. An event counted in the window has event time at or before its observation time, and no event is observed after its head's watermark, so nothing counted is dropped. The prefilter lives only inside the event probe, never on the heads that set `history_start`. Limit: a still-watched PR has a recent watermark, so its whole retained history is read.
- **The stored Spend build computes `pr_outcomes` once per build call (2026-11-30).** The reader input does not depend on `split` or `breakdown`, so the 25 Spend variants share one result.
- **Measurement runs only on an owned throwaway database (2026-11-30).** Never against a shared or production database.
- **Measurement placement (2026-11-30).** M1 measures its own candidate reader; M2 re-measures the final reader after run end to merge is added.
- **Stored all-time pass over 5 minutes is a base miss (2026-12-01, maintainer decision).** On the M1 seed the base `2e8165c24` pass took 5m24.3s (Spend alone 5m04.8s) and the candidate 5m31.5s (+7.2 s); both COMPLETE inside the 10-minute `defaultBuildBound`. The base time is not fixed here (the maintainer will track it in a separate issue); M2 re-measures the stored pass the same way.
- **Owner runs read bounded by the owner, not pinned to `idx_runs_user` (2026-12-01, maintainer decision).** At default settings the planner reads runs through `idx_runs_repo` over the owner's repos (about 22,750 rows examined across loops, below the owner's 28,111 runs). The plan evidence asserts the bound (`idx_runs_user`, or `idx_runs_repo` probed at most once per repo on the owner's connections; rows examined at most the owner's runs) instead of the index; the gate plan-shape test still proves the `idx_runs_user` path exists.
  - (2026-12-05, #4957) Qualifier: the rows-examined cap on the `idx_runs_repo` path is a measured property of the evidence seed and the harness's fixture budget, not a general bound, because other users' runs on the owner's repos can be read before the user filter removes them.
- **Run end as a per-PR running maximum, not a join (2026-12-01, maintainer decision).** The first M2 reader joined each counted merge to the scoped runs (`LEFT JOIN ... finished_at <= merge`, `max`). Under the cached generic plan that became a nested loop rescanning every scoped run per merge, and Spend owner `window=all` p95 rose to 5.12 s (limit 4 s). The run end is now a running maximum partitioned by PR over a UNION ALL of the scoped run ends and the counted merges, run ends before the merge on a tie, filtered to merge rows after the maximum, so no plan can rescan; results are identical (verified with EXCEPT ALL at seed scale). The generic-plan guard asserts the `CTE re` shape (a WindowAgg, no join) and its fixture reproduces the old rescan, so it fails on the old form. No index, rollup or cap.
- **Spend skips the run end it never reads (2026-12-02, maintainer decision).** The running maximum sorts every scoped delivery run with an MR, which pushed Spend admin 90d to 4.01 s. Both UNION branches carry `@with_run_end::boolean`; Spend passes false (the run-end inputs are never read under a generic plan, and its response is byte-identical), Quality and Flow pass true. A test pins which sections ask for it.
- **Stored pass fold check (#4966, 2026-12-03, measurement; maintainer decisions).** Follow-up to the base-miss entry above. At the tested revision `4fe907b11`, with usage folded, the stored all-time pass is under 5 minutes on this fixture: no code change. The scope is the tested revision `4fe907b11` on this fixture only. It does not explain the historical `2e8165c24` miss, whose folding state and hardware stay unknown.
  - **Fixture and host.**
    - Two fresh instances of the #4892 seed recipe: the store seed with `UZI_EVIDENCE_QUALITY_SEED=1`, plus the PR history seed. Each was on an owned throwaway postgres:18.7 container, followed by `VACUUM (ANALYZE); CHECKPOINT`.
    - Unfolded instance: 140,308 runs, 136,065 fold-eligible.
    - Folded instance: 140,270 runs, 136,027 eligible, 845,964 `run_usage` rows, 20,001 PR heads, 240,346 events, database 1,517,721,279 B.
    - Worker host: 4 CPUs, 105 GB RAM. One-minute load average 1.1 to 2.8 at the start and end of each timed phase of both instances. No other PostgreSQL container was visible on the worker's Docker daemon at the sampled phase boundaries. At the stored-pass boundaries the one-minute load was 2.04 at the start and 1.23 at the end of the unfolded pass, and 2.36 and 1.82 for the folded pass. These are boundary samples only; they do not establish whether contention occurred during either pass.
    - The pre-seed disk estimate was an upper bound: heap plus TOAST about 1.34 GB raw ×1.5 = 2.0 GB (wide text columns at raw width), indexes about 4.9M entries × 40 B ×1.5 = 0.3 GB, TEMP staging 0.075 GB, `runs` rewrites 0.22 GB. Data = 2.0 + 0.3 + 0.075 + 0.22 ≈ 2.6 GB; WAL = 3 × 2.0 + 0.075 + 3 × 0.3 + 2 × 0.22 ≈ 7.4 GB. The measured database was 1.52 GB.
  - **Settings, and deviations from the #4892/#4893 runs (which record no temp cap and no autovacuum setting).**
    - PG defaults: `shared_buffers` 128MB, `work_mem` 4MB, `max_parallel_workers_per_gather` 2, data checksums on.
    - Deviations: `autovacuum=off` (the seed and the fold are each followed by an explicit `VACUUM (ANALYZE)`; `runs`, `run_usage`, the fold, cross-check, review and PR history tables had no dead tuples when either stored pass started; the stored-docs table still held the previous diagnostic publish's deleted rows), and `temp_file_limit=2GB` (maintainer decision; confirmed by `SHOW` in a fresh session, never hit).
    - Statement logging at 250 ms, for attribution only.
    - The harness builds with history retention 0, and the five sections share the scheduler's single 10-minute pass budget (`defaultBuildBound`).
    - Every counted phase exited 0 with its log writer also exiting 0. No diagnostic needed the "harness timing assertion failed" label.
  - **Unfolded pass (first instance).** `FOLD-COVERAGE` folded=0. `SECTIONS-PASS COMPLETE total_wall=5m21.509s`.
    - Per section: Spend 5m1.19s, Reliability 14.37s, Capacity 1.16s, Quality 2.22s, Flow 2.51s.
    - Spend in-pass by variant (all 25 `AnalyticsAllSpend` executions matched to their keys by order and by the split/breakdown parameters): 11.01 to 13.29 s each, 297.5 s of Spend's 301.2 s.
  - **Fold.**
    - A 15-minute fold deadline missed on the first instance: 129,600 of 136,065 folded (95.2%), so that attempt was not measured.
    - The maintainer raised the deadline to 30 minutes for a fold-only rerun on a fresh instance. All 136,027 eligible runs folded in 15m41s (`no_state=0 stale=0`).
  - **Folded pass (second instance, the gate sample).** `FOLD-COVERAGE` 100% folded. `SECTIONS-PASS COMPLETE total_wall=3m14.642s over_5min=false`.
    - Per section: Spend 2m54.21s, Reliability 14.48s, Capacity 1.17s, Quality 2.21s, Flow 2.51s.
    - Spend in-pass by variant (all 25 matched): 6.25 to 7.97 s each, 170.4 s of Spend's 174.2 s. The `usage_model` split is the slowest (7.55 to 7.97 s); the other splits take 6.25 to 6.94 s.
    - The rest of Spend (`history_start`, `pr_outcomes`, statements under 250 ms, encoding) is not attributed.
    - Spend in-pass seconds per variant (unfolded P1 | folded P4):

      | split | breakdown | unfolded | folded |
      |---|---|---|---|
      | `usage_model` | `primary_model` | 12.59 | 7.77 |
      | `usage_model` | `harness` | 12.54 | 7.55 |
      | `usage_model` | `repo` | 13.29 | 7.97 |
      | `usage_model` | `kind` | 12.90 | 7.64 |
      | `usage_model` | `user` | 12.82 | 7.59 |
      | `harness` | `primary_model` | 11.53 | 6.35 |
      | `harness` | `harness` | 11.49 | 6.31 |
      | `harness` | `repo` | 12.01 | 6.58 |
      | `harness` | `kind` | 11.62 | 6.25 |
      | `harness` | `user` | 11.69 | 6.64 |
      | `repo` | `primary_model` | 11.82 | 6.62 |
      | `repo` | `harness` | 11.64 | 6.65 |
      | `repo` | `repo` | 12.06 | 6.78 |
      | `repo` | `kind` | 11.62 | 6.64 |
      | `repo` | `user` | 11.69 | 6.88 |
      | `kind` | `primary_model` | 11.38 | 6.59 |
      | `kind` | `harness` | 11.42 | 6.68 |
      | `kind` | `repo` | 11.39 | 6.63 |
      | `kind` | `kind` | 11.01 | 6.36 |
      | `kind` | `user` | 12.68 | 6.51 |
      | `user` | `primary_model` | 11.74 | 6.63 |
      | `user` | `harness` | 11.47 | 6.65 |
      | `user` | `repo` | 11.75 | 6.94 |
      | `user` | `kind` | 11.66 | 6.51 |
      | `user` | `user` | 11.73 | 6.70 |
  - **Standalone Spend builds (diagnostic, each on the same instance as its pass).** 25 variants unfolded (first instance) took 305.0 s (p50 12.08 s per variant), right after the fold (second instance) 174.9 s (p50 6.71 s), and in the folded steady state (second instance) 171.1 s (p50 6.70 s).
  - **Reading.**
    - The two passes ran on different seed instances, so they are separate observations, not a paired speedup.
    - Only Spend reads the fold tables. The other four sections agree within about 0.1 s across the two passes.
    - Every figure is a single run on a shared worker.
  - **Outcome (maintainer decision, 2026-12-03).** The issue's option "the folded steady state is already under 5 minutes" holds. No optimization and no gate restatement follow. No second folded sample was taken.
