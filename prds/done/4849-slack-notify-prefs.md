# PRD #4849: Slack notification preferences per event class (Card only)

**Issue**: #4849
**Status**: Done (2026-11-30; M1 delivered on the #4849 branch, landing obligations pending)
**Priority**: Medium
**Umbrella**: #4844
**Blocked by**: #4845 (live run card: "Card only" is safe only once the card carries the state the suppressed reply used to carry)
**Design mock**: `prds/mockups/4845-slack-live-run-card.html`, tab "Notifications & digest", the preference list (open the file in a browser). The mock is the presentation reference; the PRD text wins where it specifies. Small deviations for consistency are expected; larger ones go in the PR body under `Mock deviations`. Known deviations, decided here: preferences are edited in web Settings and the CLI, not on App Home (#4848 may link to them); decisions and owner-action holds have no "Card only" choice (D2). Quiet hours and the digest rows of that tab belong to #4850.

## Problem

Every Slack-linked owner gets the same stream: a thread reply for each milestone, each pause and resume, each health nudge, every terminal state, plus account and automation DMs. The only control is the all-or-nothing `slack_notify` switch (`PUT /api/me/slack/notify`, `api/internal/handler/routes_slack.go`). An owner running several scheduled runs is pinged repeatedly for events the live card (#4845) already shows silently, and cannot keep decisions and failures loud while making progress quiet.

## Outcome

Each owner chooses, per informational event class, whether uzi pings them in the run thread or only updates the card. Anything that asks the owner to act keeps its one actionable message. With no preferences saved, behaviour is byte-for-byte today's.

Acceptance examples:

1. Owner with no saved preferences: a run advances 1/3 → 3/3 milestones and completes. The thread receives exactly the replies it receives today (milestone lines, completion) and the card updates. A golden test over the full event sequence matches the pre-change post list.
2. Owner sets Progress = Card only. The same run posts no milestone line and no timed-limit pause or resume line; the card shows the milestone count and the park line. A publication hold that needs the owner's Resume still posts its "Needs your attention · publishing held" reply. The completion reply still pings (Outcome = Ping me).
3. Owner sets Automation = Off. A `ci_autofix_halted` halt posts no DM, its durable row is marked handled-by-preference on the first attempt and again on any redelivery claim, and the redeliverer never posts it; its `notifications` row is still written. A notification whose kind the map does not know is posted as today.

## Out of scope

- Quiet hours and the daily digest (#4850). Until #4850 ships, Automation offers Ping me / Off only; the web Automation select has no "Digest only" (a known mock deviation).
- Editing preferences on App Home (#4848 may link to Settings).
- Channel delivery, per-repo or per-schedule preferences, per-run snooze.
- Changing what the card shows (#4845) or adding controls (#4846, #4847).
- The `notifications` table is unchanged (the in-app inbox over it was retired, #1650); preferences govern Slack only.

## Modules and seams

### 1. Event classes (new, `slacksvc/notifyclass.go`)

- **Interface**: `classOfThread(event) Class` for run-thread posts and `classOfKind(kind string) Class` for `PublishNotification`. Every producer, audited one by one:

| Class | Producers today | Choices | Default |
|---|---|---|---|
| `decision` | plan body + gate card (`handleGate`), question card (`handleQuestion`) | none: always posted | posted |
| `attention` | publication hold needing Resume (`notifier_publication.go`, "Needs your attention · publishing held"), every `paused` reply: iteration-budget hold (`iterationHold`), weekly-reserve pause (`weeklyReserveHold`), provider hold, and the generic owner pause (D10); an untimed provider-gateway `limit_wait` park and a usage-limit park carrying the weekly-limit reason and fix (D15); a terminal reply that carries the code-cross-check advisory (`withCodeCrossCheckAdvisory`, `notifier_state.go`, issue #3813) or whose advisory read failed (D15); a scope-capped completion (D8); a resume line naming a credential switched during the park (D11) | none: always posted | posted |
| `outcome` | terminal thread replies from `renderThreadBlocks` without the advisory and not scope-capped (completed, failed incl. needs-landing, cancelled, plan_rejected) | Ping me / Card only | Ping me |
| `progress` | `handleMilestone` lines; timed self-resuming `limit_wait` pause lines (`recordLimitPause`); every resume line without a credential switch (`handleLimitResume`, D11); "Publishing paused · forge unreachable" and "Resumed · publishing again" lines | Ping me / Card only | Ping me |
| `health` | health nudges (`notifier_health.go`: stalled, looping, near timeout, waiting for worker, approval idle) | Ping me / Card only | Ping me |
| `automation` | kinds `schedule_error` (scheduled run paused, `schedsvc/scheduler.go`), `selfimprove_skipped` (`schedsvc/self_improve.go`), `ci_autofix_halted` (`poller/ci_autofix.go`), `mr_rework_halted` (`poller/mr_review_watch.go`), `judge_review` (`handler/judge_worker.go`) | Ping me / Off (#4850 adds Digest only) | Ping me |
| `account` | `vault_locked`, `early_limit_reset` (Anthropic and Codex), `weekly_limit_warning`, `guardrail_override_decided`, `guard_role_excluded`, `custody_episode`, `health_episode`, and every kind the map does not know (link-confirm and test DMs are not in the map at all: see D14) | none: always posted | posted |

- **Out of the map, never suppressed** (D14): root/card posts and replacements, gate-close edits, chat conversation posts, ephemerals, link-confirm and test DMs.
- **Rule for Card only**: a class is configurable only if the card (#4845) shows the same fact and no action is needed (the same-fact boundary, D19). Anything an owner must act on (`decision`, `attention`) keeps its one actionable message; the extra reminder (approval-idle nudge) is `health`. An advisory reply is `attention` because #4845's final card does not carry the advisory.
- **Exhaustiveness**: a fixture list beside the map enumerates every `Kind:` passed to `notifysvc.Notification{…}` in the tree; a test fails when a new kind is not in the map. Unknown at runtime = `account` (loud, today's behaviour), never Off.
- **Card only suppresses the thread post and nothing else**: the card edit still happens, and store markers (`recordLimitPause`, `milestones_notified_completed`, `ClearSlackRunLimitPause`, publication park stamps) advance exactly as if posted, so switching back to Ping me never replays suppressed milestone or pause lines (terminal and health events are covered by D9).

### 2. The kind reaches the notifier on every path

- Today `notifysvc.SlackRender` (`notifysvc/service.go`) carries no kind, so the notifier cannot classify a `PublishNotification`.
- Initial publish: the shared helper `publish(ctx, row, n, durable)` (`notifysvc/service.go:290`), which both `Notify` (`:215`) and `PublishPersisted` (`:243`) call, sets a new `SlackRender.Kind` from `row.Kind` (falling back to `n.Kind`), so a caller that persists in its own transaction and publishes later through `PublishPersisted` classifies exactly like `Notify`; `notifyEvent` carries it.
- Durable redelivery: `ClaimPendingSlackNotifications` (`store/queries/notifications.sql`) adds `kind` to its `RETURNING` (the column already exists on every row, pre-upgrade rows included); `Redeliverer.Pass` (`notifysvc/redeliver.go`) sets `Kind` on the rebuilt render. The stored `slack_render` JSON is unchanged, so no row needs a backfill.
- The notifier resolves the class from `Kind` at drain time (preferences can change between claims). Empty or unknown kind is `account`.
- **Suppressed durable rows**: when the class is Off, the notifier settles the row with the sibling query `MarkNotificationSlackSuppressed` (same first-writer-wins predicate as `MarkNotificationSlackDelivered`), which sets `slack_delivered_at` and `slack_suppressed_reason = 'preference'` (additive nullable column), so the claim query stops selecting it and the record says why (D13); Ping me keeps today's at-least-once delivery.

### 3. Preferences store and API (new)

- Migration (additive): table `slack_notify_prefs` (`user_id` PK → users ON DELETE CASCADE, `outcome`, `progress`, `health`, `automation` text with CHECK enums, `updated_at`). No row = defaults. Values `ping` / `card_only` / `off`; the CHECK for `automation` already admits `digest_only` so #4850 needs no constraint rewrite, but the API refuses it until #4850. `decision`, `attention` and `account` have no column.
- `GET /api/me/slack/prefs`, `PUT /api/me/slack/prefs` under `/me/slack`, own user only, on `requireUser`: a session cookie (with CSRF) or a `uzc_` CLI token, so `uzi settings slack` works; a read-only admin (`uza_`) token is refused on PUT. The four existing `/me/slack` routes stay cookie-only (D7, owner decision O1, 2026-11-30). PUT is a partial update: an omitted class keeps its stored value. PUT validates enums per class; unknown fields refused. DTO change = Go struct + `fixtures/api-contract` (re-recorded) + `web/src/lib/apiTypes.ts`.
- `slack_notify = false` remains the master switch and overrides every class.
- **Read cost**: the notifier loads a user's prefs once per drained event (one PK lookup), never per message.

### 4. Surfaces

- Web: Settings → Notifications (`web/src/components/SlackNotifications.tsx`) gains one select per configurable class, with the class descriptions from the mock, and a line naming what always pings (decisions, owner-action holds, account notices).
- CLI: `uzi settings slack get|set --outcome card-only --progress card-only --health ping --automation off`, following `api/cmd/uzi/settings_reserve.go` (registered in `newSettingsCmd`, `settings.go`); `uzi settings get` shows a one-line summary. Update `docs/cli.md`.
- Docs: `docs/slack.md` gains "Choosing what pings you" with the class table; run `task docs:sync` and commit the mirror.

## Testing decisions

- **Default parity** (load-bearing): drive the notifier through a recorded event sequence covering every class with no prefs row and with an explicit all-defaults row; the posted-message list equals the pre-change golden. Watch it fail by flipping one default.
- Class map: table test per producer in the audit table; exhaustiveness test over the kind fixture; an unknown kind posts.
- Card only: markers advance while nothing posts; switching back posts only new events; an advisory terminal reply and a publication hold still post with every class on Card only.
- Kind propagation: `Notify` and `PublishPersisted` both reach the notifier with `Kind` set (a unit test per entry point); a durable row inserted before the change (kind column only) redelivered with Off is marked `preference` and not posted (LiveDB in `store` / `handler`, both in `e2e/run-store-it.sh` PKGS).
- Handler: own-user only, enum validation, `digest_only` refused, contract fixture. CLI: flag parsing and render. Web: Vitest for the form.
- **In-run boundary** (AGENTS.md "Run economy"): `task check:api`; `go test -race -count=1` on `slacksvc`, `notifysvc`, `handler`, `store`, `api/cmd/uzi`; `task check:web` plus `SlackNotifications.test.tsx`; `check:migration-numbering`, `check:migration-additive`, sqlc regenerate, `check:api-v1-compat` if it flags, `docs:sync` + `check-docs:web`, `check:changelog-entry`. Full `test:api`, `test:web`, `gate:repo` and the LiveDB sweep stay pending exact-head PR CI.

## Milestones

### M1: Classes, preferences and Card only, end to end
Blocked by: none inside this PRD
- Class map + exhaustiveness test, kind propagation on publish and redelivery, prefs store + migration, GET/PUT, notifier gating, suppressed-durable marking, web form, CLI, docs + `docs:sync`.
- Acceptance: examples 1-3; default-parity golden red on a flipped default, green otherwise.

Delivered: M1 shipped as four reviewed slices on the #4849 branch: store (migration 00585, prefs queries, `MarkNotificationSlackSuppressed`, `park_suppressed_at`), notifier (class map, gating, suppressed-durable settling), API (`GET/PUT /api/me/slack/prefs`), surfaces (web Settings → Notifications, `uzi settings slack`, docs).

Landing obligations (not milestones, still pending): exact-head PR CI for the full `test:api` / `test:web` / `gate:repo`; migration renumbered above the live head.

## Decision Log

- **D1 Defaults equal today.** No row means current behaviour; the parity golden pins it. Rejected: quieter defaults (changes existing functionality without the owner choosing it).
- **D2 Decisions and owner-action holds are never suppressed.** Gates are thread-only, and a publication hold or reserve pause waits for the owner. Rejected: a Card-only choice for them. (#4850 may let decisions wait out quiet hours, opt-in.)
- **D3 `account` is not configurable.** Credential, vault, custody and admin notices protect runs and secrets. Rejected: an Off switch (silent credential failures).
- **D4 Card only advances markers.** Otherwise re-enabling Ping me would replay every suppressed milestone and park line. Rejected: skipping the whole handler.
- **D5 Kind from the row, not the stored render.** The `kind` column already exists on every notification, so redelivery of pre-upgrade rows classifies correctly with no backfill. Rejected: adding kind to `slack_render` JSON (old rows would lack it and fall back loud).
- **D6 Split from quiet hours and digest.** Preferences are independently valuable and the combined PRD tripped the large-PR alarm. Quiet hours and digest are #4850, blocked by this PRD.
- **D7 Prefs routes on `requireUser` (O1, owner 2026-11-30).** The §4 CLI needs a `uzc_` token; `admin_ro` is refused on PUT. Rejected: cookie-only (would break `uzi settings slack`).
- **D8 Scope-capped completion always posts (O2, owner 2026-11-30; code cites it as D-l).** The card shows the milestone count but not that an operator narrowed the scope.
- **D9 No markers for terminal and health events (O3, owner 2026-11-30).** Switching back to Ping me never replays history by itself; an old terminal or health event independently redelivered afterwards follows the current preference. Rejected: new markers.
- **D10 Every paused hold is attention (D-a)**, the generic owner pause included: it waits for Resume.
- **D11 Resume lines (D-b, D-n).** A resume without a credential switch is progress; one naming a credential switched during the park is attention, since the card does not show the switch.
- **D12 Read error or no row means the defaults (D-c).** Ping, never quieter.
- **D13 `MarkNotificationSlackSuppressed` is a sibling query (D-d)**, not a parameter on `MarkNotificationSlackDelivered`, so existing callers are unchanged.
- **D14 Out of the class map and never suppressed (D-e):** root/card posts and replacements, gate-close edits, chat conversation posts, ephemerals, link-confirm and test DMs.
- **D15 Owner-needing parks and unreadable advisories are attention (D-f, D-g, D-h):** an untimed provider-gateway park, a completion whose advisory read failed, and a usage-limit park carrying the weekly-limit reason and fix.
- **D16 Suppressed timed park reply (D-i).** Stamps `park_suppressed_at` with the pause marker in one statement; a later delivery of the same episode (equal `status_since`) skips the reply while it is still progress-class; an attention reply posts.
- **D17 Automation Off failure model (D-j, D-k).** The current attempt reads prefs at drain time; once the suppression mark commits the row is never claimed again; an attempt already queued follows the preference at its own drain. Guarantees hold for an API process crash or restart with the database up; no storage-loss claim. During a rolling deploy old pods ignore prefs.
- **D18 Card only needs the live card (D-m)** and a carded run kind, else Ping. The card is a best-effort refresh of current state, so a short pause that ends before the next refresh may never show.
- **D19 Same-fact boundary (D-o).** Card only may drop supplementary detail on an event the card shows (rate-limit window name, pause count wording, a nudge's cause sentence, checkpoint age, the extend suggestion); anything naming a fact the card lacks stays loud.
- **D20 Marker order (D-p).** Markers keep today's post-then-mark order with a no-op standing in for the post; the no-replay promise starts when the marker commits (at-least-once, as today).
