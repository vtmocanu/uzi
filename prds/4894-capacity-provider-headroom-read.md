# PRD #4894: Capacity analytics read the recorded provider usage-limit history

**Issue**: #4894
**Builds on**: PRD 4692 (`prds/done/4692-provider-usage-limit-history.md`), which records the samples and left "any read API" to a later issue.
**Blocked by**: the worker-slot samples PRD (#4893). Both change the Capacity DTO, handler and fixtures, so they land in sequence.
**Status**: Open. The #4894 run's plan split section 6's M1 into three run milestones; its first (the store statements, their tests, the plan guard and the measurement harness) is delivered, so section 6's M1 is only partly delivered. The API, the full measurement, docs and specs are deferred by the maintainer (2026-12-01) after the M1 measurement predicted a miss on the live gate. Follow-up PRD 4967 (`prds/4967-provider-headroom-read-design.md`) records the read-design investigation (a negative result with a provisional design and an open maintainer decision); the API (section 6 M1 remainder) is blocked by PRD 4967 M1, which waits on that decision and also needs a measured retention redesign.

## 1. Problem

uzi keeps one accepted Claude and Codex usage-limit reading per credential per five-minute bucket:
- `anthropic_usage_samples` and `codex_usage_samples`, migration `00547_provider_usage_samples.sql`.

The Capacity route shows only the current gauge. `not_tracked[]` reports `historical_provider_headroom` as null with reason `not_tracked` (`api/internal/handler/analytics_capacity.go`, `capacityNotTracked`). Nobody can see whether the limits were tight last week.

## 2. Outcome

The Capacity route reports usage-limit headroom history per credential and bucket, kept separate from the live gauges, with explicit gaps.

Acceptance examples:
- **Claude credential.** Five-hour usage peaked at 92% on Tuesday. The response has `headroom.anthropic.identities[i].buckets[Tue].five_hour = {min_headroom_pct: 8, max_used_pct: 92, samples: n}`. `gauges` still shows the current observation with `time_basis current_observation`.
- **Null five-hour reading.** The column is nullable. When every sample in a bucket lacks it, `five_hour` is null with reason `not_reported` while `seven_day` still has values.
- **Codex account.** A Codex account with an approximate reset in a window has `approximate_reset: true` on that window's bucket.
- **Deleted or disabled credential.** A Claude token deleted after sampling still appears, with `label: null` and `deleted: true`; its history survives because the sample tables have no FK on the identity. A token that was only disabled keeps its label, with `disabled: true`.
- **Codex windows.** Two Codex windows that share a bucket id but differ in slot or length appear as two windows.
- **Empty bucket.** A bucket with no accepted sample has reason `no_samples`, never 0.

## 3. Out of scope

- Changing pollers, cadence, admission rules, retention or the writers from 4692.
- Worker slot samples (#4893).
- Changing the live gauges, their scope rules or the vault observation.
- Attributing shared quota to repo, harness or kind filters.
- The `/api/v1` jobs API, the TUI, the CLI (no analytics reader in `api/cmd/uzi`; no change) and any page.

## 4. Modules and seams

**Two store readers**, separate sqlc statement pairs (owner and all-users, textually identical except the scope lines) in `api/internal/store/queries/analytics_capacity.sql`, one per provider.
- They are called from `api/internal/handler/analytics_capacity.go` inside the existing snapshot, and so by the stored all-time builder.
- As in B1, they are separate statements, so `DecodeAnalyticsCapacityDoc` is untouched.

**Scope.**
- Owner, the scoped user's samples (`user_id`).
- Admin all-users, every user's.
- `effective_scope.unattributed_selectors` as for the gauges.

**Identities.**
- One per `(user_id, user_secret_id)` (Claude) or `(user_id, provider_account_id)` (Codex) with at least one sample in the window.
- **Claude labels:** `user_secrets.label`, read regardless of `disabled_at`, with `disabled: true` for a disabled token. The live gauges filter to enabled tokens (`AnalyticsOwnerAnthropicGauges`); history must not hide a token that was disabled later. `deleted: true` and a null label only when the `user_secrets` row is gone (hard delete, `user_secrets.sql`).
- **Codex labels:** `aliases[]`, the labels of the `user_secrets` rows linked to the account, as the gauge's `CodexAccountRateLimitDTO.Aliases` does but regardless of `disabled_at`, each with its `disabled` flag. The list can be empty. `deleted: true` only when the `codex_provider_account` row is gone (hard delete, `account_reset_links.sql`).
- `user_id` and `email` are set only on admin all-users, as for the gauges.
- Order: user, then identity id. Capped at 200 per provider, the gauge cap, with `truncated`.

**Per identity and bucket:**
- **Claude:** `five_hour` and `seven_day`, each `{min_headroom_pct, max_used_pct, samples}` over the non-null readings, where headroom is `100 - used`.
- **Codex:** per window. A window's identity is `(bucket id, slot, window_seconds)`, where slot is `primary` (`s1`) or `secondary` (`s2`) in the stored projection (`docs/provider-usage-history.md`, "Codex payload policy"). Bucket id alone can merge distinct windows. A null stored window length is a stable key value of its own (`window_seconds: null`), never merged into a known length.
  - At most 8 windows per identity, chosen by the number of samples, then bucket id, slot and window seconds; `windows_truncated` when there are more.
  - Each window has the same three fields over non-null `used_percent`, plus `approximate_reset` (any `rd` in the bucket).

**Size limit.**
- The cardinality caps still allow about 166,000 Codex window-bucket cells, so the serialized `headroom` member is capped at 1 MiB in both the live response and the stored document.
- When over, whole identities are dropped from the end of one cross-provider order until it fits, and `size_truncated: true` is set. That order is Claude identities, then Codex, each by user then identity id, so Codex is evicted first.
- The cap is checked on the encoded bytes, so the live and stored paths agree.

**Gaps:**
- `no_samples`;
- `not_reported` (every sample in the bucket has a null reading);
- `outside_retention` (bucket wholly older than the configured horizon, passed to the handler as in B1);
- `before_first_sample` (wholly before the earliest retained sample of that identity). It does not claim why.

**All-time calendar: unchanged**, as in the worker-slot PRD.
- `headroom` buckets only on the route's run-derived calendar.
- It carries its own `history_start`.
- Samples before the calendar start, or a scope with samples but no runs, are disclosed as `outside_calendar_samples` with `outside_calendar: true`.

**DTO** (internal `/api`; optional additive field):
- `AnalyticsCapacityDTO` gains `headroom` with `time_basis sampled_5m`.
- Member order is `slots`, `headroom`, then `gauges`, which stays the stored document's final member (`encodeCapacityWithoutGauges`).
- `historical_provider_headroom` leaves `not_tracked[]`.
- Stored documents built before the upgrade lack `headroom` until the next build; docs say absent means "not yet computed".

**Resource bounds.**
- Row sizes, two different things from 4692:
  - the projection ceiling is 4 KiB of jsonb (a payload over it is skipped);
  - the measured physical row size is about 666 B typical and 2,128 B at the largest admissible payload.
- At most 105,120 rows per identity-year.
- Output is bounded by 200 identities × 8 windows × the calendar's bucket cap, and by the 1 MiB serialized cap.
- **Measurement first.** The run's first step is a measurement spike on the seed below, before any API code. That way a miss is found at the start, not at the end:
  - 200 Claude and 200 Codex identities × 90 days at 4692's typical row sizes (218 B Claude, 666 B Codex);
  - one owner with 4 credentials × one year for `window=all`;
  - the largest admissible Codex row (2,128 B physical) measured separately and reported as informational, not as a gate.
- **Gates**, on the typical seed:
  - **Live:** owner and admin all-users at 7d, 30d and 90d, plus the owner at `window=all`. Pass is each p95 at most 4 s, on top of the worker-slot reader.
  - **Stored build:** one full scheduled all-time pass within 5 minutes, with the time this PRD adds reported.
- If the spike shows a miss, the run stops and asks the maintainer before writing the reader. It adds no rollup or index on its own.

## 5. Testing decisions

- LiveDB tests in `api/internal/handler` for every example in section 2, plus:
  - owner vs admin scoping;
  - the 200-identity and 8-window caps with deterministic order, and the 1 MiB size cap with `size_truncated`;
  - a credential that sampled before any run, and a scope with samples but no runs (disclosed, not bucketed);
  - a Codex account with all aliases disabled or unlinked (empty or disabled `aliases`, not `deleted`);
  - the readings that 4692's admission rules drop are absent, not 0.
- A plan-shape test in the `analytics_capacity_plan_livedb_test.go` style.
- `TestAllTimeStoredBytesMatchLiveRouteLiveDB` and `TestAllTimeCapacityLiveGaugesLiveDB` stay green, with a variant whose `headroom` is non-empty, and `gauges` still last.
- Contract fixtures re-recorded from the Go output, plus the web mirror and its contract test.
- Mutations, each turning a named test red:
  - read the live gauge instead of samples;
  - render a null reading as 0;
  - drop the window cap.
- **In-run boundary:** as in B1.
- **Exact-head PR CI:** as in B1.

## 6. Milestones

**M1: provider headroom history on Capacity.** Blocked by: #4893 merged and PRD 4967 M1.
- Everything in section 4.
- Docs: `docs/usage-analytics.md` Capacity, and `docs/provider-usage-history.md` loses "nothing reads this history". `task docs:sync`.
- A `specs/human.md` AI-synced edit (the Capacity line listing headroom as `not_tracked`), and a changelog fragment.
- Acceptance: the examples in section 2, the caps, the plan-shape test, the stored-bytes and live-gauge tests, and the measurement within bounds.

## 7. Decision Log

- **History kept apart from the live gauges.** It has a different `time_basis` and its own field. The gauges keep their live path in the stored document.
- **Min headroom and max used per bucket.** "Did we run tight" is the question the history answers; an average would hide the peak.
- **Deleted credentials stay, unlabelled; disabled ones keep their label.** Samples survive by design (no FK). The gauges' enabled-only filter is right for "now" but would hide history.
- **Codex window identity includes slot and length.** The bucket id alone can merge a primary and a secondary window.
- **Deterministic caps plus a byte cap.** The identity cap matches the gauges (200); the per-identity window cap (8) and the 1 MiB serialized cap bound the output when Codex windows change over time.
- **Measure before building.** The volume risk is known, so a spike decides it at the start of the run instead of failing the gate at the end.
- **`before_first_sample` makes no claim about why.** The earliest retained sample cannot tell pre-tracking from retention.
- **Separate PRD from worker slots**, because it is a separate outcome with its own volume risk.
- **Replacing a `not_tracked` measure** changes shipped behaviour; confirmed with the maintainer (2026-11-30).
- **Plan decisions (2026-12-01, #4894 run; proposed at plan approval, updated as the run measures).** These are the design for the deferred API unless noted. Only the store-statement items shipped in this run: identity order, per-provider `history_start`, `(user_id, identity)` matching, the SQL window cap (rank <= 8 and `window_total`) and the query shape. The 1 MiB figures come from a test-local prototype estimate.
  - The harness selector selects the provider, as for the gauges: `harness=claude` makes `headroom.codex` `not_selected` with no identities, and vice versa. Repo and kind are listed in `headroom.effective_scope.unattributed_selectors` with reason `shared_quota_not_attributable`.
  - No savepoint: a headroom statement error fails the request, as for slots.
  - Identity order is `user_id`, then the identity uuid (index order, stable across email changes). The admin gauges order by email, so the 200 identities kept can differ from the gauge's 200.
  - `history_start` and the outside-calendar count are per provider, over every in-scope identity, not only the 200 kept.
  - A Codex window absent from a route bucket is `no_samples` with `samples: 0`; an identity whose samples carry no window is listed with `windows: []`.
  - The owner `window=all` case is `evid-0001@e2e` with 2 Claude + 2 Codex credentials x 365 days. A 4 + 4 owner is informational only.
  - One `force_custom_plan` pair wraps the two headroom statements and restores the incoming setting; slots keeps its own pair.
  - Every read, probe, aggregation and join matches on `(user_id, identity)`; label, alias and account joins carry `user_id`.
  - The window cap is enforced in SQL (rank <= 8 plus `window_total`) and validated in Go (`windows_truncated`; more than 8 window rows for an identity is an error).
  - The 1 MiB cap binds on large fleets by design: on the measurement seed, admin all-users 30d and 90d drop every Codex identity and part of the Claude set (the eviction order above). The statements still read the full workload. The cap is proven by encoding: evict from the end, re-encode, repeat until the member fits; `size_truncated` is true exactly when an identity was dropped.
  - A bucket wholly outside retention follows slots: bucket and value reasons `outside_retention`, values null, observed `samples` kept.
  - Query shape: identities are found by a recursive loose scan of the primary key, then per-pair primary-key probes; the in-window probe is a `LIMIT 1` scalar subquery and the Codex window read carries `OFFSET 0`, both deliberate fences that keep owner reads on the primary key (a plain `EXISTS` became a hashed scan of the `bucket_start` index, and the window read was pulled up into a hash join over it). No new index, rollup or migration.
- **M1 measurement and the go/no-go (2026-12-01, #4894 run).** Harness `api/internal/store/analytics_capacity_headroom_evidence_livedb_test.go` (tag `analyticsevidence`), run at revision db8b956d7 on a run-owned postgres:18.7 container: shared_buffers 512MB, work_mem 4MB (the route's), warm cache, the #4893 worker-slot table empty (the slots step ran on no rows). 202 Claude and 202 Codex identities, seeded time-major; 3 timed runs per case, so the reported p95 is the maximum. Later harness commits change Phase B error handling, labels, the stored-estimate check (both reads are now checked) and the full-run preflight (it now needs the exact 14,011,200-row slot seed); none of them changes the statements timed or the 0.1-scale figures below.
  - **Measured at 0.1 scale** (539,712 rows per table):
    - Owner 7d, 30d and 90d: median 0.18, 0.23 and 0.24 s for the route's database work; the 4-credential owner at `window=all`: 0.65 s.
    - Admin all-users 7d: median 7.68 s, max 7.78 s, of which the Codex headroom statement took about 7.0 s and the Claude one 0.48 s. At this scale the 7d window already holds the same in-window headroom rows per identity as the full seed. The run still differs from the full seed (the worker-slot table was empty, the tables were smaller, and planner inputs and probe costs differ), so it indicates, but does not establish, a miss on the 4 s gate at full scale.
    - Admin all-users 30d and 90d: hit the 8 s snapshot deadline on the first run. On a stored-build snapshot (instrumented EXPLAIN) the Codex statement took about 12.6 s and the Claude one 0.75 s; the Codex statement sorts externally, writing about 0.99 GB of temp at the 4MB work_mem.
    - All-users `window=all` headroom statements (the stored-pass share): Claude 0.68 s, Codex 10.0 s. That is about 1.3 us per Claude row and about 18.5 us per Codex row; the Codex cost is the per-row jsonb expansion (2 buckets x 2 windows) plus the spilled sort.
    - Seed representativeness: (heap + primary key) per row 245.4 B Claude and 689.5 B Codex, inside the +-15% band around 218 and 666 B (not enforced at smoke scale); primary-key leaf density 51%. The largest admissible Codex row (0.01 scale, 10,000 rows, informational) takes 2,991.7 B per row once its TOAST storage is counted (every row compressed out of line), against the 2,128 B in `docs/provider-usage-history.md`. Reading 10,000 such rows (100 accounts) with the owner Codex statement over 90 days took a median of 1.28 s on the uncommitted candidate of the repair commit (informational).
  - **Extrapolated from the 0.1-scale run, not measured.** Linear extrapolation is likely optimistic here, not a proven bound: the per-row cost rose with scale, the temp written per row tripled, and at full scale the two tables (about 5 GB) no longer fit in shared_buffers; a full-size plan could still differ. Admin all-users 90d reads about 5.2M rows per table: about 6.6 s for Claude and about 100 s for Codex by linear extrapolation, plausibly about 7.3 s and 120 s at the instrumented EXPLAIN per-row cost, against 4 s for the whole route. The 4-credential owner at `window=all` comes to about 4 s, a likely miss. The stored pass: about 3 minutes measured for the existing pass (#4893) plus about 107 s of headroom statements (the first-run figures) is about 4 min 47 s, within this extrapolation's error of the 5-minute gate; neither a pass nor a miss is established, and it needs a full-scale measurement.
  - **Decision (maintainer, 2026-12-01).** Stop before the API: no handler, DTO, web, docs or specs change in this run, and `historical_provider_headroom` stays in `not_tracked`. The four statements stay unused until the follow-up decides their fate. No rollup, index or migration was added.
  - **Levers for the follow-up** (dba review): aggregate per pair inside the per-pair read or raise work_mem for the statement so the grouping hashes in memory (removes the temp I/O, not the jsonb parsing); store Codex windows as typed columns or a child table at write time; an exact rollup keyed by identity, window and hour (counts, maxima and any-true compose; hourly fits whole-hour time-zone offsets only, so offsets like +05:30 need 15 or 30 minutes), which cuts rows about 12x and is what admin 90d needs, since Claude alone extrapolates to about 6.6 to 7.3 s at full scale on raw rows. An index alone cannot avoid the jsonb work.
  - **Known gap.** The harness's Phase B route-error branch (an informational error instead of a test failure) has no test: it needs a database, and the route has no seam to inject a failure.
- **Read design follow-up (2026-12-06, #4967 run).** PRD 4967 (`prds/4967-provider-headroom-read-design.md`) records a negative M1 result at 0.5 scale.
  - **Provisional design.** An exact, trigger-maintained 6h + 1h + 15m rollup ("6HQ"), read by segmented statements. It is exact on every measured case, but subject to an open maintainer decision: its admin 90d in Asia/Kolkata is a predicted read miss, and its retention maintenance fails.
  - **The four statements.** If the provisional 6HQ design is kept, they are rewritten in place (names, scan, caps, ranking and outputs kept) and their raw form becomes the `_test.go` oracle.
  - **Gate proof.** This PRD's API milestone proves both gates, unchanged unless the maintainer takes PRD 4967's option (1), at full scale on the provider and worker-slot seeds (and the store seed): the whole-route p95 through the handler, and one complete scheduled stored pass against a matched folded base.
