---
title: Usage analytics API
order: 47
audience: user
---

# Usage analytics API

A read-only API for spend, reliability, capacity and flow over time: filter
options, a Spend document with daily (or weekly) buckets, ranked splits, two
cost ratios, a cache-read ratio, the ten most expensive runs, a per-group
breakdown and [PR merge and close counts](#pr-outcomes-spend-and-quality) per
bucket, a Reliability document with run outcomes, failure causes, a rolling
failure rate and a ranked breakdown, a [Capacity](#capacity) document with
approximate concurrent-run occupancy, a usage-wait share, sampled worker slots
and current provider gauges, and a [Flow](#flow) document with live waits, activity, timing and
delivery evidence. The historical figures are computed on the server from one
database snapshot. It is API only: there is no web page or `uzi` command for it
yet, and `GET /api/usage` and `GET /api/admin/usage` are unchanged.

Options and Spend share this boundary with another section, Quality (retained
rework, CI-fix, cross-check and judge coverage), at
`/api/analytics/quality` and `/api/admin/analytics/quality`. It is documented
in [Quality analytics API](quality-analytics.md); the parameters, errors,
admission and calendar below apply to it too, except where that page says
otherwise.

Every dollar figure is recorded spend (an estimate for comparison), not a
bill. Capacity reports no dollars.

## Routes and authorization

| Scope | Routes | Who |
|---|---|---|
| Owner | `GET /api/analytics/options`, `GET /api/analytics/spend`, `GET /api/analytics/reliability`, `GET /api/analytics/capacity`, `GET /api/analytics/quality`, `GET /api/analytics/flow` | Any signed-in user (session or `uzc_` Bearer). Always the caller's own runs. |
| Admin | `GET /api/admin/analytics/options`, `GET /api/admin/analytics/spend`, `GET /api/admin/analytics/reliability`, `GET /api/admin/analytics/capacity`, `GET /api/admin/analytics/quality`, `GET /api/admin/analytics/flow` | An admin session, or a Bearer token with the `admin_ro` scope. |

- The owner route never reads a user from the query. An admin calling it sees
  only their own runs, and a `user` parameter there is a 400.
- An ordinary Bearer token never reaches the admin routes, even when its owner
  is an admin (403).
- The paths are literal. Any other `/api/analytics/...` path, such as a section
  that does not exist yet, is a 404.
- Spend is the only section with `split` and `breakdown`; Quality rejects both.

## Parameters and errors

| Parameter | Values | Default | Notes |
|---|---|---|---|
| `window` | `7d`, `30d`, `90d`, `all` | `30d` | Calendar dates, see [Calendar](#calendar). On the admin all-users scope (`user` omitted or `user=all`), `all` is served for Spend, Reliability, Capacity, Quality and Flow from a [scheduled snapshot](#all-time-view-for-all-users-snapshot): Options lists it there only while `UZI_ANALYTICS_SNAPSHOT_INTERVAL` is not `0`, and with the setting at `0` all five reject `window=all` with a 400. Owner and admin `user=<uuid>` keep `all`. Options accepts and ignores `window`. |
| `tz` | an IANA name | `UTC` | Must be known to both the database and the server. Empty, `Local` and names over 64 characters are invalid. |
| `repo` | a repo UUID | none | Hyphenated 36-character form only. |
| `harness` | `claude`, `codex` | none | |
| `kind` | a run kind, `delivery` or `supporting` | all kinds | In Spend, `chat` is accepted but only feeds `untracked_chat_runs`. On Capacity it gives empty run measures (occupancy and usage wait) and `excluded_kind_selected` `chat`; [sampled slots](#sampled-slots) are not partitioned by kind. Reliability's delivery figures use only the delivery kinds of the selection, and its `supporting_failures` uses the selection's supporting kinds, see [Reliability](#reliability). In Flow, chat feeds `waiting_now`, `activity.created`, `first_start_delay` and `plan_response`, but not finished activity, the delivery funnel, approval or `issue_elapsed`. |
| `split` (spend) | `usage_model`, `harness`, `repo`, `kind`, plus `user` on an admin all-users response | `usage_model` | Top 5 groups plus Other. |
| `breakdown` (spend, reliability) | `primary_model`, `harness`, `repo`, `kind`, plus `user` on an admin all-users response | `repo` on Spend, `primary_model` on Reliability | Top 50 rows plus Other. |
| `user` (admin only) | `all` or a user UUID | `all` | Omitting it is byte-identical to `user=all`. |

- Every invalid value is a 400 naming its parameter (`invalid window`,
  `invalid tz`, ...). The message never echoes the value, SQL or other
  sensitive text.
- Spend, Reliability, Capacity, Quality and Flow on the admin all-users scope with
  `window=all` are a 400, `window all not available for all users`, when
  `UZI_ANALYTICS_SNAPSHOT_INTERVAL` is `0`; nothing is built then. It is answered
  before any analytics database work (authentication runs first) and is not a 503.
- Those five sections on the admin all-users scope with `window=all` and the
  setting on are answered from the snapshot, only unfiltered and in UTC: a valid `repo`,
  `harness` or `kind` filter, or a `tz` other than the literal `UTC`, is a 400
  `all-time view across all users is only available unfiltered in UTC`. Values
  rejected before any database work keep their own 400 first (`tz=Local` and
  names over 64 characters are `invalid tz`, a malformed repo UUID is
  `invalid repo`). Timezone names and repos that pass that syntax check are not
  checked against the database on this path, so they get the unfiltered-in-UTC
  400. For Spend (and Reliability's `breakdown`), `split` and `breakdown` are
  validated after these checks; a `split` on Reliability, Capacity, Quality or
  Flow, or a `breakdown` on Capacity, Quality or Flow, is not an allowed
  parameter there and is rejected first as `invalid split` or `invalid breakdown`. See [All-time view for all users](#all-time-view-for-all-users-snapshot).
- Repeated and empty parameters are invalid (`invalid <name>`). An unknown
  parameter is a 400 `unknown parameter`. A query string that does not parse
  (a bad percent-encoding or a `;`) is a 400 `invalid query`; it is never
  silently replaced by defaults.
- `split` or `breakdown` on `/options`, `/capacity`, `/quality` or `/flow`, `split` on
  `/reliability` (it has a breakdown but no split), and `split=user` or
  `breakdown=user` anywhere but an admin all-users response, is `invalid split`
  or `invalid breakdown`. Flow takes only `window`, `tz`, `repo`, `harness`,
  `kind` and (admin) `user`; any other parameter is `unknown parameter`.
- A `repo` that does not exist and a `repo` the scope cannot see give the
  identical 400 `invalid repo`, so a repo id cannot be probed.
- `user` on the owner route is `user not allowed`. On the admin route an
  unknown UUID is `invalid user`. With `user=<uuid>` the statement is scoped to
  that user's runs, and `split=user` / `breakdown=user` are not offered.
- Unauthenticated callers get 401 and a non-admin caller of an admin route
  gets 403.

## Admission and timeouts

- Capacity is a quarter of the database pool (`max(1, MaxConns / 4)`; the
  default pool of 20 gives 5). One request per caller per section (`options`,
  `spend`, `reliability`, `capacity`, `quality` or `flow`) may be in flight, and the owner and admin variants share that
  slot. Nothing queues.
- A request that finds no slot answers 503 with `Retry-After: 1` before any
  analytics database work. Authentication runs earlier (bearer and cookie
  auth may read or update token metadata), so a busy request is not free of
  database access overall.
- A stored admin all-users `window=all` request takes no admission slot, except
  Capacity, which takes one for its live gauges (see
  [All-time view for all users](#all-time-view-for-all-users-snapshot)).
- An admitted request has an 8 second budget, enforced by a request deadline
  and `SET LOCAL statement_timeout = '8s'`. Hitting it also answers 503 with
  `Retry-After: 1`. Other database failures are a plain 500 with no detail.
- All analytics reads of one request, after authentication (user and repo
  checks, history start, the statement (Reliability: the cohort statement, then
  the latest-failure statement), and the timezone list on its first,
  cached load), run in a single `REPEATABLE READ` read-only transaction, so
  they agree with each other. JIT is off inside it. Authentication reads happen
  before it, and a warmed timezone cache comes from an earlier request, not
  from this snapshot.

## Calendar

Go computes every boundary and the SQL only tests half-open membership
(`start <= created_at < end`) against those instants. For Spend, buckets are by **run
creation time**, not by when cost was incurred. Quality measures have their
own time bases; see [Quality analytics](quality-analytics.md#response-shape).

- Buckets are contiguous: bucket D runs from the first instant whose local date
  is D (the first midnight at or after the previous bucket) to the first
  instant of D+1. They tile `[from, generated_at)` with no gaps.
- A local date skipped by a clock change has no instants, so that window has
  one bucket fewer and none is invented. When a clock rolls back across
  midnight, the instants after the rollback that read as the earlier date again
  fall in the later bucket, because a bucket is the interval between two first
  midnights.
- The last bucket ends at `generated_at` and is `partial`. For day buckets,
  right at a local midnight it is `[now, now)`: empty but still present, all
  zeros, with null ratios and their reasons. For `all`, whose buckets are
  Monday-anchored weeks, the final bucket is empty only when `now` is exactly
  at its own boundary (the start of a bucket), not at every midnight.
- `7d`, `30d` and `90d` are the last N local calendar dates including today
  (daily buckets, `bucket_width_days` 1). `previous_from` / `previous_to` are
  the immediately preceding N dates. `all` has no previous period.
- `all` starts at the Monday of the earliest matching run's week
  (`history_start`) and uses Monday-anchored week buckets of width 1, 2, 4, 8
  ... weeks: the smallest width that gives at most 104 buckets
  (`bucket_width_days` is 7 times that). A scope with no runs has no buckets, and for `all` it still reports
  `bucket_width_days` 7 (weekly grain).
- `rolling` has one point per bucket (same index): the seven local dates
  ending at the last date that bucket covers (today for the last bucket),
  whatever the bucket width. It uses real runs before `from` where they exist,
  and is clipped at `history_start`. A point is `partial` when it reaches
  before `history_start` or belongs to today's bucket.

## Cost fold and disclosure

- Cost uses the same fold as the existing usage totals (per-leg, session and
  lineage aware), summed per run and per model. Sums over models reconcile with
  the run's total.
- Each run has one status: `metered`, `subscription` (no estimate recorded),
  `unreported`, or `missing` (no usage rows at all). A run mixing metered and
  subscription legs is `unreported`. Recorded dollars are always kept, so
  partial cost still counts.
- Every block carries `disclosure`: distinct run counts for the four statuses
  plus `incomplete`, true when any run is not `metered` (subscription
  included). Treat dollars as a lower bound when it is true.
- `coverage` is metered runs over applicable non-chat runs. A run with missing
  usage stays in the denominator. Empty population: null with
  `no_applicable_runs`.
- Chat runs are untracked, not zero: they appear only in
  `untracked_chat_runs` (created in the current window) and in no cost, token,
  coverage, ratio or top-run figure.
- `split=usage_model` places a run in every model it used, so its group counts
  and disclosures are not additive (`non_additive: true`); a run with no usage
  is under `unknown`. Other splits count each run once.
- Primary model is the model with the most folded output tokens for the run,
  ties broken by model id order, `unknown` when there is no usage. It is not the
  run's configured model.

## Repo visibility

- On the **owner route** a repo outside the caller's connections is masked: its
  cost is kept under the key `inaccessible_repo` with null id, label and path.
  A run with no repo is `no_repo`.
- On the **admin routes** every repo in the result shows its id and path. With
  `user=<uuid>` that includes a repo the selected user's run references but
  that is on someone else's connection. The `repo` filter stays limited to the
  selected user's own connections, and the repo options to those of them with a
  run by that user, so an admin can see such a repo but not filter by it.
- Which of the two applies comes from the route that was mounted, never from a
  query parameter.

## Ratios

Every ratio returns `numerator_usd`, `denominator`, `value` and a `disclosure`
for the numerator's runs. A zero denominator gives `value: null` with a reason.

| Ratio | Numerator | Denominator |
|---|---|---|
| `cost_per_completed_run` | Recorded non-chat cost of runs created in the range, any kind that passes the filters. | Completed Delivery runs created in the range. In-flight runs count in none of the finished or completed denominators. |
| `cost_per_merged_pr` | Recorded cost of Delivery runs that carry a PR, created in the range (merged or not). | Distinct PRs in the filtered cohort that have a merged witness (see the rules below). |

Delivery kinds are issue, mr_rework, ci_fix, prompt, self_improve, task and
job. Supporting kinds are judge, cross_check, chat, eval_trial, eval_grade and
eval_holdout.

Null reasons are a closed set: `no_completed_delivery_runs`, `no_merged_prs`,
`no_applicable_runs`, `no_input_tokens`, `no_finished_runs`, `not_applicable`
and `insufficient_runs`. `insufficient_runs` appears only on Reliability: on a
rolling point or a breakdown row over fewer than five finished runs. The
top-level Reliability `reason` is a separate field: `supporting_kinds_only` (or
null), see [Reliability](#reliability).

Merged-PR rules:

- A PR is the pair (repo, PR number), and a repo belongs to one forge
  connection. Identity is connection-local, so instance totals can count one
  external PR twice when two owners connected it.
- A PR is merged when any run **in the response's scope** with that identity has
  state `merged`, even a run created outside the window. Owner routes and
  `user=<uuid>` use only that user's runs; admin all-users uses every run.
- The harness and kind filters choose which PRs are counted, not which runs may
  prove a merge, and the witness also ignores the repo and window filters. A
  same-owner `mr_rework` run or a run of another harness can therefore prove a
  PR merged without adding its cost to the filtered cohort.
- The merge state is the last one uzi saw. Board-free watchers stop at terminal
  states (see `api/internal/forgesvc/board_free_mr_watch.go`), so a PR merged
  or reopened after that is not seen.
- Each PR is attributed to one place, with all of its in-range Delivery cost.
  The headline and bucket panel (`[from, generated_at)`) use the bucket of the
  PR's earliest run in the window. The rolling series uses the local day of its
  earliest run in the fold range (`previous_from`, or `history_start` for
  `all`), so it can reach back before `from`.
- Two consequences: a rolling point depends on the window (a PR with runs 20
  and 3 days ago lands on day 3 under `7d` and day 20 under `30d`), and a point
  can include cost from runs created after its own range.
- This differs from the PR counts in `/api/usage`, which count a PR once for
  its earliest run's user and creation time, whether merged or not.

Other measures:

- `cache_read` is `read / (input + read + creation)` tokens over the window's
  non-chat runs. It is a recorded ratio, not proven savings. Null with
  `no_input_tokens` when the denominator is zero.
- `top_runs` are the ten most expensive current-window runs, most expensive
  first. Each carries its own usage status and the same repo masking as above,
  plus three nullable identity fields:
  - `issue_iid`: the run's issue number, falling back to the issue a task
    continued. For a linked external tracker it is the internal number: build
    links through the issue key and URL contract, not from this field.
  - `issue_title`: the title stored on the run when it was created (an issue
    title, or a job's title), untruncated and unsanitized: render it as plain
    text. A stored empty title is `""`.
  - `mr_iid`: the run's PR/MR number, else, for a `ci_fix` run, the PR it was
    created for.

  | Entry | `issue_iid` | `issue_title` | `mr_iid` |
  |---|---|---|---|
  | revealed repo | set when recorded | set | set when recorded |
  | `no_repo` (e.g. a job) | null | set | null |
  | `inaccessible_repo` | null | null | null |

  A null on a revealed repo means nothing is recorded (an unbound CI fix has
  no PR), not that it is withheld. Admin responses are never masked.
- Breakdown `elapsed_p50_seconds` and `elapsed_p90_seconds` cover finished runs
  and measure `finished_at` (else the last status time) minus creation, so they
  include time spent queued or waiting for approval. Other is computed from its
  own runs, not from the rows above it.
- Breakdown `finished` is completed + cancelled + plan_rejected + base_diverged
  + failed, the same classes as the usage outcomes; `failed` excludes the
  other four.

## PR outcomes (Spend and Quality)

Spend and [Quality](quality-analytics.md#pr-outcomes) responses carry an
optional `pr_outcomes` object: how many PRs merged and how many were closed in
each bucket, read from the recorded
[pull request merge and close history](pr-history.md). The merge-witness
figures above (`merged_prs`, `cost_per_merged_pr`, `pr_units` and Flow's
`delivery_funnel`) are unchanged: they answer "is it merged" from the last
state uzi saw, while `pr_outcomes` answers "when". The two can disagree, for
example on a PR that merged before tracking began. Flow has no `pr_outcomes`;
it reads the same history for its [run end to merge](#run-end-to-merge).

- **Population.** A PR is the pair (repo, MR number), the identity of the
  history. It is in scope when a delivery-kind run of the response's scope that
  passes the `repo`, `harness` and `kind` filters references it, keyed on the
  run's own `mr_iid` (a `ci_fix` run with only its target PR recorded does not
  count, as for the merge witness). On the owner route and admin
  `user=<uuid>` the scoped user must also own the repo's forge connection, so a
  PR on another owner's connection shows no timing even if the user's run
  references it; admin all-users takes any run. Owners see only observations
  recorded on connections they own; the reader scopes by the connection's
  current owner. PRs are deduplicated before any event is read, and the window
  filters events, not runs.
- **Event time** is the forge's own time when the history has one, otherwise
  the time uzi observed the event. Buckets follow the route's `tz` and width and
  align with the envelope's `buckets` by `index`.
- **`merged`** counts PRs whose **first** merge falls in the bucket. A PR is
  counted once, ever: a reopened and re-merged PR is one delivery.
- **`closed`** counts PRs with at least one close in the bucket, at most once
  per PR per bucket, so with daily buckets a PR closed on Monday and again on
  Wednesday counts once on each day, and a PR closed twice on one day counts once. A counted close
  takes the time source of the earliest close in that bucket.
- **Observation-only bootstraps** are not counted. A PR first seen already
  merged or closed with no forge time has only the time watching started, so it
  is counted in `bootstrap_without_time` (`merged`, `closed`) instead. A
  bootstrap that carries a forge time is a real event and counts.

| Field | Meaning |
|---|---|
| `history_start` | The first observation: the earliest stored head creation time over the PRs in scope (the start of the transaction that first observed the PR). Null when no in-scope PR has a head. |
| `closed_start` | The later of `history_start` and the retention horizon: the reported coverage boundary for closes, not a guarantee that every close since then is stored (see `retention_policy_history_unknown` below). Equal to `history_start` when retention is off; null when `history_start` is null. |
| `buckets[]` | One entry per envelope bucket: `index`, `merged` and `closed`. |
| `merged`, `closed` | `{value, reason, coverage}`. `value` is null exactly when `reason` is set. |
| `merged_time_sources`, `closed_time_sources` | `{provider, observation_fallback}`: the counted total split by where the event time came from. |
| `bootstrap_without_time` | `{merged, closed}`: excluded observation-only bootstraps. |
| `limitations[]` | A closed set of coverage-limit codes, see [Limitations](#pr-outcomes-limitations). |

**Two fields called `history_start`.** The envelope's `history_start` is the
Monday of the week of the earliest run in scope, and only positions the
calendar. `pr_outcomes.history_start` is the moment the PR history first saw a
PR in scope. They are unrelated and usually differ.

### Coverage

Each bucket carries a `coverage` for `merged` and one for `closed`. A count is
never shown as zero when nothing was recorded.

| `coverage` | When | `value` |
|---|---|---|
| `complete` | Every event of the bucket falls inside the known recording boundaries. | a number |
| `partial` | The bucket contains `history_start` or, for closes, the retention horizon. It can undercount. | a number |
| `pre_tracking` | The bucket is wholly before `history_start`. The value counts every counted event whose time falls in the bucket. Such an event can be a PR first seen already merged or closed, with a forge time inside the bucket, or a later change whose event time (the forge's time, or when no forge time is recorded, the time uzi observed it) is earlier than `history_start`. The value can undercount. | a number |
| `retention_trimmed` | Closes only: the bucket is wholly before the retention horizon, whose closes may have been deleted. | null, reason `retention_trimmed` |
| `not_recorded` | No PR in scope has a history head (`history_start` is null). | null, reason `not_recorded` |

- A bucket that starts exactly at `history_start` or at the horizon counts as
  containing it, so it is `partial`.
- For closes, precedence when several apply is `retention_trimmed`, then
  `pre_tracking`, then `partial`, then `complete`. A bucket wholly before both
  `history_start` and the horizon is `retention_trimmed`.
- Merges are never `retention_trimmed`: first merges are never deleted by
  retention.
- **Retention horizon.** When `UZI_HISTORY_RETENTION` is on, the horizon is now
  minus that age, taken from the request time (for a stored all-time document,
  its `generated_at`). With retention off there is no horizon.

### PR outcomes limitations

Every response with `pr_outcomes` carries these seven codes in this order. The
first six map to items under "Coverage limits" in
[pr-history.md](pr-history.md#coverage-limits), and
`retention_policy_history_unknown` maps to its
[Retention](pr-history.md#retention) section. A code says the figure can
undercount for that reason; it does not say it did.

| Code | Coverage limit (pr-history.md) |
|---|---|
| `reverted_transitions_unseen` | Same-state early return |
| `pre_tracking_terminal_states` | Terminal states stored before tracking |
| `connection_owner_observations_only` | Non-owner observations |
| `unwatched_prs_not_recorded` | Issue-lane watch rules and Board-free self-eviction |
| `close_edge_gap` | Close-edge gap |
| `skewed_observations_dropped` | Older, tied and clock-skewed observations |
| `retention_policy_history_unknown` | Retention (a separate section; see also below) |

An eighth code, `observation_time_fallback`, is added when any counted merge or
close took its time from the observation instead of the forge (the matching
`*_time_sources.observation_fallback` is above zero). The other limits in
pr-history.md (rolling deploy, down migration, cross-check child delete
deadlock) are not surfaced.

**`retention_policy_history_unknown`.** An earlier retention policy, possibly
shorter or since switched off, may already have deleted close events inside
today's horizon, and the database cannot tell. The code is on every response,
whether or not retention is configured now, so `complete` means complete within
the known boundaries.

The reported horizon is computed from the API clock. A sweep can remove closes with event times at or after that horizon if its database cutoff is later and its deletions are visible to the reader's snapshot. complete describes coverage against the reported boundaries.

### Stored documents

The admin all-users all-time documents (see
[All-time view for all users](#all-time-view-for-all-users-snapshot)) carry
`pr_outcomes` like the live responses, with the horizon taken from the
document's `generated_at`. A stored document built before the upgrade that added
the field has no `pr_outcomes` member until the next build publishes: absent
means "not yet computed", never zero. The same holds for Flow's
[`run_end_to_merge`](#run-end-to-merge). The Spend variants of one build share one
reader result, so the history is read once per build call.

## Reliability

`GET /api/analytics/reliability` (the caller's own runs) and
`GET /api/admin/analytics/reliability` (admin read group) answer how often
finished work fails, why, and where. It takes `window`, `tz`, `repo`,
`harness`, `kind` and `breakdown` (plus `user` on the admin route). It has no
`split`: sending one is a 400 `invalid split`. The response carries the same
calendar envelope as Spend (`scope`, `generated_at`, `window`, `timezone`,
`from`, `to`, `previous_from`, `previous_to`, `history_start`,
`bucket_width_days`, `buckets`, `rolling`, `selected_user`), so
[Calendar](#calendar) applies unchanged. The admin all-users scope never computes
`window=all` live. It is served from the [all-time snapshot](#all-time-view-for-all-users-snapshot)
(one stored document per `breakdown`, unfiltered, UTC), and is a 400 `window all not
available for all users` when `UZI_ANALYTICS_SNAPSHOT_INTERVAL` is `0`.

- **Cohort.** Runs are chosen by **creation time**, like Spend: a run belongs
  to the window its `created_at` falls in, whenever it finished. Only delivery
  kinds count; the supporting kinds (`cross_check`, `judge`, `chat`,
  `eval_trial`, `eval_grade`, `eval_holdout`) are in no delivery figure, see
  `supporting_failures`. A run that has not finished (in flight) is in no
  finished figure.
- **Not applicable.** When the `kind` filter selects only supporting kinds
  (`kind=supporting`, `kind=judge`, `kind=chat`, ...), no history, cohort or
  latest-failure statement runs (the user and repo checks still run, so an
  unknown `repo` is still a 400 `invalid repo`) and the response has `applicable: false` with `reason: "supporting_kinds_only"`. Every
  delivery count is zero and every delivery rate is null with reason
  `not_applicable`, which is not a zero failure rate. `supporting_failures` is
  still populated: the supporting-failures statement is the one that does run.
  With `kind=delivery` or any delivery kind, `applicable` is true and `reason`
  is null.
- **Outcome classes.** `completed`, `cancelled`, `plan_rejected`,
  `base_diverged` and `failed`; `finished` is their sum. `failed` excludes
  `plan_rejected` and `base_diverged`, the same classes as the usage outcomes.
  A failed run with no recorded origin is `unknown` in the causes.
- **`totals`.** `current` and `previous` (omitted when the window has no
  previous period, as for `all`) each hold `finished`, `outcomes`,
  `failure_rate` and `requeued_runs`. `failure_rate` is failed over finished,
  never suppressed for a small sample; it is null with `no_finished_runs` only
  when nothing finished.
- **`series`.** One cell per bucket (`series[i]` is `buckets[i]`) with
  `finished` and the outcome counts, plus its own `index` (`series[].index`).
- **`causes`.** The window's failed runs by failure origin: the top five origins
  by runs, then Other. `causes.failed` is the window's failed count and
  `causes.items` (each with `rank`, `is_other`, `origin`, `runs` and `share`; no
  `origin` on Other) sum to it. `share` is runs over `failed`.
- **`rolling_failure_rate`.** `overall` (a list of points) and `harnesses`
  (`[{harness, points}]`, one entry for `claude` and one for `codex`), with one
  point per rolling range (same index as `rolling`). A point
  keeps its real `finished` and `failed` counts; `value` is null with
  `insufficient_runs` below five finished runs. A point is `partial` as in
  [Calendar](#calendar) (see the envelope's `rolling`).
- **`breakdown`.** Ranked by finished runs: ranks 1 to 50, then Other.
  `dimension` echoes the choice, `primary_model` by default; `harness`, `repo`
  and `kind` are the others, and `user` only on an admin all-users response.
  Each run is counted once, in exactly one row (under `primary_model`, the run's
  [primary model](#cost-fold-and-disclosure)). The rows are `breakdown.rows`,
  each with `rank`, `is_other`, `key`, `label`, `id`, `n`, `outcomes`,
  `failure_rate` and `requeued_runs`. `n` is the row's finished runs
  and `failure_rate` is null with `insufficient_runs` below five. On the owner
  route a repo outside the caller's connections is masked as in
  [Repo visibility](#repo-visibility): its row has key `inaccessible_repo` and
  null `id` and `label`, as do the other rows without one. A group whose runs
  are all still in flight appears with `n` = 0.
- **`requeued_runs`.** Runs whose retained requeue count is above zero. It is a
  count of runs, not of timestamped requeue events, and it counts cohort runs
  whether or not they finished, so it can exceed `finished`.
- **`needs_landing`.** `needs_landing.runs` counts the window's failed runs that left
  recoverable work: a failure origin a human can land, plus an available owner
  recovery capture or a preserved patch. `needs_landing.caveat` is always
  `work_may_already_have_landed`: the work may have landed by other means, so it
  is a recoverable-work figure, not a guaranteed landing backlog.
- **`latest_failure`.** The scope's most recent failure over its **lifetime**,
  not bounded by the window, restricted by the scope and the `repo`, `harness`
  and `kind` filters (delivery kinds only). It ignores `breakdown`, which never
  narrows it. It holds `failed_at` (finish time, else the last status time),
  `origin`, `run_id`, `user_id` and `completed_since_last_failure`, the
  completed runs of the same scope strictly after `failed_at`. It is `null` when
  the scope has no failure. Because it is unwindowed it can be a run created
  after the cohort's boundary at `generated_at`.
- **`supporting_failures`.** Failures of the supporting kinds, which no delivery
  figure counts. It is `{kinds: [...]}` with one entry per supporting kind the
  request's `kind` filter selects, in the fixed order `cross_check`, `judge`,
  `chat`, `eval_trial`, `eval_grade`, `eval_holdout`. The default and
  `kind=supporting` select all six, a single supporting kind gives one entry, and
  `kind=delivery` or a delivery kind gives `kinds: []`. Each entry holds:
  - `kind`, `finished` and `failed`: the window's cohort by `created_at`, in the
    same `repo`, `harness` and user scope as the route. `finished` counts runs
    in a terminal status (`completed`, `failed`, `cancelled`). `failed` counts
    `failed` runs except those with origin `plan_rejected` or `base_diverged`,
    as for the delivery outcome classes, and only runs of that supporting kind.
    The window bounds these counts only. A bounded window uses the route's
    window bounds. `window=all` has no lower bound and is not limited by the
    calendar, whose `from` and `history_start` come from delivery runs and can
    be later than the supporting runs counted here.
  - `latest`: the kind's most recent failure over its **lifetime**, not bounded
    by the window, in the same scope and with the same rules as `latest_failure`
    (`failed_at` is the finish time, else the last status time; `origin` is
    `unknown` when none is recorded; newest first, then by run id, descending). It holds
    `failed_at`, `run_id`, `origin` and `user_id`, and is `null` when the scope
    has no failure of that kind.

  None of these numbers enters any delivery figure, and the delivery figures are
  unchanged. `breakdown` never narrows these counts or `latest`. The field is
  populated whether or not `applicable` is true: with `kind=cross_check` the
  response is `applicable: false` with
  `supporting_kinds_only`, only `cross_check` in `kinds`, every delivery count
  zero and every delivery rate null. `judge` and `chat` runs carry no repo, so
  with a `repo` filter both report `finished` 0, `failed` 0 and `latest: null`.
  The admin all-users `window=all` response comes from the
  [stored all-time snapshot](#all-time-view-for-all-users-snapshot), which
  carries the field when built. A stored document built by a version without
  this field omits `supporting_failures` until a build by a version with it
  publishes (during a rolling upgrade an older replica can still publish a
  document without the field);
  an absent field is not the same as `kinds: []`, which means no supporting
  kind was selected.
- **One snapshot.** The cohort, the latest-failure and the supporting-failures
  statements run in the same `REPEATABLE READ` transaction, so the whole
  response describes one database state. A not-applicable response runs only the
  supporting-failures statement after the user and repo checks, and a response
  with `kinds: []` (`kind=delivery` or a delivery kind) runs no
  supporting-failures statement. Admission is one request per caller for the
  `reliability` section, as described in [Admission and timeouts](#admission-and-timeouts). A
  stored admin all-users all-time request takes no slot (see
  [All-time view for all users](#all-time-view-for-all-users-snapshot)).

### Supporting failures performance

The figures below come from one seeded test database (160,738 runs, 20,466 of
them `cross_check` runs, 200 users) on PostgreSQL 18.7 with autovacuum off. The
planner statistics were built from every row of the measured tables and proven
identical on every database compared. They describe that seed only and make no
claim about production plans or latency.

- **Plans.** Measured against the commit before supporting failures were added,
  every compared Reliability statement the two versions share (the cohort and
  latest-failure statements) chose the same plan shape. Two separate restores of
  this version also chose the same plan for every compared statement, the
  supporting-failures statements included. The request's authorization and
  history-start reads were planned only to check statistics coverage, and their
  plan shapes were not compared.
- **Cost per request.** On the shipped indexes, the supporting-failures step
  took a median of about 2 ms to 64 ms per Reliability request, depending on
  scope and window. Between two runs of the same version, request medians varied
  by up to about 7%, and statement medians above 1 ms by up to about 20%.
  Sub-millisecond statements varied more in relative terms.
- **Routes and precomputation.** These were measured on one of the compared
  databases after its main measurement, without a fresh statistics check.
  - Every sampled route workload stayed within the 8-second request deadline
    (20 samples each). The slowest sampled request took 1.44 s, on an all-time
    owner view. `kind=supporting` requests had medians of 19 ms to 45 ms.
  - A full pass over every precomputed section, with usage data not folded,
    took 5 min 48 s, within its 10-minute bound.

`latest` is not bounded by the window, so its cost grows with the scope's whole
history of supporting failures.

## Options

`/options` returns the repos in the scope that have at least one run (any
time, any kind), the users an admin can select (admin only), and the allowed windows, kinds, harnesses, splits and breakdowns.
On the owner route `users` is null with reason `not_applicable`.

- Each list is capped at 200 and ordered by path (repos) or email (users);
  `truncated` is true when more exist. The repo filter accepts any repo the
  scope can see, including one cut off the list and one with no runs.
- It reads run existence only (no usage, no history start), and `window` does
  not narrow the repo list.
- Admin `user=<uuid>` narrows the repo list to that user's connections and
  that user's runs, and echoes `selected_user`. The Spend and Reliability responses carry the same `selected_user`
  (`all` or the user id; the caller's id on the owner route).

## Capacity

`GET /api/analytics/capacity` (owner) and `GET /api/admin/analytics/capacity`
(admin) answer how busy ordinary work was, how many worker slots were sampled
online and how full they were, and what the providers' meters read now. It takes `window`, `tz`, `repo`, `harness`, `kind` and, on the admin route,
`user`, with the same validation and errors as Spend. It takes no `split` or
`breakdown`. Authorization, the owner and admin scopes, admission (its own
`capacity` slot) and the 8 second budget are as above. `window=all` on the
admin all-users scope is served from the [all-time snapshot](#all-time-view-for-all-users-snapshot)
with live provider gauges (see [Provider gauges](#provider-gauges)), and is a 400
`window all not available for all users` when `UZI_ANALYTICS_SNAPSHOT_INTERVAL`
is `0`. The 8 second budget covers the database snapshot only: the Codex vault
observation runs after it (see [Provider gauges](#provider-gauges)). The
response carries the same calendar envelope as Spend: `previous_from` and
`previous_to` are present for `7d`, `30d` and `90d` and absent for `window=all`,
and `rolling` is always present. Capacity itself reports no previous-period
figures and no rolling series. The response is sent with
`Cache-Control: private, no-store`.

### Occupancy

`occupancy` (`time_basis` `interval_overlap`, `unit` `average_concurrent_runs`)
is the time-weighted average number of concurrent ordinary runs. Each run
contributes one interval from `first_started_at` to its retained end
(`COALESCE(finished_at, status_since)`), or to `generated_at` while it is not
finished. It is an elapsed envelope: it includes time spent waiting and cannot
recover claim or resume history, so it is not exact execution time or worker
occupancy. Occupancy itself has no slot denominator, percentage or clamp, and no
historical worker count is read; the sampled slots, ordinary occupancy and slot
use come from the recorded worker samples, see [Sampled slots](#sampled-slots).

- Intervals are clipped to the range and integrated by one sort over their
  endpoints and the bucket edges. Runs that began before the window contribute
  only their overlap, and runs starting or ending at the same instant do not
  change the integral.
- Ordinary work only: chat runs and runs on a durable cross-check lane are
  excluded. A `kind=cross_check` run that is not on a lane is included.
  Retained lane assignment can be reset or absent, so the lane test is
  historical evidence, not a reconstruction.
- `window` and every bucket carry `run_seconds`, `duration_seconds`,
  `average_concurrent_runs` and `reason`. Each bucket is divided by its own
  actual duration (a 23 or 25 hour DST day, or the partial bucket for today),
  not by a fixed day. A zero-duration bucket (for day windows, the final
  `[now, now)` bucket when `generated_at` is exactly a local midnight; for
  `window=all`, see [Calendar](#calendar)) has `average_concurrent_runs` null with reason
  `zero_duration_bucket`; a zero-duration range has null with
  `zero_duration_range`.
- `population` counts the candidate runs: `candidates` is `with_interval` +
  `without_start` + `invalid_interval`. A terminal run is a candidate when its
  end is after the range start and it was created before `generated_at`; a
  nonterminal run when it was created before `generated_at`.

  | Field | Meaning |
  |---|---|
  | `with_interval` | Runs with a valid interval, which feed the integral. |
  | `without_start` | Runs with no `first_started_at`, excluded. |
  | `invalid_interval` | Runs whose end is before their start, or whose first start is at or after the request's captured clock (`generated_at`); excluded. |
  | `end_from_status_since` | Terminal runs with no `finished_at`, whose end falls back to `status_since`. |
  | `ongoing` | Every nonterminal candidate, including queued runs with no start (those are also `without_start` and add nothing to occupancy). A started one ends at `generated_at`. |
  | `cross_check_kind_included` | `cross_check` runs not on a lane that are included. |

- `limitations` is a fixed, ordered list of `{code, runs}`. Method codes have
  `runs` null: `elapsed_envelope_includes_waits`,
  `claim_and_resume_history_not_recovered`, `lane_assignment_history_limited`.
  Counted codes give the number of candidate runs they apply to:
  `missing_start_excluded`, `invalid_interval_excluded`,
  `end_from_status_since`, `ongoing_end_is_generated_at`,
  `cross_check_kind_not_on_lane_included`.

### Usage wait

`usage_wait` (`time_basis` `created_at`, `cohort` `creation`, `basis`
`limit_wait_count`) is the share of applicable runs created in the range whose
retained `limit_wait_count` is above zero. `current` is the whole range and
`buckets` are by creation time, each `{count, n, share, reason}`. It counts a
counter, not episodes: a run that waited twice counts once, whether or not it is
still parked, and no wait is placed in time. An empty cohort gives `share` null
with `no_applicable_runs`. Applicable runs are the same ordinary-work population
as occupancy, with no end-time condition.

### Sampled slots

`slots` (`time_basis` `sampled_5m`) reports, per bucket, how many worker slots
were sampled online and how full they were. It reads the five-minute
`worker_capacity_samples` that [Worker capacity samples](worker-capacity-samples.md)
describes, not run intervals, so it is a separate measure from
[Occupancy](#occupancy) and the two are never mixed. `slots.buckets[i]` is the
measure of envelope bucket `i` (`index`, 0-based), one entry per envelope bucket,
in order.

**Grid.** Samples sit on a five-minute grid. A grid point `g` belongs to a
bucket when `start <= g < min(end, now)`, with `now` the request's captured
clock, so a DST day and today's partial bucket get their true counts. Only
points before `now` are read: a sample at or after `now` is never counted.
`bucket_slots` is the number of grid points in the bucket, `sampled_slots` the
number with a sample of any freshness in scope, and coverage is
`sampled_slots / bucket_slots`. Coverage counts offline and stale samples, so
"the worker was offline" is not read as "uzi did not look".

**Sample classes.**

- A **capacity sample** is an online sample with a known cap
  (`max_concurrent_runs`), whatever its attribution.
- A **use sample** is a capacity sample with `owner` attribution, so its run
  counts are known.
- Stale and offline samples add 0 and are counted in `stale_or_offline`.
- An online sample with no recorded cap is in neither class.
- `samples` = use samples + `excluded.unattributed` + `excluded.unknown_cap` +
  `stale_or_offline`. `excluded.unattributed` (an online sample with a known cap
  and `unavailable` attribution) and `excluded.unknown_cap` count online
  samples only.

**Point classes.** A grid point is judged as a whole:

- A **capacity point** has no online unknown-cap sample.
- A **use point** is a capacity point that also has no online unattributed
  sample.
- A point with only stale or offline samples is both, with 0.
- `excluded.capacity_unknown_slots` counts the sampled points that are not
  capacity points and `excluded.occupancy_unknown_slots` those that are not use
  points.

**Measures.** Means are rounded to six decimals.

| Field | Meaning |
|---|---|
| `online_slots` | The mean, over the bucket's capacity points, of the summed cap of that point's capacity samples. |
| `ordinary_occupancy`, `cross_check_lane_active`, `chat_active` | The means, over the bucket's use points, of the summed ordinary, cross-check-lane and chat active counts. They are separate measures, never added together. |
| `slot_use_pct` | 100 x the summed `ordinary_active` over the summed cap of the use samples of the use points. It is never clamped: a value above 100 means the samples reported more ordinary runs than slots. |

The counters (`bucket_slots`, `sampled_slots`, `samples`, `stale_or_offline`
and `excluded`) are always the observed values, whatever the reasons below say.
A worker that was never sampled at a point is a gap: it adds nothing and is
never invented as a zero.

**Reasons.** A null value always carries a reason. They apply in this order,
and the first match wins:

1. `zero_duration_bucket`: `min(end, now)` is not after the bucket start.
2. `outside_retention`: history retention is on (`UZI_HISTORY_RETENTION`, see
   [History retention](configuration.md#history-retention-issue-4695)) and the
   bucket ends at or before now minus that age (wholly older). Its values are
   null even if samples linger in the table.
3. `before_first_sample` or `no_samples`, for a bucket with no sampled point:
   `before_first_sample` when the bucket ends at or before `history_start`,
   otherwise `no_samples`.
4. Otherwise per value:
   - `online_slots` is null with `no_capacity_samples` when the bucket has no
     capacity point.
   - The three occupancy means share one `occupancy_reason`, `no_use_samples`,
     when the bucket has no use point. `slot_use_pct` carries the same reason
     then.
   - `slot_use_pct` is null with `zero_denominator` when the use samples' summed
     cap is 0 (for example when every sample was offline). A bucket with only
     stale or offline samples is sampled, with `online_slots` 0 and occupancy 0.

Reasons 1 to 3 set `online_slots_reason`, `occupancy_reason` and
`slot_use_pct_reason` to the same value.

**Scope.**

- Owner route: the caller's workers. Admin `user=<uuid>`: that user's workers.
  Admin all-users: every worker.
- Ephemeral and isolated-lane workers are included. Their samples in the
  buckets are counted in `ephemeral_samples` and `isolated_lane_samples`.
- A worker sample belongs to a worker, not to a repo, harness or run kind, so
  those selectors do not partition it.
  `effective_scope.unattributed_selectors` lists the ones the request carried
  (`repo`, `harness`, `kind`, in that order) with reason
  `worker_samples_not_attributable`; otherwise the list is empty and the reason
  null. `effective_scope.user` is `all` or the user id.

**Calendar.** The calendar and the envelope's `history_start` are unchanged and
still derived from the scope's runs. Samples are bucketed only on that calendar.

- `slots.history_start` is the earliest sample in scope that is visible at
  `now`, as an RFC 3339 UTC instant, or null when there is none. It does not say
  why nothing earlier exists: the worker may not have been tracked yet, or
  retention removed it.
- For `window=all`, samples before the calendar start are not bucketed, and
  neither are all samples of a scope with samples but no runs (which has no
  buckets). They are counted in `outside_calendar_samples`, and
  `outside_calendar` is true when that count is above 0.
- Fixed windows (`7d`, `30d`, `90d`) always report 0 and false.

**Today's coverage.** The current five-minute point is usually not yet sampled
when the request runs, so today's coverage can read slightly below 100%.

**Stored all-time snapshot.** The admin all-users `window=all` Capacity document
is stored (see [All-time view for all users](#all-time-view-for-all-users-snapshot)).
New builds carry `slots`, which makes the stored document larger (measured
below). A document built before the upgrade has no `slots` member: absent means
"not yet computed". It also still lists `slot_count` and `utilization` in
`not_tracked` until the next build.

**Query planning.** The slots read runs under `plan_cache_mode =
force_custom_plan` for that one statement; the snapshot's other statements keep
their default.

### Not tracked, filters

- `not_tracked` lists measures this endpoint does not report, each with a null
  `value` and reason `not_tracked`: `historical_provider_headroom` and
  `parked_duration`. `slot_count` and `utilization` left the list when
  [Sampled slots](#sampled-slots) arrived; a stored all-time document built
  before that still lists them until the next build.
- `filters` echoes `repo` (null when absent), `harness` (null when absent) and
  `kinds`, the run kinds measured. `kinds` never lists `chat`. With `kind=chat`
  the run measures (occupancy and usage wait) are empty and
  `excluded_kind_selected` is `chat` (else null); `slots` is not partitioned by
  kind (see [Sampled slots](#sampled-slots)).
- `selected_user` is `all` or the user id, as in Spend.

### Provider gauges

`gauges.anthropic` and `gauges.codex` are the latest stored reading per
enabled identity, whatever the window (`time_basis` `current_observation`).
They are not part of the history. No provider is called, no credential is
refreshed, percentages are never summed, and the response has no secret values,
raw provider identifiers or poll-error text.

- Each gauge has `status` (`available`, `unavailable`, `not_selected`),
  `reason`, `effective_scope` and `identities`. `harness` selects the provider:
  `claude` shows only Anthropic and `codex` only Codex; the other is
  `not_selected` with reason `not_selected` and no identities.
- A shared quota cannot be split by repo or kind. When `repo` or `kind` is
  given, `effective_scope.unattributed_selectors` lists them (`repo` then
  `kind`) with reason `shared_quota_not_attributable`; the identities are
  unchanged. `effective_scope` also names the `user` (always equal to the response's
  `selected_user`) and `provider`.
- At most 200 identities per provider, in stable order. `truncated` is true when
  more exist, and `set_state` is `empty` (a proven empty set), `complete` or
  `truncated`; it is null unless the gauge is `available`. A Codex login with
  several enabled aliases is one identity (one reading). On an admin all-users
  response identities carry `user_id` and `email`; otherwise those are null.
- A missing or obsolete reading keeps the existing rate-limit statuses (for
  example `unavailable` for an Anthropic token with no current reading, `pending`
  or `stale` for Codex). Statuses are judged at the request's captured clock.
- A gauge read that fails with an ordinary database error marks that gauge
  `unavailable` with reason `gauge_unavailable`; occupancy, usage wait and the
  other gauge are kept. A gauge statement timeout or the snapshot deadline fails
  the whole request with 503 and `Retry-After: 1`, like any other analytics
  timeout.
- Codex vault state (`vault_state_basis` `live_observation`) is read live after
  the snapshot, outside its 8 second budget. The owner route reads the caller's
  own state with the same unbounded `RequiresUnlock` read as
  `GET /api/me/codex-rate-limits` and fails closed: a locked or unreadable vault
  reports `vault_locked` per identity (`polling_disabled` instead when Codex
  polling is turned off). The admin routes read each distinct owner without
  waiting for any user's vault lifecycle, under a 2 second budget that is
  checked between and after the lookups (reads run under the budget's context;
  a step that does not honour cancellation can still finish after it). If a state is contended, fails to read or
  the budget runs out, the Codex gauge is `unavailable` with reason `vault_status_unavailable`
  and occupancy is kept. This reason appears on the admin routes only.
- **On the all-time snapshot** the gauges are not stored. Serving a stored
  Capacity document runs this same live gauge path: the stored gauge rows are
  read in a fresh analytics snapshot under the 8 second budget, then the Codex
  vault observation runs under the 2 second admin budget through `TryStatus`,
  and the request takes an analytics admission slot (when busy: 503 `analytics
  busy, retry shortly` with `Retry-After: 1`). Statuses are judged at the
  request's clock, so staleness is current, and errors are the live route's: an
  ordinary gauge error marks that gauge unavailable, a timeout is a 503 with
  `Retry-After: 1`, any other fatal error is a 500. Every other Capacity field,
  `gauges` aside, is the stored document byte-for-byte as built.

### Capacity slots performance

Measured for [Sampled slots](#sampled-slots) on a PostgreSQL 18.7 container with
a 120,000-run seed plus 14,011,200 worker samples (500 workers x 90 days, and
one owner with 10 workers x one year, since `window=all` reads every retained
sample). The database had `shared_buffers` 128MB and
`max_parallel_workers_per_gather` 2, with a warm cache and 20 timed requests per
case. The requests went through the mounted router, so they exclude the network.
The bound was a p95 of at most 4 s per live case.

| Request | p95 |
|---|---|
| Owner `7d` | 0.17 s |
| Owner `30d` | 0.60 s |
| Owner `90d` | 0.59 s |
| Owner `window=all` | 1.09 s |
| Admin all-users `7d` | 0.39 s |
| Admin all-users `30d` | 1.58 s |
| Admin all-users `90d` | 2.73 s |

- **Stored all-time pass.** One full scheduled pass took 2m54s and 2m58s with
  usage data folded (the production steady state), against 2m52s and 2m52s
  without the slots read, inside the 5 minute bound. The Capacity section build
  took 3.9 s against 1.2 s, about 2.7 s more. On the same seed with the usage
  data not folded the pass took 4m59s, of which Spend took 4m40s: 0.6 s under
  the bound.
- **Stored document size.** The stored Capacity document grew from 30,193 to
  64,182 bytes on the seed. No table, row or column was added.
- **Least headroom.** Admin all-users `90d` is the closest to the bound. Without
  parallel workers the slots statement alone took about 7.2 s, close to the
  route's 8 second budget, excluding the rest of the Capacity work, and four
  concurrent admin `90d` requests reached 3.98 s. Production parallelism was not
  measured.

The harness is opt-in (build tag `analyticsevidence`) and the write-up is in
[PRD #4893](../prds/done/4893-capacity-worker-slots-read.md).

## Flow

`GET /api/analytics/flow` (owner) and `GET /api/admin/analytics/flow` (admin
read group) answer where work is waiting now, how much finished over time and
where delay shows up in a creation cohort. Routes, authorization, parameters,
errors, admission, the all-time snapshot and the [Calendar](#calendar) are the same as
for Spend, with the differences below. Flow has no `split` or `breakdown`, no
previous-period figures and no cost figures (the shared envelope still carries
`previous_from` and `previous_to` for bounded windows). The response is the shared envelope, then:

- `selected_user`: `all` for an admin all-users response, else the user id.
- `filters`: the echoed `repo` and `harness` (null when not given) and the
  effective `kinds` list.
- one object per block below.

Every block except `run_end_to_merge` names its `time_basis` (`now`,
`created_at` or `finished_at`) and a `population` label; `run_end_to_merge`
carries neither (see [Run end to merge](#run-end-to-merge)). **Blocks are independent populations: do not add them to
each other or compare their counts as if they covered the same runs.** Bucket
series (`index` is the zero-based position in the response's `buckets`) always
contain every bucket, empty ones included. Durations are seconds. Lists are
never null.

### Blocks

| Block | `time_basis` | Population |
|---|---|---|
| `waiting_now` | `now` | Runs in the scope that are currently in a waiting status. The window is ignored; the repo, harness and kind filters still apply. |
| `activity.created` | `created_at` | Runs created in `[from, generated_at)`. Chat is included when the kind selector includes it. |
| `activity.finished` | `finished_at` | Runs that are terminal now and whose end time falls in `[from, generated_at)`, whatever their creation date. Chat is excluded. |
| `first_start_delay` | `created_at` | The creation cohort (all selected kinds). |
| `plan_response` | `created_at` | Gate presentation and approval pairs of runs in the creation cohort. |
| `delivery_funnel` | `created_at` | `issue` and `self_improve` runs in the creation cohort. |
| `approval` | `created_at` | The plan cohort inside the funnel cohort: runs with a gate revision above 0, `auto_approve` set, or any `approve_plan` receipt. |
| `issue_elapsed` | `created_at` | `issue` runs in the creation cohort. |

- **`waiting_now`** lists all eight states in a fixed order, zero rows
  included: `queued`, `awaiting_approval`, `awaiting_input`,
  `awaiting_followup`, `paused`, `limit_wait`, `pool_wait`, `recovery_wait`.
  Each has `count`, `oldest_status_since` and `oldest_age_seconds` (null when
  the count is 0; the age is measured to `generated_at` and never negative),
  and `total` sums them. An old run still awaiting approval counts here, not in
  the window. On the [all-time snapshot](#all-time-view-for-all-users-snapshot)
  the block is frozen with the rest of the stored document: counts and oldest
  ages reflect `generated_at`, and no live query runs.
- **`activity.created`** has `total` and a count per bucket. **`activity.finished`**
  has `total` and a per-bucket count by outcome class (`completed`, `cancelled`,
  `plan_rejected`, `base_diverged`, `failed`, and their `total`), the same
  classes as the usage outcomes. The end time is `finished_at`, else the last
  status time, so a run created before the window and finished inside it counts
  in the bucket of its end. `excluded_kinds` is `["chat"]`: chat has no outcome
  class and is never counted as finished.
- **`first_start_delay`** is **approximate** (`approximate: true`,
  `limitations: ["first_started_at_legacy_backfill"]`). It is
  `first_started_at - created_at` for runs where that is not negative, so holds
  before first execution are included. Migration 00280 backfilled
  `first_started_at` from a `started_at` that may belong to a later leg, so
  older runs can read longer than the true first start. `observed` counts valid
  pairs, `not_started` counts runs with no `first_started_at`, and `invalid`
  counts negative differences. `p50_seconds` and `p90_seconds` are null with
  `no_observations` when `observed` is 0.
- **`plan_response`** is **approximate** (`approximate: true`). It is the time
  from a gate presentation's `created_at` to the `created_at` of the single
  applied human approval for the same run and revision. Read it as the
  response to the observed gate evidence, not as a measure of when the human
  saw the plan:
  - A presentation row is stamped when the gate was recorded. A gate that had
    no id when it was published and was adopted later is stamped at adoption,
    so its measured response is shorter than the human's real wait.
  - `applied_at` is used only to prove that the approval was applied, never as
    the end of the interval, because the receipts of legacy workers may stamp
    `applied_at` when the input is drained rather than when it was approved.
  - There is no fallback to `run_messages`. A message carries no revision, so
    it cannot prove which gate it answered; without a retained presentation row
    the pair is unknown (`no_presentation`).

  `n` counts timed pairs. `not_approved` counts presentations with no applied
  approval; it is neither timed nor unknown. `unknown` has a total and these
  reasons: `ambiguous`, `no_presentation`, `invalid_chronology` (a receipt
  applied before it was created, or a presentation created after the input),
  `excluded_disposition` (only superseded, declined or advisory receipts),
  `reconciliation_only` (the single eligible receipt has disposition
  `applied`) and `legacy_unbound` (a run with any no-binding or `unbound`
  `approve_plan` receipt, counted once per run; see
  [Approval evidence](#approval-evidence)). Percentiles are null with
  `no_observations` when `n` is 0.

  Plan response covers every kind the selector includes, chat too: when `chat`
  is selected its runs are probed for gate evidence like any other run. The
  delivery funnel and the approval classification stay restricted to `issue`
  and `self_improve`.
- **`delivery_funnel`** has `applicable`; when the kind selector excludes both
  `issue` and `self_improve` it is false with reason `not_applicable` and every
  count is zero. Otherwise:
  - `stages` count runs: `created`, `plan_settled` (settled by a human or by
    auto-approval), `completed`, `pr_present` (a PR and a repo) and `merged`
    (the PR has a merged witness).
  - `planning` branches are exclusive and sum to `stages.created`. A run takes
    the first branch that applies, in this order: `rejected` (outcome
    `plan_rejected`), `settled_human` (exactly one eligible receipt for its
    current gate revision), `settled_auto` (`auto_approve` set, gate revision
    0, a plan that was not seeded), `skipped` (a seeded plan at gate revision
    0), `in_progress` (not terminal), `failed`, `cancelled`, `unknown`.
    `settled_auto` needs revision 0 because the human gate clears
    `auto_approve`. `unknown` means the evidence cannot show how planning
    ended, for example a completed run with no proof of approval and no seeded
    plan; it is never reported as skipped.
  - `outcomes` are exclusive and sum to `stages.created`: `completed`,
    `failed`, `cancelled`, `plan_rejected`, `base_diverged` and `in_progress`
    (no outcome yet).
  - `disclosure` counts runs with incomplete approval evidence.
    `historical_approval_only` counts runs with no eligible receipt for the
    current revision and at least one older revision with exactly one eligible
    receipt; it is a disclosure counter, independent of the `approval` ranking.
    `ambiguous_current` counts runs with more than one eligible receipt for the
    current revision. A run with no eligible current receipt whose only older
    evidence is ambiguous is counted in neither. `legacy_evidence` counts an `issue` or `self_improve` run with
    any no-binding or `unbound` `approve_plan` receipt, even when the run also
    has timed pairs or current human proof. These counts are not additive with
    each other, with `approval.unknown` or with plan response `unknown`: a run
    can appear in several.
  - `pr_units` counts **distinct PRs**, not runs. A PR is the pair (repo, PR
    number), as in the [merged-PR rules](#ratios); each one is attributed to
    the earliest run of the creation cohort that references it (by
    `created_at`, then id) and bucketed by that run's creation bucket, so a PR
    with several runs is counted once. It has `present`, `merged` and the same
    two counts per bucket. The merge witness is scoped to the response and
    ignores the window, harness, kind and repo filters, exactly as for
    `cost_per_merged_pr`: a merged run of the same user (owner and admin
    `user=<uuid>`) or of any user (admin all-users) proves the merge, and a
    run of another user never does on its own.
- **`approval`** classifies how the plan cohort's plans were approved, and
  `total = human + auto_approve_configured + unknown.total`. `human` is proven
  by an eligible applied receipt (below). `auto_approve_configured` has no
  human proof but the run has `auto_approve` set; it is configuration, not an
  observed event, and carries no timestamp. Human proof wins over
  configuration. `unknown` is split by the first reason that applies, in this
  order: `ambiguous` (more than one eligible current-revision receipt, or
  older-revision ambiguity with no uniquely approved older revision),
  `legacy_unbound`, `historical_approval_only` (at least one older revision
  with exactly one eligible receipt), `no_evidence`. See
  [Approval evidence](#approval-evidence) for the ranking.
  `applicable` follows the funnel.
- **`issue_elapsed`** is `COALESCE(finished_at, status_since) - first_started_at`
  for terminal `issue` runs in the creation cohort, so it includes held time.
  `applicable` is false (reason `not_applicable`, all counts zero) when the
  kind selector excludes `issue`.
  - `n` counts valid pairs. `unfinished` counts runs that are not terminal
    yet, and `incomplete` is true when any exist, even for an old bucket.
    `invalid` counts terminal runs with no valid pair (no `first_started_at`
    or a negative difference); it is kept apart from `unfinished`.
  - `histogram` has nine bins over valid pairs. Bin `i` is
    `[lower_seconds, upper_seconds)` and the last has a null upper. The lower
    edges are 0, 900, 1800, 3600, 7200, 14400, 28800, 86400 and 259200 seconds
    (15 minutes, 30 minutes, 1, 2, 4 and 8 hours, 1 day and 3 days).
  - `buckets` give `n`, `unfinished`, `invalid`, `incomplete` and percentiles
    per creation bucket, each computed from that bucket's own runs (also after
    all-time coarsening). Percentiles are suppressed below 5 valid
    observations: both are null with `insufficient_observations` while `n` is
    kept, and null with `no_observations` when `n` is 0. `partial` is the
    calendar's marker for the bucket that ends at `generated_at`; it is
    independent of `incomplete`. The overall percentiles are null with
    `no_observations` only when `n` is 0 and are not suppressed.

### Approval evidence

Plan response, the funnel and the approval classification share these rules:

- **Eligible receipt.** An `approve_plan` input is eligible only when it is
  bound to a gate revision above 0, was applied (`applied_at` is set), its
  disposition is empty or `applied`, and it was created no later than it was
  applied. A superseded, declined or advisory receipt is not eligible, and an
  input that was only acknowledged is not applied.
- **Ambiguity.** More than one eligible receipt for the same run and revision
  is ambiguous evidence for that revision: it proves nothing about it.
  Receipts that are not eligible never make a revision ambiguous. Reporting
  differs by surface: `plan_response` reports the pair as `ambiguous`.
  `approval` follows the [ranking](#approval-evidence) below: current-revision
  ambiguity, or older-revision ambiguity when no older revision has a unique
  receipt, meets the condition for the `ambiguous` reason, but the run takes
  the first reason in the ranking that applies, so current human proof and
  `auto_approve_configured` still rank ahead. The funnel's
  [`ambiguous_current`](#flow) disclosure counts only current-revision
  ambiguity.
- **Current revision.** Human proof for a run is exactly one eligible receipt
  for the run's current gate revision. This is evidence only: an older
  revision with exactly one eligible receipt is historical approval evidence,
  an older revision with more than one proves nothing, and the run's label is
  decided by the ranking below. Revisions are never matched across runs.
- **Legacy and unbound.** A receipt written before gate binding (no binding) or
  recorded as `unbound` never proves an approval. A run with such an
  `approve_plan` receipt is counted once in plan response
  `unknown.legacy_unbound`, which covers every selected kind (the gate-evidence
  cohort, chat included when selected). It is also counted once in the funnel
  `disclosure.legacy_evidence`, which covers only `issue` and `self_improve`
  runs (the funnel cohort). Both apply even when the run also has timed pairs
  or current human proof. An unbound receipt never approves a pair. A pair with
  no bound, applied receipt at all is `not_approved`; one whose bound, applied
  receipts all fail eligibility is `invalid_chronology` or
  `excluded_disposition`.
- **Approval classification ranks separately.** `approval` places a run by the
  first reason that applies: human (exactly one eligible current-revision
  receipt), `auto_approve_configured`, `ambiguous` (more than one eligible
  current receipt, or older-revision ambiguity with no uniquely approved older
  revision), `legacy_unbound`, `historical_approval_only` (at least one older
  revision with exactly one eligible receipt), then `no_evidence`. Current
  human proof and auto-approve configuration rank ahead of any older
  ambiguity, so a run with current human proof is `human` there while still
  counted in the disclosure and plan response legacy counts.
- **Disclosure counts are not additive.** `unknown.legacy_unbound`,
  `disclosure.legacy_evidence` and `approval.unknown.legacy_unbound` have
  different populations and precedence, and must not be summed or compared as
  one total.

### Run end to merge

Flow carries an optional `run_end_to_merge` object: how long after the latest
delivery run (same scope and filters) that ended at or before a PR's first merge
that merge happened. It is not one of the creation-cohort
blocks above, has no `time_basis`, and is not added to them. It reads the
recorded [merge and close history](pr-history.md) with the same scope, filters
and coverage limits as [PR outcomes](#pr-outcomes-spend-and-quality) (see
[Coverage](#coverage) and [PR outcomes limitations](#pr-outcomes-limitations)),
which this section does not repeat.

- **Population.** The first merges that `pr_outcomes.merged` counts in the
  window: first merges of the PRs in scope, dated by the forge's time when
  known and otherwise by the time uzi observed it. Observation-only bootstraps
  are excluded, as there.
- **Run end.** For each merge, the latest `finished_at` among the scope's
  delivery-kind runs on that PR (same repo, harness and kind filters) that
  finished at or before the merge time. On the owner route and admin
  `user=<uuid>` only the scoped user's own runs count, on PRs whose repo
  connection that user owns; admin all-users counts any run. The gap is the
  merge time minus that run end, in seconds.
- **Fields.** `p50_seconds` and `p90_seconds` are continuous percentiles
  (`percentile_cont`, linear interpolation) of the gaps, each `{value,
  reason}`. `measured` counts merges that have a run end. `no_run_end` counts
  merges with none: no eligible run finished at or before the merge. It is a
  count of unmeasured merges, not a zero-second gap. `time_sources` is
  `{provider, observation_fallback}`, splitting the measured merges by where
  the merge's time came from.
- **No data.** When `measured` is 0, both percentiles are null with reason
  `no_merge_history`; `no_run_end` still counts the merges that were found.
  With a `kind` selector that excludes the delivery kinds (for example
  `kind=judge`) no run can be paired, so `run_end_to_merge` reports `measured`
  0, `no_run_end` 0 and reason `no_merge_history`, unlike the other Flow blocks'
  `not_applicable`.
- **Example.** Merges with gaps of 100, 200 and 1000 seconds give `p50_seconds`
  200, `p90_seconds` 840 and `measured` 3. A fourth merge with no eligible run
  adds 1 to `no_run_end` and leaves the percentiles unchanged.
- **Stored documents.** The field is absent, not zero, from an admin all-users
  all-time document built before the upgrade, until the next build publishes
  (see [Stored documents](#stored-documents)). Quality's
  [`rework.run_end_to_merge_seconds`](quality-analytics.md#rework) is this
  object's p50 over the same population and filters.

### Null reasons

Flow's percentile and applicability reasons are a closed set:
`no_observations` (the population has no valid observation),
`insufficient_observations` (a creation bucket has fewer than 5, so its
percentiles are suppressed and its `n` is kept), `not_applicable` (the kind
selector excludes the population) and `no_merge_history` (used only by
[`run_end_to_merge`](#run-end-to-merge): no merge is measured). A null
percentile always carries a reason.

### Masking

The Flow document names no repo id or path, so there is nothing to mask on
either route. The only repo that appears is the validated `repo` you passed,
echoed in `filters.repo`. For the scoped PR counts, see `pr_units` above.

### Flow performance

Measured on a synthetic 120,000-run seed (200 owners with skew, 1,250 repos,
373,446 run inputs, 71,336 gate presentations, 2.46 million messages),
PostgreSQL 17, JIT off. These are statement-level medians. End-to-end
production latency was not measured; HTTP, auth middleware, DTO JSON encoding
and network are excluded.

| Request | Custom plan | Generic plan |
|---|---|---|
| Owner `30d` (largest owner) | about 85 ms | about 82 ms |
| Owner `window=all` (largest owner) | about 0.67 s | about 0.67 s |
| Admin all-users `30d` | about 0.40 s | about 0.39 s |
| Admin all-users `90d` | about 0.56 s | about 0.58 s |
| Admin `user=<uuid>` `window=all` | about 0.64 s | about 0.65 s |

The DB-side request path (`store.RunAnalyticsSnapshot` with an 8 s statement
timeout around the history-start query, bounds computed in UTC rather than the
caller's zone, the Flow statement and decoding; 20 requests per workload on a
warm pooled connection with the default pgx statement cache) measured the same
on that seed, with no timeouts. The baseline phase had already run through the
same pool, so the Flow statement was already prepared and its plan choice
settled. The history-start statements run once per built workload (all eleven
are built before the workload filter): nine owner and two all-users executions
over the pool. The all-users plan could still switch inside the sample, and the
owner plan's state on the request connection was not checked. Any generic plan
in use was whatever Postgres auto mode chose. It excludes HTTP,
auth middleware, admission, in-snapshot authorization (tz-name check, user
lookup for an admin `user=<uuid>`, repo checks), the DTO mapping, JSON encoding
and the network. Medians in ms: owner `30d`
81.5, owner `window=all` 641.4, admin all-users `30d` 410.5, admin all-users
`90d` 589.1, admin `user=<uuid>` `window=all` 631.2; the slowest request of any
workload was 656.2 ms.

A median owner takes 1-15 ms. The statement reads approval evidence per run
through an index and never reads the run message log. No index was added for
Flow. The measurement write-up is in
[prds/done/4729-scoped-run-flow-api.md](../prds/done/4729-scoped-run-flow-api.md).

## All-time view for all users (snapshot)

Admin all-users `window=all` is too slow to compute inside the 8 second request
budget (see [Spend performance limit](#spend-performance-limit)), so the server
builds it in the background and the request only reads the stored result. It
covers Spend, Reliability, Capacity, Quality and Flow, and is controlled by
`UZI_ANALYTICS_SNAPSHOT_INTERVAL` (a Go duration, default `4h`; see
[configuration](configuration.md#server-api)).

- **Setting.** `0` turns the feature off: Options stops listing `all` for the
  admin all-users scope, all five sections answer 400 `window all not available
  for all users` and nothing is built. Any other value must be a Go duration of at least `1h`; a set-but-empty,
  whitespace-only, malformed, negative or nonzero value below `1h` aborts boot
  with `UZI_ANALYTICS_SNAPSHOT_INTERVAL must be 0 (off) or a Go duration of at
  least 1h`. There is no upper bound, and `24h` is the documented way to build
  about once a day (builds are not anchored to a time of day). Compose forwards
  the variable with unset-only expansion: unset gives `4h`, while set-but-empty
  reaches the API and fails boot.
- **What is stored.** For the admin all-users scope (`user` omitted or
  `user=all`), `window=all`, `tz=UTC` (an absent `tz` is UTC) and no `repo`,
  `harness` or `kind` filter, 33 variants in five sections. Spend stores every
  `split` and `breakdown` valid there: `split` in `usage_model`, `harness`,
  `repo`, `kind`, `user` times `breakdown` in `primary_model`, `harness`,
  `repo`, `kind`, `user`, 25 variants. Reliability stores one per `breakdown`
  (`primary_model`, `harness`, `repo`, `kind`, `user`), 5 variants. Capacity,
  Quality and Flow store one each. Each is the exact document the live builder
  returns at build time. The variants of one section generation share one
  `generated_at` and one database snapshot; sections are separate snapshots,
  each with its own `generated_at`. A request with a filter or another timezone
  is a 400, see [Parameters and errors](#parameters-and-errors).
- **Serving.** Authentication and the admin check run first, and the request
  never computes the view live. The response is the stored document's original
  fields byte-for-byte as built, plus `snapshot`:
  `{"generated_at": ..., "stale": ...}`. `snapshot.generated_at` is the
  generation's captured time and equals the document's own `generated_at`.
  `stale` is true when the snapshot's age is strictly greater than twice the
  interval. The response carries `Cache-Control: private, no-store` and
  `X-Content-Type-Options: nosniff`. A stored request takes no analytics
  admission slot, except Capacity (below).
- **Frozen values.** The whole document is frozen at `generated_at`. Flow
  `waiting_now` counts and oldest ages reflect `generated_at`, with no live
  query, and Quality `cross_check.pending` likewise.
- **Capacity gauges.** `gauges.anthropic` and `gauges.codex` are not stored;
  serving Capacity runs the live gauge path, see [Provider gauges](#provider-gauges).
- **Pending.** With no published snapshot for the section (a fresh install,
  before its first build, or after a deletion) the answer is 503 `analytics
  snapshot pending, retry later` with `Retry-After: 60`. A read that times out
  is a 503 with `Retry-After: 1`, as on the live path.
- **Building.** A sweeper pass, registered before the usage-fold pass, does no
  database work and only starts the background check; at most one pass runs per
  replica at a time, so at most one snapshot build session is open per api
  process. A pass works the sections in order from a rotating start under one
  shared 10 minute budget, and is cancelled on shutdown. A section builds only
  when a variant is missing or its oldest stored variant is at least one
  interval old. A cross-replica session advisory lock lets one replica build at
  a time. The lock is held on one dedicated database session, so it needs
  session-level connections: behind a transaction-mode pooler (such as
  PgBouncer in transaction mode) it does not hold, and two replicas can build at
  once. Failure state and backoff are per section and shared across replicas
  through the database, in a per-section table:
  - A failed section build publishes nothing for that section and backs off
    only that section, 5 minutes doubling to 1 hour. If recording the failure
    itself fails, only the local delay applies. A failed or timed-out build
    keeps the previous set.
  - A successful publish upserts the section's failure row, resetting failures
    to 0 and advancing its publish revision, rather than deleting it. A failed
    build attempt records its failure only if the stored revision still matches
    the one the attempt read, so a publish by an up-to-date replica since that
    read skips it (during a rolling upgrade an older replica's publish may not
    advance the revision; see below).
    A stale failure from an older attempt (after another replica published) is
    skipped, so it does not delay rebuilds or keep admin all-time reads
    pending. A skipped write is logged at Info and adds no local backoff.
    Failures of the pre-open status read or of opening the session are
    recorded unfenced.
  - A deletion that races a build discards it, and the retry waits 1 minute
    doubling to 1 hour.
  - If another replica holds the lock, that section checks again after a
    minute and later sections still try.
  - If the commit acknowledgement is lost, the outcome is unresolved. That is
    not a failure: the section retries after 1 minute doubling to 1 hour and
    re-reads its stored status, rebuilding only if the set is missing or due.
  - None of these back off the other sections. A later due section still builds
    in the same pass while the shared budget has time left. A section cut off
    because an earlier section used the budget is not counted as a failure and
    the next pass starts with it, but only when an earlier section in the same
    pass began building. Otherwise (no earlier section of the pass began
    building) the timeout is a recorded failure. A publish cut off by the budget
    is never treated as budget spent: it is a recorded failure (nothing was
    published), except an interrupted commit, which is the unresolved outcome
    above.
- **Publication.** One transaction replaces a section's whole set. The failure
  model is an API process or connection failure while PostgreSQL survives
  (disconnects observed in operation): a single-statement reader sees a
  complete old or new set of a section, never a mix; a crash aborts the open
  transaction and ends the session lock; and a restarted process rediscovers
  its state from the database. Database crash or power-loss durability is not
  claimed.
- **After an upgrade.** If an upgrade changes a stored document, the previous
  generation keeps being served until a build publishes successfully. It can
  stay visible longer than one interval when builds fail or back off. A Spend
  or Quality document built before `pr_outcomes` existed has no such member
  until then: absent means not yet computed, never zero (see
  [Stored documents](#stored-documents)).
- **During a rolling upgrade.** Old replicas never read the publish revision,
  and what they do depends on the version.
  - A released version (rc.31 or earlier) answers 400 for the four new
    sections, does not back off on a new replica's failures (extra build
    attempts, never wrong data) and publishes only Spend. Its successful Spend
    publish does restore a pending response or replace a stale document
    (serving reads the document, and the scheduler checks freshness before
    any backoff). It never reads or writes the section state table. Its Spend publish does not advance the
    revision, so a new replica's attempt that spans an old Spend publish still
    matches its fence and can write a stale Spend failure. Its publish also
    never clears a new replica's Spend failure row, which then waits for a
    successful publish by a new replica.
  - A build that contains the four new sections but not the revision fence
    deletes the section row on every publish, for all five sections. That can
    erase a nonzero revision, so a revision can be reset and reused, and a new
    replica's attempt can match a reused revision and write a stale failure.
    Such a build reads its backoff from the same section row, so it also
    backs off on that stale failure.

  In both cases the impact is the same as before the fence: a stale row
  delays rebuilds of that section (new replicas' own rebuilds, and for a
  build with the four new sections, its rebuilds too) by its backoff, capped
  at 1 hour from the last failure. The risk ends once every old publisher has stopped and every
  attempt spanning the roll has finished. A rollback followed by a re-roll
  (migration Down then Up) also resets revisions to 0, the same accepted
  class.
- **Deletion.** Deleting a user or a repo (a run goes with its repo, and deleting
  a forge connection cascades to its repos) removes every stored snapshot
  document of all five sections in the same transaction, through deferred
  triggers at commit, and advances an invalidation counter. A section
  generation whose database snapshot predates the deletion publishes nothing;
  one whose snapshot starts after it publishes fresh data. If the deletion
  commits first, the publish is refused; if a publish holds the state row
  first, a `READ COMMITTED` delete clears the newly published documents at its
  commit. This holds whatever the setting is: with it at `0`, a deletion
  still clears an old generation, so re-enabling cannot expose it. A read already
  in flight may return the prior document. Only deletions invalidate: renaming a
  repo or changing a user's email shows in the snapshot from the next build.
- **For maintainers.** The lock order is source rows, then the state row (at
  commit), then the snapshot documents. That order holds for row deletes through
  the deferred triggers; it is not claimed for `TRUNCATE` (its trigger fires
  immediately), for an explicit `SET CONSTRAINTS ... IMMEDIATE`, or for any
  future deferred trigger that takes locks of its own. A `REPEATABLE READ` or
  `SERIALIZABLE` user or repo delete fails closed with SQLSTATE `40001` only
  when such a state-row write committed after its snapshot, and must be
  retried when it returns `40001`. The analytics-specific causes of `40001` for such a deleter are a publish, another users
  or repos delete or a `TRUNCATE`, and, during a mixed-version roll, an old
  replica's failure record committed on the state row after its snapshot (the
  app's own deletes run `READ COMMITTED`).
  The invalidation counter moves once per deleting transaction (a marker on the
  state row stops later firings from updating it again, so a large cascade does
  not cost one update per row; every firing still clears the documents). The
  trigger function pins its `search_path` with `pg_temp` last, so a session
  cannot shadow the state or document tables with temporary tables.

Code: `api/internal/handler/analytics_precomputed.go` (serving, builder),
`api/internal/handler/analytics_capacity.go` (Capacity gauges),
`api/internal/analyticsprecompute/scheduler.go` (scheduler),
`api/internal/store/analytics_precomputed.go` and migrations
`00559_analytics_precomputed_docs.sql` (storage, triggers, lock) and
`00565_analytics_precomputed_section_failures.sql` (per-section failure state) and
`00568_analytics_precomputed_section_revision.sql` (publish revision fencing
failure writes).

## Spend performance limit

Measured on a synthetic 120,000-run seed (845,988 usage legs, 200 owners with
skew, 1,250 repos, three years of history), PostgreSQL 17, default settings,
JIT off. Custom-plan medians (generic plans, the steady state, are within
about 20%: owner `30d` about 0.29 s, owner `90d` about 0.51 s):

| Request | Time |
|---|---|
| Owner `30d` | about 0.25 s |
| Owner `90d` | about 0.43 s |
| Admin all-users `30d` | about 1.3 s |
| Admin all-users `window=all` (measured live; the live path does not compute it) | about 10 s |

**Decision:** the live path never computes admin all-users `window=all`. The
measured 10 s is over the 8 second budget, so a live request would have been a
503. Per-run, per-model totals for finished runs now exist (#4700) and make
admin all-users `7d`, `30d` and `90d` about 36 to 43% faster on the same seed once the backfill is complete (with nothing stored they were up to about 4 to 5% slower). All-time still misses the 8 second
budget in the steady state, even with every run stored, because the cost is in building the Spend document over every
run, not in reading the totals. Spend, Reliability, Capacity, Quality and Flow are
therefore served from a precomputed snapshot (Spend: owner decision, 2026-11-27,
#4771; the other four sections follow in #4837; see
[All-time view for all users](#all-time-view-for-all-users-snapshot) and
[ADR-4700](../adr/4700-run-usage-model-folds.md)), and with
`UZI_ANALYTICS_SNAPSHOT_INTERVAL` at `0` all five answer 400 `window all not
available for all users` before any analytics database work (authentication
runs first). Only Spend's live time was measured above. Quality's all-users
all-time scope was measured at statement level only (about 2.2 s median on one
seed, see [Quality analytics](quality-analytics.md#performance-limit)); the
Reliability, Capacity and Flow sections record no all-users all-time figure, and
none of the four was measured end to end as a request. All-time stays
available live for the owner route and for admin `user=<uuid>`; owner `all` Spend
measured about 1.8 s (statement-level median, custom plan) on the same seed, and
end-to-end request latency was not measured. The build time of the snapshot is
reported in the PR for #4771 for Spend and in the PR for #4837 per section; it is not measured in this page.

**Reliability.** Measured on the same seed generator (120,000 runs, 846,668
usage legs, 200 owners, 1,250 repos; the #4685 re-seed, not byte-identical to
the Spend seed), PostgreSQL 17, JIT off as in production, warm cache, one client
and no concurrent load. The worst request, admin `user=<uuid>` all-time by
primary model, took about 1.3 s median, and no workload timed out against the
8 second budget. The per-workload tables and plans are in
[PRD #4685](../prds/done/4685-scoped-outcomes-reliability-api.md) section 8.
