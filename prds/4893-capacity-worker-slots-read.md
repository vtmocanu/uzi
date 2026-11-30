# PRD #4893: Capacity analytics read the recorded worker slot samples

**Issue**: #4893
**Builds on**: PRD 4693 (`prds/done/4693-worker-capacity-samples.md`), which records the samples and left "any read API" to a later issue. PRD 4731 (`prds/done/4731-scoped-run-capacity-api.md`) put reading them out of scope.

## 1. Problem

uzi samples every registered worker's slots and active runs once per five-minute bucket (`worker_capacity_samples`, migration `00548_worker_capacity_samples.sql`), but the Capacity route reads none of it.
- `not_tracked[]` reports `slot_count` and `utilization` as null with reason `not_tracked` (`api/internal/handler/analytics_capacity.go`, `capacityNotTracked`).
- Occupancy is an approximation from run intervals, with "no slot denominator, percentage or clamp" (`docs/usage-analytics.md`, Capacity).

Nobody can see how many slots were online or how full they were.

## 2. Outcome

The Capacity route reports, per bucket, the sampled online slots, the sampled ordinary occupancy and a slot-use percentage computed only from matching samples. Every gap is explicit, and the approximate concurrency stays as it is.

Acceptance examples:
- **Steady worker.** An owner has one online worker with 4 slots and 2 ordinary runs active in every sample of a UTC day. That day's `slots.buckets[d]` has `online_slots 4`, `ordinary_occupancy 2`, `slot_use_pct 50`, `sampled_slots 288` and `bucket_slots 288`.
- **Offline half day.** The same worker is offline for half the day but still sampled. Coverage stays 288/288, and `online_slots` is 2.
- **Unattributed samples.** An `unavailable` sample still adds its cap to `online_slots`, but adds to neither side of `slot_use_pct`, and counts in `excluded.unattributed`.
- **Samples before any run.** A worker that sampled before the owner's first run has those samples disclosed in `slots.outside_calendar_samples`. An owner with samples and no runs gets no buckets (the calendar is unchanged), with `slots.outside_calendar: true` and the count.
- **Empty and unknown buckets.**
  - A bucket with no sample of any kind has every value null with reason `no_samples`, never 0.
  - A bucket with only stale or offline samples is sampled, with `online_slots` 0, `ordinary_occupancy` 0, and `slot_use_pct` null with reason `zero_denominator`.
  - A bucket whose only online sample has an unknown cap has `online_slots` null with reason `no_capacity_samples`, and the point is counted in `excluded.capacity_unknown_slots`.
- **Retention.** With opt-in history retention on, a bucket wholly older than the horizon has reason `outside_retention`.

## 3. Out of scope

- Changing sampling, cadence, retention or the sampler from 4693.
- Provider usage-limit history (a separate PRD).
- `parked_duration`, which stays in `not_tracked[]`.
- Changing occupancy (`interval_overlap`) or the live gauges.
- The `/api/v1` jobs API, the TUI, the CLI (`api/cmd/uzi` reads no analytics route; no change), and any page.

## 4. Modules and seams

**One store reader**, a separate sqlc statement pair (owner variant and all-users variant, kept textually identical except the scope lines) in `api/internal/store/queries/analytics_capacity.sql`.
- It is called from `api/internal/handler/analytics_capacity.go` inside the route's existing analytics snapshot, and so by the stored all-time builder (`analytics_precomputed.go`, `d.capacityHistory`).
- It is a separate statement, so `DecodeAnalyticsCapacityDoc` and `AnalyticsCapacityDoc`, which decode only the existing capacity statement's jsonb, are untouched. The handler sets the new DTO field from the reader's rows.

**Scope.**
- Owner: the caller's workers (`worker_capacity_samples.user_id`, using `worker_capacity_samples_user_idx (user_id, bucket_start)`).
- Admin `user=<uuid>`: that user's workers.
- Admin all-users: every worker (the `bucket_start` btree, migration `00558`).
- Ephemeral and isolated-lane workers are included, and their sample counts are disclosed (`ephemeral_samples`, `isolated_lane_samples`).
- Repo, harness and kind selectors cannot partition workers. They are listed in `effective_scope.unattributed_selectors`, as the gauges do today.

**The five-minute grid.**
- Samples sit on the grid their `bucket_start` names.
- A grid point `g` belongs to a route bucket when `bucket_start <= g < min(bucket_end, now)` (half-open, in the route's timezone, so DST days and the partial final bucket get their true counts).

**Sample classes.**
- **Capacity sample:** `freshness = 'online'` and a known `max_concurrent_runs`, whatever its attribution. 4693 records caps for every sample, and `docs/worker-capacity-samples.md` says only online rows are capacity.
- **Use sample:** a capacity sample that also has `attribution = 'owner'`, so its occupancy counts are known.
- Stale and offline samples contribute 0 capacity. Unknown-cap samples are excluded from both classes and counted.

**Per route bucket:**
- `bucket_slots`: the grid points in the bucket.
- `sampled_slots`: the grid points with any sample in scope (any freshness). Coverage is `sampled_slots / bucket_slots`.
- `online_slots`: the mean, over the capacity grid points, of the summed caps of the capacity samples at that point. A capacity grid point is a sampled point where every online sample has a known cap. A point with any online unknown-cap sample cannot establish its capacity, so it is excluded and counted in `excluded.capacity_unknown_slots`. A point where every sampled worker is stale or offline is a capacity point with a known 0.
- `ordinary_occupancy`: the mean, over the use grid points, of the summed `ordinary_active` of their use samples. A use grid point is one where every online sample is a use sample. A point with any online unattributed or unknown-cap sample cannot establish its occupancy, so it is excluded and counted in `excluded.occupancy_unknown_slots`. A point with only stale or offline samples is a use point with occupancy 0.
- `slot_use_pct`: summed `ordinary_active` divided by summed `max_concurrent_runs`, over the use samples of the use grid points. It is never clamped.
- Empty populations, per metric:
  - `online_slots` is null with `no_samples` when the bucket has no sample at all, and with `no_capacity_samples` when it has samples but no capacity grid point;
  - `ordinary_occupancy` is null with `no_use_samples` when the bucket has no use grid point;
  - `slot_use_pct` is null with `no_use_samples` in that case, and with `zero_denominator` when the use points' summed cap is 0 (for example, all offline).
- `cross_check_lane_active` and `chat_active` are reported as separate means over the use grid points, never mixed into ordinary.
- `excluded`: counts by cause:
  - samples: `unattributed` (out of use), `unknown_cap` (out of both);
  - grid points: `capacity_unknown_slots`, `occupancy_unknown_slots`.
- `stale_or_offline`: the count of stale and offline samples, which add 0 capacity.
- A worker that never sampled at a point is a gap the reader does not invent. The docs state this.

**All-time calendar: unchanged.**
- The route's calendar, and with it the envelope's `history_start`, `from` and bucket widths, stays as it is: derived from the scope's runs (`handler/analytics.go` `d.historyStart`), including the empty-scope rule in `specs/human.md`.
- `slots` carries its own `history_start` (the earliest retained sample in scope) and buckets only on the route's calendar.
- Samples that fall before the calendar start, or a scope with samples but no runs (where the calendar has no buckets), are not bucketed. They are disclosed as `outside_calendar_samples` (a count) with `outside_calendar: true`, never invented into buckets.
- Repo, harness and kind selectors already shape the run calendar. Samples cannot be selected by them, so they do not move the calendar either.

**Gaps:**
- `no_samples`;
- `outside_retention` (bucket wholly older than the configured retention horizon, which the handler receives through the analytics dependencies from the value `parseHistoryRetention` in `config.go` parses);
- `before_first_sample` (bucket wholly before the earliest retained sample in scope).

`before_first_sample` does not claim why; it can be pre-tracking or retention.

**DTO** (internal `/api`; optional additive field per `.claude/rules/go.md` "DTO changes"):
- `AnalyticsCapacityDTO` gains `slots` with `time_basis sampled_5m`.
- It must sit before `gauges`, which stays the stored document's final member (`serveStoredCapacity`, `encodeCapacityWithoutGauges`).
- `slot_count` and `utilization` leave `not_tracked[]`.
- Stored all-time documents built before the upgrade lack `slots` until the next build. The field is optional, and docs say absent means "not yet computed".

**Resource bounds.**
- The reader runs inside the existing snapshot transaction, 8 s deadline (`store/analytics_snapshot.go`) and admission slots (`api/internal/analytics/admission.go`), and returns one row per route bucket. Bucket count stays bounded by the existing calendar (at most 104 for `all`, 90 for day windows). It adds no stored bytes, connection or background work.
- Pass/fail on 500 workers × 90 days of samples (about 13M rows), plus one owner with 10 workers × one year (`window=all` reads every retained sample: 105,120 rows per worker-year), measured for the whole Capacity route:
  - **Live:** owner and admin all-users at 7d, 30d and 90d, plus the owner at `window=all` on the one-year seed. Pass is each p95 at most 4 s.
  - **Stored build:** one full scheduled all-time pass (bounded by `defaultBuildBound` = 10 minutes for all sections). Pass is the pass within 5 minutes, with the time this PRD adds reported.
- On a miss the run stops and asks the maintainer. It does not add a rollup table or an index on its own; a rollup would be its own PRD.

## 5. Testing decisions

- LiveDB tests in `api/internal/handler` for every example in section 2, plus:
  - owner vs admin scoping;
  - a DST bucket and a partial final bucket on the half-open grid;
  - offline-but-sampled workers;
  - samples before the first run, and samples with no runs at all;
  - ephemeral and isolated-lane disclosure.
- A plan-shape test in `api/internal/store/analytics_capacity_plan_livedb_test.go` style.
- `TestAllTimeStoredBytesMatchLiveRouteLiveDB` and `TestAllTimeCapacityLiveGaugesLiveDB` stay green, with a variant whose `slots` is non-empty, and `gauges` still last.
- Contract fixtures `fixtures/api-contract/analytics_capacity.{zero,full}.json` re-recorded from the Go output, plus the web mirror `web/src/lib/apiTypes.ts` and `web/src/lib/apiContract.test.ts`.
- Mutations, each turning a named test red:
  - count stale or offline caps as capacity;
  - count `unavailable` samples in `slot_use_pct`;
  - drop unattributed caps from `online_slots`;
  - clamp `slot_use_pct`;
  - render a missing bucket as 0.
- **In-run boundary:**
  - `task check:api`, the touched LiveDB tests with zero skips, and the measurement;
  - `task docs:sync` + `task check-docs:web`, `task check:changelog-entry`.
- **Exact-head PR CI:** full `test:api`, both LiveDB sweep jobs, `gate:repo`, `test:web`.

## 6. Milestones

**M1: sampled slots, occupancy and slot use on Capacity.** Blocked by: none.
- Everything in section 4.
- Docs: `docs/usage-analytics.md` Capacity (the "no slot denominator" sentence changes), and `docs/worker-capacity-samples.md` loses "nothing reads this history". `task docs:sync`.
- A `specs/human.md` AI-synced edit of the Capacity line that lists slots and utilization as `not_tracked`, and a changelog fragment.
- Acceptance: the examples in section 2, the plan-shape test, the stored-bytes and live-gauge tests, and the measurement within bounds.

## 7. Decision Log

- **Capacity and use use different sample classes.** Online known caps count as capacity whatever their attribution: the cap is recorded, and only occupancy is unknown. Use needs attributed occupancy, so unattributed samples leave both sides of the percentage and are counted. Stale and offline caps are not online capacity (recording doc) and add 0.
- **Coverage counts any sample.** Measuring it from qualifying samples only would turn "the worker was offline" into "we did not look".
- **The shared calendar is not changed; outside samples are disclosed.** Moving the `window=all` start to the earliest sample would change a shipped envelope contract (`history_start`, `from`, bucket widths, the empty-scope rule), and samples cannot honour the repo, harness and kind selectors that shape that start. Rejected: a sample-driven calendar start.
- **Slot use only from matching samples.** A percentage built from different sample sets is wrong exactly when coverage is uneven. Rejected: dividing approximate concurrency by sampled slots.
- **Coverage is against the bucket's five-minute slots, not a worker roster.** A window-wide roster would count normal worker churn (ephemeral workers) as gaps.
- **A separate statement, not a fold into the capacity statement.** It keeps the existing doc decoder and statement unchanged and the new read independently testable.
- **No rollup table.** The measurement decides first; a rollup is a new subsystem and gets its own PRD if needed.
- **Split from provider headroom.** That is a separate outcome with its own volume risk (Codex jsonb rows up to 4 KiB), so it gets its own run.
- **Replacing two `not_tracked` measures** changes shipped behaviour; confirmed with the maintainer (2026-11-30).
