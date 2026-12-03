# PRD #4850: Slack quiet hours and daily digest

**Issue**: #4850
**Status**: In progress (M1 quiet hours delivered 2026-12-02; M2 daily digest split to a follow-up issue)
**Priority**: Medium
**Umbrella**: #4844
**Blocked by**: #4849 (event classes, the kind on every notification path, the `slack_notify_prefs` table and its API/web/CLI surfaces)
**Design mock**: `prds/mockups/4845-slack-live-run-card.html`, tab "Notifications & digest", the quiet-hours and digest rows and the digest DM (open the file in a browser). The mock is the presentation reference; the PRD text wins where it specifies. Deviations beyond small consistency fixes go in the PR body under `Mock deviations`. The mock's digest spend line is replaced by the 7-day window defined below.

## Problem

With #4849 an owner can make progress quiet, but every pingable event still arrives the moment it happens, including at night, and there is no single place to catch up in the morning. Scheduled and overnight runs produce a burst of completions, failures and gates that the owner reads one thread at a time.

## Outcome

An owner can set quiet hours during which pingable events wait and are re-checked before one summary DM, and can opt into one daily digest DM summarising what waits on them, what finished, what the schedules did, and recent usage. No delivery is ever sent twice; a summary or digest whose send result is unknown is not resent, and any open decision stays reachable through its thread card.

Acceptance examples:

1. Owner sets quiet hours 22:00–08:00 (Slack tz Europe/Bucharest) and opts decisions into quiet hours. At 23:10 a run completes and another reaches a plan gate at revision 2. Nothing pings overnight. At 08:00 the gate is still open at revision 2: its plan and gate card are posted to the run's thread, and one "While you were away" DM lists the completion and links the gate. Had the owner approved it from the web at 07:00, the gate is dropped from both.
2. Owner without the decision opt-in: the 23:10 gate posts immediately; the completion waits for the 08:00 summary.
3. Owner enables the digest at 08:30. The API is down from 08:25 to 09:40. At 09:40 the digest for that local date is sent once (late but within the catch-up bound). If the API had stayed down until 12:00, no digest is sent for that date and a `skipped_late` record says so. A day with nothing to report sends none.
4. Owner sets Automation = Digest only with the digest at 08:30. An overnight `schedule_error` posts no DM and appears in the next digest under "Scheduled". Turning the digest off while Automation is Digest only is refused with "Choose Ping me or Off for automation first".

## Out of scope

- Per-class choices themselves (#4849).
- Editing on App Home (#4848 may link to Settings).
- A uzi-side timezone setting (Slack's tz is the source; an override can come later).
- Exact daily fire/skip counts per schedule and calendar-day spend: no defined query or time boundary today.
- `chat.scheduleMessage` and Slack reminders.
- Moving existing thread posts (gate, question, milestone, terminal) onto the new postMessage budget: they keep today's path.

## Modules and seams

### 1. Timezone (new, `slacksvc/usertz.go`)

- Source: Slack `users.info` `tz` (IANA name; scope `users:read` is already in the manifest), fetched at link confirmation and refreshed at most daily when a quiet window or digest is computed.
- Stored as `users.slack_tz`, `users.slack_tz_fetched_at`, `users.slack_tz_for_id` (the Slack id it was fetched for; additive migration). The tz is used only when `slack_tz_for_id` equals the current confirmed `slack_resolved_id`; a relink, "Not me" (`ClearUserSlackLink`) or re-match clears all three in the same statement, so a previous member's zone never schedules the new member's DMs.
- Invalid, missing or fenced-out → UTC, shown in Settings as "using UTC: Slack did not report a time zone". The prefs DTO echoes the effective tz and its source (`slack` / `utc_fallback`).
- DST: due instants computed with `time.LoadLocation` per local date. A local time that does not exist (spring forward) is due at the next valid instant; a repeated hour (fall back) is due once, because claims are keyed by local date or window end, not by instant.

### 2. Preferences extension (on #4849's table)

- Additive columns on `slack_notify_prefs`: `quiet_start`, `quiet_end` (time, both or neither, not equal, minute precision, window may cross midnight), `decisions_respect_quiet` (bool, default false), `digest_at` (time NULL = off). `automation` gains `digest_only` (the #4849 CHECK already admits it; the API starts accepting it here).
- Validation: `automation = digest_only` requires `digest_at`; clearing `digest_at` while `digest_only` is set is refused (example 4). Both rules hold in the handler and as a table CHECK.
- API: the same `GET/PUT /api/me/slack/prefs`; DTO + `fixtures/api-contract` + `web/src/lib/apiTypes.ts`. Web form and `uzi settings slack set --quiet 22:00-08:00 --digest 08:30 --decisions-respect-quiet --automation digest-only`; `docs/cli.md`, `docs/slack.md`, `task docs:sync`.

### 3. Deferred items (new table, shared by quiet hours and Digest only)

- `slack_deferred_items` (`id`, `user_id`, `run_id` NULL, `class`, `item_key`, `route` `quiet|digest`, `created_at`, `consumed_at`, `consumed_by` (claim id); UNIQUE (`user_id`, `item_key`) WHERE `consumed_at IS NULL`). Rows hold references only (run id, kind, gate revision, question id, notification id), never rendered content. Two ownership columns make recovery exact: `decision_state` (`pending|anchored|stale`, decision rows only) and `summary_claim_id` (set before a summary send to every informational row that send owns).
- **Keys**: decisions are exact: `gate:<run>:<gate_revision>`, `question:<run>:<question_id>`. Notifications: `notif:<notification id>`. Progress and health coalesce per run: `progress:<run>`, `health:<run>:<flag>` (latest wins).
- **Bounds**: non-decision rows ≤ 200 per user; beyond that the oldest non-decision rows fold into a per-user overflow count. Decision rows are never evicted or coalesced; they are bounded by the user's open decisions, which are bounded by live runs.
- **Digest-only retention**: `route=digest` rows wait for the next posted digest; rows older than 7 days unconsumed are deleted (the in-app notification remains). A durable halt routed to the digest is marked delivered with reason `preference_digest` (#4849's suppressed-reason column) in the same transaction that inserts its deferred row, so the redeliverer never posts it.

### 4. Quiet hours (new, `slacksvc/quiet.go`)

- During the owner's window, an event of a #4849 class at Ping me (`outcome`, `progress`, `health`, `automation`), plus `attention`, plus `decision` only with `decisions_respect_quiet`, is not posted; a `route=quiet` deferred row is written. `account` is never deferred. Markers advance as in #4849's Card only, so nothing replays. The card keeps updating silently.
- A deferred decision means its thread card was not posted. At flush it is **revalidated by identity**: a gate survives only if the run is still `awaiting_approval` at the same `gate_revision`; a question only if the run's `open_question_id` equals the key. Survivors are posted through the existing `handleGate` / `handleQuestion` path (verified delivery from #4845, anchor `gate_ts` / `question_ts` set as today), so each is actionable in its thread. A superseded gate or question is dropped; the newer one has its own row or was posted outside the window.
- **#4845's missing-decision reconciliation obeys quiet hours.** #4845 re-posts an open gate or question whenever the anchor lacks `gate_ts` / `question_ts` (its state-derived recovery after a relink or a failed post). That path calls `quietPolicy.DecisionDeferred(ctx, run, key)` first. It returns *defer* only while the owner is inside a window with `decisions_respect_quiet` on (writing the deferred row itself, idempotent on `item_key`). Outside a window it returns *post* even when an unconsumed `pending` row exists for that exact gate revision or question id: recovery then posts through the existing path, and the anchored card marks the row `anchored` (module below). An unconsumed row is therefore never a reason to refuse a post outside quiet hours. Without this, recovery would post the very decision the window deferred.
- **A decision row stays pending until it is stale or anchored.** At flush, a surviving decision's row is consumed only after its thread card is recorded on the anchor (`gate_ts` / `question_ts` set by the existing path), or when revalidation finds it superseded. A definite card-post failure leaves the row `pending`: the summary claim never consumes it, and the summary lists it as "waiting, posting failed".
- **Decision retries are independent of the summary slot.** A `pending` decision row outside any window is retried by its own pass (each quiet-policy tick, at most 50 rows, oldest first, through the `chat.postMessage` bucket at decision priority) until the existing path records `gate_ts` / `question_ts` (row → `anchored`, consumed) or revalidation finds it superseded (row → `stale`, consumed). A posted or ambiguous summary slot never finalizes a decision row; #4845's state-derived recovery and this pass converge on the same anchor state, so whichever posts first wins and the other sees the anchor and stops.
- Other rows are re-checked: a health nudge only if the flag is still set; a progress row dropped when the run is terminal (its outcome row supersedes it); an `attention` row only if the hold is still in place; a notification row always survives.
- Survivors render as one top-level DM "While you were away", ≤ 20 lines + "N more in uzi", linking decision threads.

### 5. Daily digest (new, `slacksvc/digest.go`)

- Sections, each ≤ 10 lines + "N more": **Waiting on you** (owner's runs in `awaiting_approval` / `awaiting_input`, linking their threads); **Finished since the last digest** (terminal runs with `finished_at` after the previous `posted` digest, else 24 h); **Scheduled (latest fire each)** from each enabled schedule's persisted `LastFire` (`apitypes/schedule.go`), labelled "latest fire", only if it fired since the previous digest, plus `route=digest` rows; **Last 7 days** usage from the computation behind `GET /api/usage` (`handler.SelfUsage`, `SelfUsageDTO.Last7Days`), dollars only for metered runs, labelled an estimate, with subscription and unreported run counts named.
- Skipped when every section is empty (recorded as `skipped_empty`). Untrusted text (titles, schedule names) through `EscapeMrkdwn` + `ScrubSecrets`, rune-bounded; links app-authored.

### 6. Delivery claims: at-most-once

- One table `slack_scheduled_sends` (`id`, `user_id`, `kind` `digest|quiet_flush`, `slot` (local date for a digest, window end instant for a flush), `state`, `attempts`, `owner_instance`, `claimed_at`, `sent_at`; UNIQUE (`user_id`, `kind`, `slot`)).
- States: `claimed` → `sending` → `posted` | `failed_definite` (retry) | `ambiguous` (never retried) | `skipped_empty` | `skipped_late`.
- Order: insert the claim (unique slot), select and lock the user's informational deferred rows (`FOR UPDATE SKIP LOCKED`), stamp exactly those rows with `summary_claim_id`, set `sending` with `owner_instance` (the API process's boot id) and commit; then call `chat.postMessage`. The owned row set is fixed before the send, so recovery applies the outcome to the same rows. Success → `posted`, the owned rows consumed (`consumed_by` = claim id). Decision rows are never owned by a summary. A failure is classified:
  - **definite** (nothing was posted, owned rows released: `summary_claim_id` cleared): the request was never written (DNS failure, connect refused, the budget refused it), or Slack answered `ok:false` with a client-side error code that proves no post (`rate_limited`, `invalid_auth`, `account_inactive`, `channel_not_found`, `not_in_channel`, `is_archived`, `invalid_blocks`, `msg_too_long`, `no_text`, `invalid_arguments`). → `failed_definite`, rows unconsumed, `attempts` incremented, retried at most 3 times;
  - **ambiguous** (Slack may have posted): any timeout or connection reset after the request was written, any HTTP 5xx, and Slack `ok:false` codes that do not prove the outcome (`internal_error`, `fatal_error`, `request_timeout`, `service_unavailable`, any unknown code). → `ambiguous`: the owned rows (and only those) are stamped consumed (not offered again) and nothing is resent.
- **Restart recovery**: a `sending` claim whose `owner_instance` is not the current boot id is resolved as `ambiguous` against exactly the rows carrying its `summary_claim_id`; rows written after the claim are untouched and go to the next slot.
- Expiry: a `sending` claim whose `owner_instance` is not the current boot id is from a crashed process and becomes `ambiguous` (never resent). The API is a hard singleton (chart), so a live owner is always the current boot id.
- **Why at-most-once**: Slack's `chat.postMessage` has no idempotency key, so retrying an ambiguous send can produce a duplicate that cannot be detected or retracted reliably. A lost summary or digest is recoverable: the live card, App Home (#4848) and the re-posted decision thread cards carry every fact, and decisions are never routed only through the summary.
- **Decisions are not at risk from an ambiguous summary**: a surviving decision's thread card is posted before the summary through `handleGate` / `handleQuestion`, whose own anchor state (`gate_ts`, `question_ts`) makes a repeat post idempotent; an ambiguous summary leaves those cards in place.

### 7. Scheduler, catch-up and budget

- One ticker in the notifier (once a minute). Two selectors, both explicit:
  - **digest slots**: per owner with a digest, every due local-date slot since that owner's last recorded digest slot, bounded to the last 48 h (older dates cannot pass the 3 h lateness rule anyway). A slot is eligible when it has no `slack_scheduled_sends` row, or its row is `failed_definite` with `attempts < 3`. Rows in `posted`, `ambiguous`, `skipped_empty`, `skipped_late` or an exhausted `failed_definite` are final;
  - **quiet flushes**: derived from outstanding work, not from a slot window. A flush is due for an owner when unconsumed `route=quiet` rows exist and the owner is currently outside a quiet window; its slot is the end instant of the most recent window those rows fall in. Retry eligibility is the same as for digests. There is no age bound: deferred rows always surface, however long the API was down.
- Catch-up: a quiet flush has no lateness bound (deferred rows must surface; a flush after downtime covers every window ended since, as one summary). A digest is sent up to 3 h late; later, `skipped_late` is recorded and its digest-routed rows wait for the next digest.
- Bounds per tick: at most 100 owners processed, oldest due first; the rest roll to the next tick.
- **postMessage budget (new here)**: `slackBudget` gains a `chat.postMessage` bucket: 1 post per second per channel and 30 per minute overall for this PRD's summary, digest and flush re-posts, lowest priority, honouring `Retry-After`. #4845 left postMessage unchanged; existing thread posts keep today's path.

## Testing decisions

- Quiet hours: fake clock across midnight and both DST transitions (Europe/Bucharest 2026-03-29 and 2026-10-25); a gate superseded by revision 3 during the window is dropped while revision 3's row survives; an answered question is dropped; decision opt-in on/off; a surviving gate and question each get their actionable thread card.
- Claims: definite failure retried up to 3 times, then final; timeout after write, HTTP 5xx and `internal_error` marked `ambiguous` and not resent; `rate_limited` treated as definite and retried; crashed `sending` claim from an old boot id becomes `ambiguous`; two flush attempts produce one post (LiveDB in `store` or `handler`, both in `e2e/run-store-it.sh` PKGS).
- Catch-up: downtime across a digest slot sends one late digest within 3 h and `skipped_late` after; downtime across two quiet windows produces one summary covering both; a flush after 3 days of downtime still surfaces every deferred row; a decision whose card post fails definitively stays `pending`, is listed as "posting failed", and is posted by the decision retry pass after a posted summary slot (the slot does not finalize it); #4845 recovery outside a window with an unconsumed `pending` row posts the card and marks the row `anchored`; a restart with a `sending` claim marks exactly its owned rows consumed and leaves rows written after the claim for the next slot; a definite failure releases the owned rows; #4845's recovery inside a window with `decisions_respect_quiet` posts nothing and writes one deferred row, and posts the card once the window ends.
- Bounds: 250 progress rows fold into an overflow count while 30 decision rows all survive.
- Digest-only: halt routed, marked `preference_digest`, consumed by the next digest; deleted after 7 days; digest-off refusal.
- Tz: missing, invalid and fenced-out (relinked member) tz fall back to UTC and surface the source.
- Handler/CLI/web: enum and window validation, contract fixture, form tests. Hostile text: a schedule name and run title with `<!channel>` and a token-shaped string built from pieces render inert.
- #4849's default-parity golden stays green (no prefs row = no quiet hours, no digest).
- **In-run boundary** (AGENTS.md "Run economy"): `task check:api`; `go test -race -count=1` on `slacksvc`, `notifysvc`, `handler`, `store`, `api/cmd/uzi`; `task check:web` plus touched Vitest files; `check:migration-numbering`, `check:migration-additive`, sqlc regenerate, `docs:sync` + `check-docs:web`, `check:changelog-entry`, `check:token-literals`. Full suites and the LiveDB sweep stay pending exact-head PR CI.

## Milestones

### M1: Quiet hours end to end
Blocked by: none inside this PRD
- tz fetch/refresh with link fencing, prefs columns + API/web/CLI fields for quiet hours and the decision opt-in, deferred items, claims table, flush with revalidation and decision re-posts, summary DM, postMessage bucket, docs.
- Acceptance: examples 1 and 2; DST, claim, catch-up and bounds tests.

**M1 Delivered (2026-12-02).** Quiet hours end to end: the Slack time zone fetch with link fencing and UTC fallback; `quiet_start`, `quiet_end` and `decisions_respect_quiet` on `GET`/`PUT /api/me/slack/prefs` with web Settings, `uzi settings slack set --quiet` and `--decisions-respect-quiet`; the deferred-items store; the claims table and the scheduler; the flush with revalidation, decision re-posts and the "While you were away" summary; paced scheduled `chat.postMessage`; docs and specs. Acceptance examples 1 and 2 are the targets of the M1 tests. Not delivered here: examples 3 and 4, `digest_at`, the daily digest and Digest only (`automation = digest_only` stays refused by the API), the `route=digest` retention and their own migration (numbered at landing). Those move to a separate follow-up issue. Live Slack rendering of the summary is the maintainer's acceptance check and is not verified by the implementing run.

### M2: Daily digest and Digest only
Blocked by: M1 (shares tz, deferred items, claims and the budget)
- `digest_at` + `digest_only` in API/web/CLI with the pairing rule, digest sections, Digest-only routing and retention, late-catch-up policy, docs.
- Acceptance: examples 3 and 4; empty-skip, retention and bounds.

Landing obligations (not milestones): exact-head PR CI for the full `test:api` / `test:web` / `gate:repo`; migrations renumbered above the live head; live Slack rendering of the summary and digest goes on the maintainer-owned `acceptance` issue.

## Decision Log

- **D1 Deferred rows store references, re-rendered at flush.** Keeps content minimization and lets the re-check drop stale items. Rejected: storing rendered blocks (stale; content at rest) and `chat.scheduleMessage` (cannot re-check; 30-per-5-min channel cap).
- **D2 One summary DM per quiet catch-up, not a replay.** Replaying N thread replies at 08:00 recreates the noise. Exception: surviving gates and questions get their actionable thread cards.
- **D3 Decisions wait only when the owner opts in**, and are keyed by exact revision or question id, never evicted or coalesced. Default off keeps today's behaviour.
- **D4 Timezone from Slack, fenced to the Slack id it was fetched for.** uzi stores no user tz; `users.info` already has it with no new scope. Rejected: a uzi tz field as the primary source; an unfenced cache (a relinked member inherits a stranger's zone).
- **D5 Digest uses existing reads only.** Waiting/finished runs, persisted `LastFire`, the `SelfUsage` 7-day window. Rejected: calendar-day spend and per-schedule fire counts.
- **D6 At-most-once sends with explicit ambiguous state.** No Slack idempotency key exists; a duplicate cannot be detected after the fact, while a lost summary is covered by the card, Home and decision cards. Rejected: at-least-once with a duplicate marker (the marker cannot stop Slack from showing the second post).
- **D7 Slot-based catch-up.** Due slots are computed since the last recorded slot, so downtime never skips a window silently: flushes always catch up, a digest catches up within 3 h and otherwise records `skipped_late`. Rejected: last-tick-only scanning.
- **D8 Digest only requires a digest.** Prevents automation notices from waiting for a digest that never comes. Rejected: silently treating Digest only as Off.
- **D9 The three-hour catch-up cutoff is checked immediately before `MarkSlackSendStarted`.** A digest that passes that check may begin sending after the cutoff if final verification or send preparation (reading and revalidating the owned rows, waiting out the channel's not-before, the call-time pacer) takes longer than the time left. The claim transitions are unchanged (`claimed` → `sending` → outcome); the bound is on starting a send, not on its duration, and a digest that has started is never cut short.
- **D-links Run links, no permalinks.** Summary lines link the run's uzi page ("Open in uzi", omitted without a base URL) and never claim a thread card exists; no `chat.getPermalink` call is made (#4848 owns it). Rejected: linking Slack thread permalinks.
- **D10 New key arms.** Beyond the PRD's keys, `terminal:<run>`, `attention:<run>` and `switch:<run>` key a run's final reply, its hold and its credential-switch resume, so each coalesces per run and revalidates by what it names. A durable notification settled by the window carries the suppression reason `preference_quiet`.
- **D11 Deferral and bound in one statement; overflow rows never owned.** A deferral upserts the row, deletes the owner's oldest unowned counted rows beyond 199 others and folds them into a per-route `overflow:<route>` row in one statement, because slacksvc has no transaction seam. Rows a send owns are never deleted, so a deferral during a send can leave the excess until the next deferral or the hourly repair. A posted or ambiguous summary subtracts only the overflow count it reported.
- **D12 Deferral outcome classes: an unknown outcome holds.** An error proven to have changed nothing (no connection, SQLSTATE class 22, 23, 42, 40001, 40P01) posts as today (fail loud, #4849 D12). Any other error, including 40003 and a connection lost after the statement was sent, holds and posts nothing: the row may have committed, and a lost line is recoverable from the card, thread and web while a duplicate is not.
- **D13 `claimed` to `sending` before the call; recovery by state.** The claim and its owned rows commit in one statement; `sending` (with the listed decisions and reported overflow) commits before the Slack call. Recovery resolves a `claimed` claim as `failed_definite` (no call can have started) and a `sending` one as `ambiguous`, against exactly the rows it owns, on a boot id plus a 10-minute staleness bound. A pacer refusal before the request releases the claim without using an attempt.
- **D14 Slots derive from `window_end`; an exhausted batch waits.** The flush slot is the latest `window_end` over the outstanding rows, as fixed UTC text, so a settings or zone change keeps it. A final slot (posted, ambiguous, skipped, or `failed_definite` with 3 attempts) is never reclaimed; an in-flight one (claimed or sending) is skipped until it settles, and `failed_definite` below 3 attempts is retried. The clock alone never changes the derived slot, so summary rows still outstanding after a final slot stay unsent until the candidate set changes: a later deferral by the same owner can make a new slot that carries them too, and the newest candidate expiring or resolving can derive a different one. Pending decision re-posts retry independently (D19). An informational row whose first delivery failure is older than 7 days expires (D21). Windows are computed as instants, so a daylight-saving change neither reopens a closed window nor sends twice.
- **D15 `summarized_at` carries decision-only catch-up.** A decision row listed by a posted or ambiguous summary is stamped `summarized_at`, which stops it triggering another flush, while an anchored row not yet summarized still can. Anchoring is conditional: `MarkSlackDecisionAnchored` consumes a row only when a live (not invalidated) anchor in the same statement shows the key.
- **D16 Markers follow #4849 D20.** Every marker that follows a delivered post (park, milestone counter, publication stamps, resume clear) advances for a deferred post as for Card only, post-then-mark and at-least-once, so an interruption between the deferral and its marker can add one thread line for that event besides the summary line. This is inherited, not a new path.
- **D17 Readiness before the claim, limits enforced at the call.** A non-consuming readiness check precedes the claim, so a refusal burns no attempt. The 1 per second per channel and 30 per rolling minute limits are enforced inside the poster immediately before the Slack request, with the window entry and per-channel not-before stamped when the call returns (stricter than counting from the call start), and `chat.postMessage` gets a hold-only `Retry-After` registration so existing posts are observed but not gated. A gate re-post is paced per message; a hand-off to #4845's card writer stays on its unpaced path, as today.
- **D18 HTTP/1.1-only scheduled sends and the message-accepted guarantee.** Scheduled posts use their own client (no redirects, HTTP/1.1 only) so HTTP/2 replay rules never apply, and a write-flag plus a closed list of pre-write and `ok:false` errors decide `definite`; everything else is `ambiguous`. The guarantee is at most one message accepted for posting per claim.
- **D19 Decisions get one attempt per flush before the summary.** A pending decision is re-posted once per flush through the existing gate and question path; the summary then follows and never waits for a failed post, listing it as "waiting, posting failed" while the retry pass (50 rows per tick, with backoff) keeps trying.
- **D20 Time zone writes are fenced on the confirmation generation.** The zone is stored for the Slack id it was fetched for and written only if the link (id and `slack_link_confirmed_at`) is unchanged, so an unlink and re-confirm of the same id during a fetch writes nothing. Every attempt is persisted, so an account is fetched at most once per 24 hours apart from link confirmation.
- **D21 Run deletion keeps notification rows; unreachable owners expire.** `run_id` is `ON DELETE SET NULL`, so a notification line renders without a run link after its run is deleted. Unconsumed informational rows that no send owns expire when the row is older than 7 days and its owner is undeliverable at sweep time, or when its first delivery failure is older than 7 days whatever the owner's current deliverability (so a brief unlink can expire an already-old row); decision rows never expire this way; a later relink does not resurrect them (the card, web and decision re-posts carry the facts).
- **D22 Root and card posts of runs started in a window still notify (#4849 D14).** The first message of a run and its live card are outside the class map and are never deferred.
