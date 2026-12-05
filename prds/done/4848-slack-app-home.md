# PRD #4848: Slack App Home dashboard

**Issue**: #4848
**Status**: Done (2026-12-01; M1 and M2 implemented and reviewed on `agent/issue-4848`; live Slack checks are the maintainer's, #4851)
**Priority**: Medium
**Umbrella**: #4844
**Blocked by**: #4845 (live run card: `RunCardSource`, `cardView`, `slackBudget`, `VerifiedDM`, the anchor fence `(run_id, channel_id, root_ts)`)
**Design mock**: `prds/mockups/4845-slack-live-run-card.html`, tab **App Home** (open the file in a browser; yellow notes name each element's source).

Mock contract: the mock is the presentation reference for the Home tab (section order, row layout, glyphs, wording). Small deviations for consistency with the existing Slack surface are expected. A larger deviation (a dropped section, different layout or information) only when necessary, listed in the PR body under `Mock deviations` with its reason; an absent list claims parity. The PRD text wins where it specifies; the mock governs what the text leaves out. Where the mock and this PRD disagree (the mock's stat row, its Answer/Review buttons and its Notification settings button), this PRD wins: v1 rows only navigate and the stat is the 7-day window below.

## Problem

A uzi user who works from Slack has no overview. Each run is its own DM thread, so the answer to "what is waiting on me, what is running, what finished overnight" means scrolling the uzi DM and opening threads, or leaving Slack for the web Overview. Decisions waiting on the user (a plan gate, a question) are the costliest to miss and are the hardest to find among dozens of finished-run threads. The uzi app's Home tab in Slack is empty today: the manifest enables only the Messages tab (`docs/slack.md`, `features.app_home.messages_tab_enabled`), and `slacksvc` handles no `app_home_opened` event.

## Outcome

Opening the uzi app's **Home** tab in Slack shows the linked user's own uzi state, current as of the open, and it refreshes while it is open when that user's runs change. Three sections, in this order: **Waiting on you**, **Running**, **Finished in the last 24 h**, with a one-line 7-day usage stat. Each row links to the run's uzi web page, or to the run's DM thread once that thread's permalink is verified against the user's current DM.

Acceptance examples:

1. User A (linked, confirmed, active) has run R1 at a plan gate, R2 running at 46% on milestone 3 of 5, and R3 completed 3 h ago with PR #12. A opens Home. Within one publish, Home shows R1 under Waiting on you ("Plan ready · revision 1"), R2 under Running with the bar, percent and milestone line from the same `cardView` the live card uses, and R3 under Finished with its PR link. R1 is listed even when A has more than 200 newer runs (the decision read is separate from the 200-row list).
2. While Home is open, R2 completes. Home re-publishes once (fingerprint changed): R2 moves to Finished. A dozen telemetry-only changes to R2 in the next minute (usage, activity) cause no publish.
3. Slack member S was linked to user A and A's Home was populated. A presses "Not me" in the link DM (or an admin deactivates A, or S is relinked to user B). The next time S's Home is open or a queued publish for A fires, S's Home is replaced by the "Link your uzi account" view with no run data; a publish queued for A under the old link is dropped, never shown to S. An unconfirmed or unlinked member who opens Home gets the same empty view.

## Out of scope

- "PRs to review", calendar-day spend, and any spend tile without a defined window read. Only the existing 7-day window (`SelfUsageDTO.Last7Days`) is shown.
- Approve, answer, steer or cancel buttons on Home. Rows link to the thread (where PRD #4847's modals and the existing gate card live) or to the web. Home actions can be added after #4846/#4847 by reusing their action handlers.
- Notification preferences on Home (#4849 owns preferences; Home may later link to them).
- Repo filters, pagination, search. A team or admin view. Channels (PRD #191 D14 stands).

## Modules and seams

### 1. `HomeSource` (new interface, implemented by the handler, wired in `api/cmd/server/main.go`)

- **Interface**: `Home(ctx, ownerID uuid.UUID) (HomeData, error)` where `HomeData` = `{Decisions []apitypes.RunListItemDTO, Runs []apitypes.RunListItemDTO, Usage apitypes.SelfUsageDTO}`.
- **Derivation**: M1 extracts the request-free core of `Handler.ListRuns` (`api/internal/handler/runs.go:27`: `wsvc.ListRunsForUser`, the page usage read, `overlayListDecorations`, today `(r *http.Request, …)` at `runs.go:400`, which becomes `(ctx, viewer, …)`) and of `Handler.SelfUsage` (`api/internal/handler/usage.go:92`) into `RunListForViewer(ctx, viewer)` and `SelfUsageForViewer(ctx, viewer)`; both HTTP handlers become thin wrappers (behaviour preserving, proven by the existing handler and contract tests). The viewer is the owner with `IsAdmin=false`.
- **Decisions are not bounded by the list window.** `ListRunsForUser` is `ORDER BY r.created_at DESC LIMIT 200` (`api/internal/store/queries/runtime.sql`, query at line 738). A plan gate or question on a run older than the user's 200 newest runs would be hidden. M1 adds an owner-scoped `ListOpenDecisionRunIDsForUser(user_id)`: `status IN ('awaiting_approval','awaiting_input')`, `ORDER BY status_since ASC, id ASC LIMIT 50`. Revising gates are dropped in Go via `PlanRevisingForRuns` (`workersvc/plan_revising.go:48`) BEFORE the display limit, so a prefix of revising rows can never crowd out a real decision; the first 11 survivors are decorated through the same list-item projection (by-id variant of the list core). If all 50 fetched rows were revising (or more than 10 survive), the overflow line reads "More decisions waiting in uzi" with the web link. Running and Finished come from the 200-row list; the Home footer discloses "Running and finished show your newest 200 runs" and links to the web Runs page.

### 2. `homeBlocks(HomeData, links, base) (blocks []slack.Block, fingerprint string)` (pure)

- **Sections and caps** (a Home view allows 100 blocks):
  - Header + stat context: 3 blocks.
  - Waiting on you: from `Decisions`, oldest wait first, **at most 10** rows (11 survivors after the revising filter decide whether to print the overflow line).
  - Running: every other non-terminal run in `Runs` (queued, claimed, running, paused/limit/recovery waits, revising gates), newest first, **at most 10** rows. Row text = the `cardView` one-line summary from #4845 (status glyph + word, `repo#iid`, title, bar + percent + milestone N of M when `progress.state=percent`, else the held/queued line).
  - Finished in the last 24 h: terminal runs with `finished_at` within 24 h, newest first, **at most 10** rows, with outcome glyph and MR link when present.
  - Each section over its cap ends with "…and N more" plus a link to the web Runs page.
  - Each row is one `section` block with one button accessory, plus at most one `context` block: ≤ 2 blocks per row, so 30 rows ≤ 60 blocks + headers, dividers and footer ≤ 76 blocks total.
- **Stat line** from `SelfUsageDTO` (`apitypes/usage.go`): "Last 7 days: N tokens" always. The dollar figure is the existing aggregate `last7_cost_usd`, which sums `cost_usd` over every run in the window with no `cost_status` filter (`store/queries/runtime.sql`, the self-usage query near line 10198), so it can include partial amounts of unreported runs and is not a metered-only subtotal. It is shown as "$X est. (incomplete: K subscription, U unreported runs)" whenever `Last7SubscriptionRunCount` or `Last7UnreportedRunCount` is non-zero, and as "$X est." otherwise; no dollar segment when the aggregate is zero; never a fake $0 (`docs/run-cost.md`). A metered-only subtotal would need a new query and is out of scope.
- **Untrusted text** (issue titles, repo paths): per the contract, escaped or plain text, `ScrubSecrets`, rune-bounded (title ≤ 120 runes on Home).
- **Fingerprint**: sha256 over the rendered view JSON with generated timestamps and block ids stripped. The "updated HH:MM" stamp is excluded.
- **Empty view** `homeLinkBlocks(base)`: a fixed view with no run data ("Link your uzi account in uzi → Settings → Notifications"), used for every Slack identity without a current confirmed active link.

### 3. `homePublisher` (new, in `slacksvc`)

- **Triggers**: (a) `app_home_opened` events with `tab = "home"` from Socket Mode (`api/internal/slacksvc/socket.go`, the `EventTypeEventsAPI` case, today routing only `message.im` through `routeMessage`); (b) a meaningful change to one of that user's runs: the notifier's state, health and gate/question transitions (the same events that mark a #4845 card dirty with an immediate class) mark the owner's Home dirty; (c) a link change (module 4). Telemetry-class card marks (activity, note, usage, elapsed) do not mark Home.
- **Who gets run data**: only a Slack user that `GetConfirmedUserBySlackID` resolves (confirmed and active). Everyone else who opens Home gets the empty view (D7). For change-triggered publishes, only owners who opened Home (the persisted "published Homes" table below, read into a bounded in-memory index, cap 1000).
- **Published Homes are persisted** so revocation survives a restart: additive table `slack_home_views (slack_user_id text PRIMARY KEY, user_id uuid, link_generation text, has_run_data boolean, published_at timestamptz, checked_at timestamptz, clear_attempts int)`. The row is written BEFORE Slack is called: a publish that may carry run data first upserts `has_run_data = true` with the target `link_generation` and commits, then calls `views.publish`. Only a definite clear (Slack confirms the empty view) sets `has_run_data = false`; a failed, ambiguous or crashed-after-accept publish leaves the row at `true`, so the sweep below clears it. The row is therefore an over-approximation of what Slack may still show, never an under-approximation.
- **Link generation fence**: the link generation is the pair `(users.slack_resolved_id, users.slack_link_confirmed_at)` (`00044_slack.sql`). Every queued publish carries the generation it was built for; immediately before `views.publish` the publisher re-reads the owner's current pair and the Slack id it targets. A mismatch (unlinked, rejected, relinked, override changed, deactivated) drops the queued publish and publishes the empty view to the targeted Slack id instead.
- **Rate**: `views.publish` goes through the shared `slackBudget` bucket (80/min, below the Tier 4 100+/min, with Retry-After honoured, never sleeping in the notifier drain: a deferred wake). Per user: at most one publish per 10 s, latest-state coalesced, skipped when the fingerprint equals the last published one for that user (in memory; a restart re-publishes once on the next trigger). Priority: link-change empty views > opens > change-triggered publishes.
- **Links**: a row's button links to `<public base>/runs/<id>` by default. A DM-thread permalink replaces it only when the cache holds a permalink verified for the run's live anchor `(run_id, channel_id, root_ts)` with `channel_id == VerifiedDM(ctx, ownerID)`. Permalinks are fetched lazily (`chat.getPermalink`, a new narrow method on the poster) through a `slackBudget` bucket at the lowest priority, at most 10 cold reads per publish; rows without a cached permalink keep the web link this publish and pick up the thread link on a later one. The cache (bounded, 1000 entries) is keyed by the full anchor triple, so an anchor move (PRD #4845 re-anchor after a relink) misses the old entry, and entries for a re-anchored or invalidated run are evicted when #4845's re-anchor path fires.
- **Failure**: best-effort; a publish error is logged and retried at the next trigger. No Slack failure affects a run.

### 4. Link-change hook

- The link paths call `homePublisher.LinkChanged(slackID)`: `ConfirmUserSlackLink`, `ClearUserSlackLink`, `SetUserSlackResolvedID` (`store/queries/slack.sql:29-46`, called from `linker.go`) and the manual member-id override, passing the Slack id that lost or gained a link.
- Deactivation and changes made outside the linker (admin user edit, a direct DB change) are caught by a bounded re-check that runs from the table, not memory: every 5 minutes (and once at API start) the publisher selects up to 200 rows with `has_run_data = true`, oldest `checked_at` first, joins the current link (confirmed, active, same uzi user, same generation), advances `checked_at` on every row it examined, and publishes the empty view to each mismatch through `slackBudget`. A failed clear increments `clear_attempts` and is retried on the next pass with no cap on attempts but one try per pass (bounded work per pass: 200 rows); success sets `has_run_data = false`.
- A previously populated Home is therefore cleared on the next re-check pass after any link change (normally within 5 minutes) and immediately for linker-driven changes. Under a backlog above 200 rows, `slackBudget` backoff or a Slack `Retry-After`, the clear waits for the next admitted pass; it is never skipped, because the row stays `has_run_data = true` until a definite clear.

### 5. Manifest and docs

- `docs/slack.md`: manifest gains `features.app_home.home_tab_enabled: true` and bot event `app_home_opened` (Socket Mode delivers it; no new scope beyond the existing ones). An existing install must update the app manifest; the doc says how and that Home stays empty until then. Run `task docs:sync` and commit the `api/internal/uzidocs/embed/` mirror.
- `ARCHITECTURE.md` Slack section: Home is a per-owner projection of existing reads, same allowlist and minimization as the card, cleared on link change.

## Testing decisions

- `homeBlocks` golden tests: each section empty, at cap and over cap; a revising gate counted as Running not Waiting; stat line for metered-only, mixed (partial label with both counts) and subscription-only users; hostile title (mrkdwn, `<!channel>`, a token-shaped string built from pieces) rendered inert and scrubbed; the empty link view; ≤ 100 blocks asserted on the rendered JSON with 200 runs plus 11 decisions (content assertion on the overflow lines, not a bare count).
- `homePublisher` unit tests with a fake poster and fake clock: open → publish; identical state → no second publish; 12 changes in 10 s → one publish; unconfirmed/deactivated Slack user → empty view and no `Home` read; previously populated Home + `LinkChanged` → empty view; queued publish built for generation G dropped when the generation moved; 5-minute re-check clears a deactivated viewer; after a simulated restart (fresh publisher, same DB) the startup pass clears a revoked user's populated Home from `slack_home_views`; crash after Slack accepts the first populated publish (fake poster succeeds, process dies before any post-call write) still leaves a `has_run_data = true` row that the startup pass clears; an ambiguous publish error keeps the row at `true`; a failed clear is retried next pass; 429 with Retry-After → deferral, then one publish; permalink: web link until cached, thread link once cached for the live anchor, web link again after a re-anchor.
- Store: `*LiveDB` tests for `ListOpenDecisionRunIDsForUser` (owner scope, status filter, `status_since` order, LIMIT 50) and for the `slack_home_views` upsert and re-check selection; a unit test where 12 revising gates precede one real decision still shows the decision in `api/internal/store` (already in `e2e/run-store-it.sh` PKGS).
- Handler extraction: existing `ListRuns` / `SelfUsage` handler and `fixtures/api-contract` tests unchanged and green; one new test proving `RunListForViewer` returns the same items as the HTTP handler for a fixture user.
- Socket routing: `app_home_opened` routed to the Home handler; `message.im` routing unchanged (existing `socket_test.go`).
- Follow `api/internal/slacksvc/notifier_test.go` and `health_nudge_head_test.go` for fake-poster patterns.
- Live Slack rendering of the Home view is the maintainer's `acceptance` issue, not a milestone.

## Milestones

### M1: Home shows waiting, running and finished runs on open, and never leaks after a link change
- **Blocked by**: none inside this PRD (the PRD as a whole is blocked by #4845).
- Extract `RunListForViewer` / `SelfUsageForViewer`; `ListOpenDecisionRunIDsForUser`; `HomeSource` adapter; `homeBlocks` with all three sections, caps, the 7-day stat and the empty link view; route `app_home_opened` (home tab) to a publish through `slackBudget`; link-generation fence, the persisted `slack_home_views` table (additive migration) and the link-change hook with the startup and 5-minute re-check; web-URL links only; manifest + `docs/slack.md` + docs:sync; ARCHITECTURE note.
- **Acceptance**: examples 1 and 3 pass as unit tests; the block cap holds at 200 runs plus 11 decisions.

### M2: Home stays current and links into verified threads
- **Blocked by**: M1.
- Change-triggered publishes for Home viewers (immediate-class notifier events only), per-user 10 s coalescing, fingerprint skip, Retry-After deferral; verified-anchor permalinks with the bounded cache, budgeted cold reads and eviction on re-anchor.
- **Acceptance**: example 2 and the permalink tests pass; telemetry-only card marks cause no Home publish.

**Landing obligations** (not milestones): exact-head PR CI for `test:api`, the LiveDB sweep and `gate:repo` (`check-docs:web`, docs mirror). In-run boundary per AGENTS.md "Run economy": `task check:api`, `go test -race -count=1` on `slacksvc`, `handler`, `store` and `api/cmd/server`, `check:sqlc-drift`, `task docs:sync` + `task check-docs:web`, `check:changelog-entry`. Acceptance issue for the live Home render, owned by the maintainer.

## Decision Log

- **D1. Read through extracted handler cores, not a new Home list query.** The web Runs index and usage card already compute the list, decorations and cost status; a Slack-only query would drift (e.g. a fake $0, a missing revising flag). Rejected: a new `ListHomeRunsForUser` SQL query.
- **D2. A separate bounded decision read.** Decisions are the costliest rows to miss, so they must not depend on being among the newest 200 runs; 11 ids keep it cheap. Rejected: raising the list limit (cost on every Home) or only disclosing the window for decisions.
- **D3. No telemetry on Home rows beyond bar, percent and milestone.** Keeps Home publishes to meaningful changes and inside the `views.publish` budget; the live card in the thread carries tokens, cost and activity.
- **D4. Publish on change only for users who opened Home this process.** Slack keeps the last published view; publishing for every linked user on every change spends budget on views nobody looks at. A persisted `slack_home_views` row per published Home makes revocation survive restarts and evictions: Slack keeps the last view, so only a durable record of who still sees run data can clear it after an unlink, deactivation or relink. Rejected: publish for all linked users (budget on unseen views); an in-memory viewers set (lost on restart, leaving a revoked user's stored Home with private run data indefinitely); keeping private data out of Home (defeats the feature).
- **D5. 7-day window with a partial-cost label.** `SelfUsageDTO.Last7Days` is a defined window; its subscription/unreported run counts make the dollar sum explicitly partial. Rejected: calendar-day spend (no defined per-user day boundary).
- **D6. Links, not actions, in v1.** Gate decisions stay thread-bound (`gate_ts`), and #4846/#4847 own control and modal semantics; Home buttons only navigate.
- **D7. Always publish an empty view to an unlinked identity.** Slack keeps the last published view, so "publish nothing" would leave a previous owner's runs visible after unlink, deactivation or relink. Rejected: publishing nothing.
- **D8. Web links first, thread permalinks only when verified and cached.** A permalink costs an API call and can point at an invalidated anchor; the web link is always correct. Rejected: always linking the stored anchor; fetching every permalink on every publish.

### Implementation decisions (recorded at close-out)

Where the shipped M1 and M2 work departs from the text above or fills a gap in it. The letters follow the implementation plan, so the gaps are the items withdrawn during planning (listed below).

- (a) `HomeData` adds two fields to the module 1 shape: `MoreDecisions` and `ReadAt`.
- (b) The "More decisions waiting in uzi" line also shows when the decision fetch was full or the run list holds a decision that is not displayed, not only when more than 10 decisions survive the revising filter.
- (c) The Runs list's kind filter applies to decisions too, so a run kind the Runs page hides never shows under Waiting on you.
- (d) A ledger row populated for another owner or generation is cleared first and never overwritten by the next owner's fence.
- (g) The ledger has columns beyond module 3's list: `install_key` (part of the key), `publish_seq`, `pending_publish`, `ambiguous_until`, `latest_send_at` and `last_clear_at`.
- (h) The status glyph and the held-line facts are shared with the run card.
- (i) `overlayListDecorations` takes `(ctx, items)` instead of the request.
- (j) `homeLinkBlocks` is a static view, and the static neutral `homeBlankBlocks` is the empty view for a Slack id that is currently linked.
- (k) Deactivating an account also fires the link-change hook.
- (m) One MR-link helper is shared with the card.
- (n) Populated publishes carry the view hash.
- (o) The change index is process-local, as D4 says, and is not read from `slack_home_views` as module 3 says; a restart forgets it and revocation relies on the persisted ledger alone.
- (p) A null `mr_web_url` shows no MR link, as on the web.
- (r) Each publish carries a per-publish nonce.
- (s) The end-to-end decision proof (real open-decision SQL with the real revising detection) lives in `workersvc`, not `store`.
- (t) The hashless bootstrap takes two calls: a neutral view whose acknowledgement returns the hash, then the populated publish.
- (v) Ledger rows are per installation, keyed `enterprise_id|team_id|app_id`, and the table key is `(install_key, slack_user_id)`.
- (w) A ledger row is retired only once every ambiguous populated request on it is 24 hours past its `latest_send_at`.
- (x) Clears are exempt from the 10 second per-Slack-id spacing.
- (y) A relinked Slack id is populated for the new owner only after an empty view sent after the previous owner's `latest_send_at`; while the new owner stays linked, a late application of the previous owner's ambiguous request is prevented only by Slack's hash compare-and-swap.
- (z) The `hash_conflict` re-run is exempt from spacing, and the bootstrap pair counts as one publish.
- (aa) Opens beyond 4096 pending are dropped and a sweep is requested.
- (ab) Clears and courtesy views are recheck requests against the current link.
- (ac) Opens carry the installation they originated in and change jobs carry their index entry's installation; either is dropped on a mismatch.
- (ad) The link-change hooks also pass the owner, and the publisher rechecks every populated row of that owner.

Withdrawn during planning, with nothing shipped under them:

- (e) Claiming only mismatched rows in the re-check; the claim stays literal to module 4 (up to 200 rows, `checked_at` advanced on every row examined).
- (f), (l) and (q): withdrawn before implementation.
- (u) A database-lock fence, replaced by the final-read fence plus the serialized clear: a revocation that commits after the fence's read allows at most one send, which the queued clear then overwrites.

Implementation notes:

- With no bot token the publisher idles quietly: queued clears are kept, opens are dropped, and it looks again every 5 minutes.
- Permalink fills are also queued when a refresh is skipped as unchanged, so a re-anchored row whose link was a web link before and is one now can still regain its thread link.
- The viewer index is also set for an open whose render equals the last acknowledged one.
- The publisher, like the run notifier, does not consult `slack_enabled`.
- Permalink fills are bounded at 10 calls per refresh (module 3 "Links" says per publish), since a refresh skipped as unchanged also queues them; the 10-second spacing, the 10-minute failure memo and the `chat.getPermalink` budget still bound the total.
- Cached permalinks are evicted when a run is re-anchored (the #4845 swap). An invalidated anchor is not evicted (module 3 says it is), but it can never be shown: the anchor query returns live anchors only, and a swap installs new coordinates.

### Follow-up decisions (#4930)

Recorded after close-out, for the #4930 review follow-ups; the letters continue the list above.

- (ae) Exception to the equal-fingerprint skip (module 3, and the "identical state → no second publish" test): clears stay unconditional, with no view hash. When a blank view (a revocation clear, the link-prompt view or the blank bootstrap view) times out ambiguously, the publisher keeps an in-memory, per-Slack-member mark for 24 hours that disables the skip for eligible refreshes: each republishes against the newest view hash held (an open can supply one newer than the last acknowledgement), or bootstraps when none is usable. If the old blank view was applied late, a refresh carrying the stale hash gets a conflict from Slack's hash check and the existing conflict re-run reads and republishes the Home; a conflict shows only that the view changed, not that it is blank. An open that supplies the current hash republishes over the blank view directly. This is best effort: it needs an open or a run change as a trigger and is lost on an `api` restart, cache eviction or an installation change. After 24 hours the normal fingerprint rules resume; an unchanged refresh still republishes, and can repair the view, while no fingerprint is recorded (a publish inside the window records none, a later successful publish of changed content records one). A second conflict ends that attempt; a later open can retry. The 24 hours is an analogy to (w), not a bound on Slack delivery. Rejected: hash-conditional clears, because revocation must never wait on Slack's compare-and-set and the stored hash is exactly what an ambiguous outcome forgets. The cost of the extra republishes is unmeasured; the 10 second per-member spacing and the Slack budget bound them, except the conflict re-run, which is exempt from the spacing and still subject to the budget.
- (af) Install discovery (`auth.test`, `bots.info`) honours a Slack `Retry-After` per bot token: Home jobs wait the window out instead of retrying discovery.
- (ag) Where the Home's decision read and its run-list read disagree about a run, the run-list read, being newer, wins: a run approved between the two shows only under Running. Decisions beyond the newest 200 runs still show under Waiting on you.
