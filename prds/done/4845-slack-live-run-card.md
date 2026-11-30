# PRD #4845: Slack live run card

**Issue**: #4845
**Umbrella**: #4844
**Status**: Done (2026-11-29; M1 to M4 implemented and reviewed on `agent/issue-4845`; live Slack rendering checks are the maintainer's, #4851)
**Priority**: Medium
**Blocked by**: none (lands before or after #4847; see "Landing with #4847")
**Design mock**: `prds/mockups/4845-slack-live-run-card.html` (open it in a browser; tabs "Live run card", "All states", "Today vs proposed"; yellow notes name each element's block and data source, the "Annotations" toggle hides them).

The mock is the presentation reference: layout, order, glyphs, wording. Implement it, not only this text. Small deviations for consistency with the existing Slack rendering (`api/internal/slacksvc/mrkdwn.go`, the emoji-plus-word rule of PRD #268) are expected. A larger deviation (a dropped element, a different layout or information) only when necessary, listed in the PR body under `Mock deviations` with its reason; an absent list claims parity. Validation compares rendered Block Kit JSON goldens with the mock's states and the PR carries that evidence. This text wins where it specifies; the mock governs what the text leaves out. The mock's controls (Cancel, Extend), modals, App Home and preferences belong to later children of #4844.

## Problem

A run owner who follows a run from Slack sees one root message per run: status emoji and word, issue title, `🧩 done/total milestones`, the MR link and "Open in uzi" (`rootBlocksLabelled`, `api/internal/slacksvc/notifier_state.go`). During a long run Slack cannot tell them how far it is, what it is doing, how much of its time budget is used, which harness and model it runs on, or what it has cost. The web, CLI and TUI show all of this from one server read (`RunDTO.progress`, `current_activity`, `usage`, budget fields); Slack reads none of it, because the notifier renders from its own narrow query (`GetSlackRunContext`, `api/internal/store/queries/slack.sql`).

Three defects matter before more run data goes to Slack:

- **Stale recipient.** The notifier resolves the owner's current Slack id (`GetSlackDeliveryForUser`) and opens that DM, but edits and replies through the stored anchor's `channel_id`. After a relink to another Slack member the anchor still points at the old member's DM.
- **Deactivated owners still receive DMs.** `GetSlackDeliveryForUser` has no `is_active` predicate, unlike the inbound chokepoint `GetConfirmedUserBySlackID`. Maintainer decision (2026-11-29): delivery requires an active account.
- **No rate discipline.** Root edits have no budget and no "unchanged, skip" check (except the account-cooldown case), two code paths write the root (`handle` in `notifier_state.go`, `updateRoot` in `notifier_health.go`), and a full bounded queue drops events with no reconciliation (`notifier.go`).

## Outcome

The run's root message becomes a live run card: one message, edited in place (edits never notify), showing the run's current state from the same server read the web uses. Thread replies (plan, gate card, question, milestone lines, health nudges, terminal reply) keep today's behaviour and are the only actionable surface; the card is read-only.

Acceptance examples:

1. A Claude run on `acme/api#4812` with 5 frozen milestones, 2 complete, milestone 3 active, the owner's now-summary setting on. Within about 20 s of the worker posting a progress note (capacity permitting, see module 4) the card shows: `▶️ Running · acme/api#4812 · <title>`; a bar line `██████░░░░░░ 46% · Milestone 3 of 5 · <M3 title> · implement`; the note as a quote; `Last activity <time> · coder · Edit · api/internal/forge/webhook.go`; a context line with `Started <date token>`, `42 of 120 min budget used`, `Claude · opus-5-5`, `1.24M in · 84k out`, `$4.31 est.` (because `cost_status=metered`) and the PR link; a plan block of 5 tasks (2 complete, 1 in progress, 2 pending); a footer `Updated <date token> · Open in uzi`. None of these edits raises a Slack notification.
2. The same run on a subscription credential shows tokens and `subscription`; with `cost_status=unreported` it shows `cost unavailable`; with no usage rows yet it shows no usage segment, never `$0`.
3. While the run is `awaiting_approval`, the owner relinks Slack to another member. The next refresh posts a fresh card in the new verified DM, re-posts the plan and the gate card in its thread, and stops writing the old message; a press on the old gate card gets "already handled". The same holds while `awaiting_input` (the question card is re-posted). A deactivated owner gets no further Slack calls.
4. 60 runs are active. Card edits stay within the `chat.update` budget (40 per minute); gate, question and terminal changes are applied before telemetry refreshes; a 429 defers all card edits until its `Retry-After` and then writes each card's latest state once; posting a gate or question never waits for a card edit.
5. The run completes. The card becomes the final card (`✅ Completed`, milestones, duration, final usage, PR link; partial or scope-capped completion and cancellation with an existing PR keep their current labels). Later post-terminal state changes (needs landing, a cancelled run's existing PR, status changes published after the terminal state) still re-render it; telemetry and the sweep no longer touch it. A publication hold is never terminal (it parks a running or queued run in `recovery_wait`), so it renders the live park card with its "publishing held" label and is not a final card (D29).

## Out of scope

- Buttons on the card (#4846), modals and question buttons (#4847), App Home (#4848), notification preferences (#4849), quiet hours and digest (#4850). The gate stays thread-only (`gatekeeper.go` authorizes a press by `gate_ts`).
- PR CI status (no run read carries it; `LatestMRPipeline` is a separate forge read; parked in #4844).
- Per-milestone timings, commit links, failing-milestone verdicts, named tests (not persisted per milestone).
- Removing milestone thread replies (#4849 adds a preference; defaults unchanged).
- Chat runs (their own surface, PRD #191) and the kinds Slack already suppresses from run-state DMs (`cross_check` children, `judge`, `self_improve`).
- A run whose very first Slack event was dropped before any root existed: as today, its first post happens on its next transition. The sweep reconciles anchors only.
- Slack streaming and Agent Sessions (parked in #4844).

## Modules and seams

### 1. Run detail read without an HTTP request (prefactor)

- Extract the body of `Handler.GetRun` (`api/internal/handler/runs_lifecycle.go`) into exported `func (h *Handler) RunDetail(ctx context.Context, viewer store.User, runID uuid.UUID, opt RunDetailOptions) (apitypes.RunDTO, error)`.
- `RunDetailOptions` carries the HTTP-only inputs explicitly: `ReconciliationBeforeGateRevision *int64` (parsed and 400-validated in `GetRun`, as today), `OwnerOnly bool` (read through the owner-scoped run query even when the viewer is an admin), `ForCard bool`.
- Errors are typed (`ErrRunNotFound`, `ErrRunDetailInternal` wrapping the cause) so `GetRun` keeps its exact status codes and its size-capped `writeOwnerRun`; existing handler and contract tests pin the wrapper.
- `ForCard` skips the overlays `cardView` never reads and the ones whose failure must not blank a card: semantic gate and drift, completion-pending, disk size, salvage, landing state, live milestone lanes, Codex account actions, forge cooldowns. It keeps progress, revising, current activity and phase, now note, lead config, queue reasons, usage totals and publication intents. The implementer keeps that list next to `cardView`.
- Test: a handler `*LiveDB` test (package `handler` is in `e2e/run-store-it.sh` PKGS) builds runs in each progress state and asserts the `cardView` projection of a `ForCard` read equals the projection of a full read.

### 2. `slacksvc.RunCardSource` and `cardView`

- `slacksvc.RunCardSource` interface: `RunCard(ctx context.Context, ownerID, runID uuid.UUID) (apitypes.RunDTO, error)`. `Notifier.SetRunCardSource(src)` is called in `api/cmd/server/main.go` after the handler is built and before `slackNotifier.Run` starts. A nil source keeps today's root rendering, so existing notifier tests keep their meaning. The adapter loads the owner and calls `RunDetail(..., RunDetailOptions{OwnerOnly: true, ForCard: true})` with `IsAdmin=false`. No new import edge (`handler` already imports `slacksvc`; the adapter lives in `main.go`).
- `cardView` is an allowlisted projection; nothing else reaches Slack:
  - identity: status, stop kind, issue ref and title, MR web URL and iid; status, hold, park and health labels reuse the notifier's existing classifiers (`statusGlyph`, `healthRootLabel`, `publicationParkOf` in `notifier_publication.go`, `iterationHold`), pinned by projection tests;
  - progress: `state`, `pct` (only when state is `percent`), `milestone_done/total`, active milestone title (looked up in `milestones` by `active_milestone_id`), `phase`, `now_note.text` (present only when the API set it);
  - activity: `current_activity` {agent, agent_label, tool, detail, at}; the newest recorded tool frame, always shown with its own time;
  - timing: `first_started_at`, `budget_used_seconds`, `budget_total_seconds`, `deadline_at`;
  - engine: `harness`; model from the current lead-config phase (implement if present, else plan, only when `Current` is true): `observed_model` when present, else `requested_model` labelled "configured", else harness alone;
  - usage: total input (input + cache read + cache creation), output, `cost_usd`, `cost_status` (a lagging rollup of result frames and progress-note folds); `usage_estimated_tail` is not shown;
  - milestones: frozen ids, titles, completed and in-progress sets.
- Absent data drops its segment; nothing renders a placeholder value.

### 3. `cardBlocks(cardView, base) (blocks, fallback)`

- Pure function. Blocks: a section (status line); a `rich_text` block with a `rich_text_preformatted` 12-cell bar (`█`/`░`) followed by a `rich_text_section` with the percent and state as words; an optional quote section (now note); a context (last activity); a context (start, budget, engine, usage, PR); the plan; a context footer.
- Times are Slack date tokens (`<!date^unix^{date_short_pretty} {time}|fallback>`), never "N min ago": start, deadline, last activity and the footer's `Updated` render in each viewer's timezone and do not change while nothing happens. Budget used comes from the DTO.
- States: queued (queue reason and queue age, no position), planning (no bar, note or plan), percent, waiting (a gate or question line ending "in the thread ↓", no buttons), parked or limit wait ("Retry eligible at" only for a timed park), stalled (milestone count, no percent), the existing paused and hold variants, terminal (module 5).
- Plan wire shape (slack-go v0.36.0 is pinned on `main`): the plan is marshalled by a local type so the JSON is exactly Slack's documented shape and is pinned by a golden:
  `{"type":"plan","block_id":"plan-<hash>","title":"Milestones 2/5","tasks":[{"task_id":"M1","title":"…","status":"complete"},…,{"task_id":"M4","title":"…","status":"pending"}]}`.
  Every task carries a status (`complete`, `in_progress`, `pending`). Slack's published static status list names only `in_progress`, `complete` and `error`; `pending` is documented for streaming. Sending `pending` in non-streamed `chat.postMessage` / `chat.update` calls is a verified production precedent (the colleague bot that inspired this epic does it), backed by the deterministic `invalid_blocks` fallback below; the maintainer re-verifies on a real workspace (acceptance issue). Slack asks for a fresh plan `block_id` on every message update, so `block_id` is `plan-` plus a per-write nonce. It is generated at write time, outside the fingerprint (which strips every `block_id`); goldens pin a fixed nonce through an injected generator.
- At most 49 tasks: a window that always contains the active milestone, then an overflow context line outside the plan (`…and N more`).
- Fallback: when Slack answers `invalid_blocks` for a payload with a plan, the writer retries once with the plan rendered as a rich_text bullet list and remembers "no plan blocks" for the process lifetime (logged once).
- Untrusted text: issue title, note, activity fields, milestone titles, model strings and failure reason pass `ScrubSecrets`, are rune-bounded (note 120, detail 200, titles 150, model 60) and are emitted as plain-text rich_text elements or `EscapeMrkdwn`-ed mrkdwn. No mention, link or markup is ever built from them; URLs are app-authored (`base` + run id; the MR URL only when https, as today).
- Fallback text: one short line (`Running · acme/api#4812 · 46% · milestone 3 of 5`).

### 4. One root writer, refresher and budget

- **One writer.** `handle` (`notifier_state.go`) and `handleHealth` / `updateRoot` (`notifier_health.go`) stop writing the root directly once a source is set: they mark the run dirty at immediate priority and keep their thread posts. The card writer is the only code that posts or edits the root. The account-cooldown path's skip folds into the fingerprint check.
- **Marks** carry no content:
  - immediate: state and health events, gate or question opened or closed, terminal, post-terminal labels;
  - telemetry: `PublishMessage` with kind `tool_use`, `progress_note` or `result`, for any run. The mark is taken before the `chatRelevantKind` filter (`chatpost.go`) and before the `chatDecided` skip, then the existing chat path continues unchanged. The hot path is a `sync.Map` dirty set plus a one-slot wake channel (a full channel is fine; the set holds the mark).
- **Writer loop.** A goroutine separate from the serial notifier drain (`Notifier.Run`), so card writes never delay gate, question or thread posts. Immediate marks go first; a telemetry mark waits until 20 s after that run's last card write; one write in flight per anchor; every write re-reads `RunCard`, so older marks collapse into the latest state.
- **Never sleeps on a limit.** On `*slack.RateLimitedError` (slack-go `misc.go`, carries `RetryAfter`) the writer sets a method-wide `notBefore`, keeps the marks and arms a timer; nothing blocks a queue.
- **`slackBudget`:** generic per-method buckets with a priority admission API (`Admit(ctx, method, priority) (release, error)` or equivalent); this PRD registers `chat.update`, and later children register their own methods and priorities (#4848 `views.publish` and `chat.getPermalink` at lowest priority, #4850 `chat.postMessage`). A process-wide token bucket per Slack method. The api is a hard singleton (chart `deploy/chart/values.yaml`), so in-process is correct. `chat.update`: 40 per minute, shared by every `chat.update` caller in `slacksvc` (card, gate-card close, question-card edits, chat placeholder edits). Admission order: decision > terminal > status > telemetry. `chat.postMessage` keeps today's path and never waits on this bucket (#4850 adds its own bucket).
- **Wake at a time.** `WakeAt(runID, t)` arms a one-shot immediate mark at `t`, keyed by an identity the caller supplies (a deadline value, say). A consumed key is not re-armed. Exposed for #4846 (Extend near the deadline); this PRD uses it for nothing else.
- **Reconcile sweep** every 60 s catches dropped events and restarts:
  - eligible anchors: the run's kind is not chat, `cross_check` child, `judge` or `self_improve`; within those, any of:
    - the run is not terminal (deliverable or invalidated anchors; invalidated ones are replacement recovery);
    - the anchor was already managed (`card_fingerprint` set), its persisted run is terminal, and `card_final_at` is null: a dropped terminal event or a failed final edit is caught here.

    Historical terminal anchors that were never carded stay excluded;
  - candidates: the run's `last_seq` is above `card_seq` (the run-message seq last rendered), or its status or health differs from what was rendered, or `card_checked_at` is older than 10 minutes;
  - fair: ordered by `card_checked_at NULLS FIRST`, at most 100 per sweep, and `card_checked_at` advances on every check whether or not an edit happened (also for failures and ineligible rows), so no prefix starves the rest;
  - the sweep only marks; the writer reads, renders and writes.
- **Fingerprint:** sha256 over the fallback and blocks JSON with every `block_id` removed. An equal fingerprint makes no API call. The footer's `Updated` token is the newest data timestamp (max of status-since, current activity `at`, now-note `at` and usage update), never the render time, so an unchanged run re-renders byte-identically.
- **Root creation and decision posts:**
  - The writer is the only code that creates or replaces a root.
  - After it creates or swaps an anchor, it enqueues a `threadReconcile` event to the drain, so the existing gate and question paths run there (D32).
  - A drain thread write (gate, question, milestone, park, terminal reply) that finds no anchor, or a `VerifiedDM` mismatch, does not post. It marks the run immediate for the writer and returns. The state-derived re-post restores the decision once the writer has an anchor.
  - This covers a gate or question that is the very first Slack event for a run, and an owner who links Slack while the run is `awaiting_approval`.
- **Thread reconciliation.** A missing decision (`awaiting_approval` with no `gate_ts`, or `awaiting_input` with no `question_ts`) and a pending gate-card close (`gate_close_pending`, set when a close was denied or failed) are thread work, not root work.
  - The writer checks them after every write or skip, and the sweep treats them as candidates.
  - Either way it enqueues an explicit `threadReconcile` event to the drain, even when the root's fingerprint is unchanged and no root edit happens.
  - The drain runs the existing gate, question or close path for that event and clears `gate_close_pending` on success.
- **Non-blocking admission inside the drain.** Callers that run in the serial drain (gate-card close in `handleGate`, chat placeholder edits in `chatpost.go`) use `TryAdmit`, which never waits.
  - A denied gate-card close sets `gate_close_pending` and is retried through thread reconciliation.
  - Chat edits run at decision priority with no retry map; the chat's next frame re-edits, and a denied chat final edit is logged (D22).
- **Latency is best effort:** about 20 s for telemetry and immediate for decisions while the budget allows. With more busy runs than 40 edits per minute can serve, telemetry refreshes stretch evenly, decision and terminal edits keep priority, and every card reaches its latest state once capacity returns.
- **Resource bounds:** the dirty set holds at most one entry per run id; `RunCard` reads per minute are at most admitted writes plus 100; untrusted strings are bounded as in module 3; no goroutine per run; `OpenDM` results are cached per resolved Slack id (invalidated on link change).

### 5. Verified delivery, anchor replacement and the final card

- **Delivery gate.** `GetSlackDeliveryForUser` gains `is_active = true` (maintainer decision 2026-11-29). It has three callers: run state (`notifier_state.go`), health (`notifier_health.go`) and durable notices (`notifier_notify.go`); for the last, a deactivated owner's pending notices are marked delivered and dropped. `ListUsersNeedingVaultLockNotice` (`user_vaults.sql`) documents "the same gate" and gains the same predicate.
- **`VerifiedDM(ctx, ownerID) (channel string, ok bool)`** resolves the current deliverable recipient and opens (or reuses the cached) DM. Every root, card and thread write for a run first calls it and compares `anchor.channel_id`.
- **Fenced writes.** Every store update of per-run Slack state (card fields, `gate_ts`, `gate_state`, `question_id`, `question_ts`, milestone and park markers) carries `WHERE run_id = $1 AND channel_id = $2 AND root_ts = $3`; zero rows means the anchor moved and the caller stops.
- **Replacement** on a channel mismatch:
  1. set `delivery_invalidated_at` on the current anchor, fenced by its coordinates. Inbound handlers already resolve the anchor by thread and compare channel and `gate_ts`; an invalidated anchor resolves to "already handled";
  2. post the new root card in the verified DM;
  3. compare-and-swap the anchor from the old to the new coordinates. On a lost swap, delete the just-posted message (best effort) and stop.

  If step 2 fails, or the process exits between steps, the row stays invalidated. The sweep selects invalidated anchors as recovery candidates (module 4) and runs steps 2 and 3 again, while inbound handlers keep treating the row as inert.

  The swap resets `gate_ts`, `gate_state`, `gate_generation` and the stored gate revision. `handleGate` dedupes on generation and revision (`notifier_state.go`), so clearing `gate_ts` alone would suppress re-posting the same plan. It also resets `question_id`, `question_ts`, the card fields and `delivery_invalidated_at`. It keeps `milestones_notified_completed`, `limit_paused_at` and `park_kind`, so old thread lines are not replayed. #4847's answer receipt is keyed by `(run_id, question_id)` in its own table and survives a replacement.
- **Anchor-moved hook.** A successful swap calls registered `OnAnchorMoved(runID, old, new)` listeners after commit (none in this PRD; #4848 evicts cached permalinks with it).
- **Re-post the open decision.** Recovery is derived from state, so it also works when the replacement is found by the sweep and when the decision post fails after the root post succeeded. If the run is `awaiting_approval` and the anchor has no `gate_ts`, the existing gate path posts the plan and the gate card again. If the run is `awaiting_input` and the anchor has no `question_ts`, the existing question path posts the question card again. The sweep treats both conditions as candidates.
- **Final card.** A terminal status renders the final card. After a successful write `card_final_at` is set: telemetry marks and the sweep then ignore the run, while immediate post-terminal events still re-render it. Those events are today's post-terminal root changes: needs landing, a cancelled run with an existing PR, and status changes published after the terminal state (`PublishState`). Each one has a test. A publication park or hold (`publicationParkOf`, `notifier_publication.go`) requires status `recovery_wait` and the park queries move only a running or queued run, so it is never terminal: it renders the live park card with its "publishing held" label and never sets `card_final_at` (D29). Today's terminal thread reply is unchanged.
- **Upgrade path.** At deploy time the sweep picks up anchors of non-terminal runs and edits them into cards. Terminal runs are never touched.

### 6. Store

- `Poster` gains `DeleteMessage(ctx, channel, ts)` (slack-go `DeleteMessageContext`) for the lost-swap cleanup.
- An additive migration on `slack_run_messages`: `card_fingerprint text`, `card_seq bigint`, `card_rendered_status text` (status plus health, as compared by the sweep), `card_checked_at timestamptz`, `card_final_at timestamptz`, `delivery_invalidated_at timestamptz`, `gate_close_pending boolean NOT NULL DEFAULT false`.
- New fenced queries: record render, record check, set final, list sweep candidates (joined with `runs`), invalidate, swap coordinates.
- The migration number is a draft; it is renumbered at landing (`task migration:renumber`). Then run sqlc regeneration (`cd api && ../scripts/sqlc.sh v1.31.1 generate`) and `check:migration-additive`.

### 7. Docs and content minimization

- `docs/slack.md` "what uzi sends": the card's fields (progress, now note, last activity, time, harness and model, tokens and cost) join the existing status metadata, plan bodies and question text, always to the owner's own DM, and deactivated accounts receive nothing. Update the content-widening paragraph in `ARCHITECTURE.md` "Slack integration" the same way. Run `task docs:sync` afterwards.
- No route or DTO change, so no CLI or web change.

## Landing with #4847

#4845 and #4847 share `notifier_state.go`, `notifier.go`, `store/queries/slack.sql`, the generated `slack.sql.go` / `models.go`, `main.go`, `docs/slack.md` and its embed mirror, and `ARCHITECTURE.md`. Each ships one additive, independently usable migration. Whichever lands second rebases, renumbers its migration, regenerates sqlc and the docs mirror instead of hand-merging generated files, and owns these couplings:

- #4847's question and gate posts and edits go through `VerifiedDM` and the fenced writes;
- #4847's `chat.update` calls go through `slackBudget` at decision priority;
- #4847's receipt table is untouched by anchor replacement, and its legacy reply states (`revise_pending`, `reject_pending`) reset with `gate_state`.

Tests for a relink while awaiting approval and while awaiting input exist in whichever PRD lands second, in their combined form.

### Implemented on the combined branch

Both PRDs landed on one branch, so the couplings above are implemented, not deferred:

- Question and gate edits go through the verified DM with a fresh anchor re-read per operation, at decision priority. A direct reply falls back to an ephemeral message. A modal verdict or answer gets a verified async notice: at most one queue offer to a bounded notice worker after the ACK attempt; delivery is best-effort (dropped and logged when the notice worker is full).
- Claims, gate and answer preconditions are fenced against invalidated delivery.
- A held claim is reconciled before an anchor swap, and the swap refuses a live claim.
- The decided revision is recorded inside the claimed verdict's transaction and survives a swap.
- The swap leaves the receipt table untouched and resets `gate_state` (including the legacy pending states) and the claim columns. A held `submitting` claim is never reset by the swap: it is reconciled first, and the swap refuses while it is held, so a committed verdict keeps its decided revision.
- A claim and a pending gate close exclude each other. The close is bound to the exact gate it closes and is repaired if the run returns to that gate.
- Sweep recovery treats a NULL revision as zero, skips decided revisions and reconciles stale claims.
- `SetOnDecision` covers modal verdicts and question actions.
- Combined relink tests (awaiting approval, awaiting input) exist.

Accepted residuals:

- A card-writer swap between the final anchor re-read and the Slack HTTP call can leave a stale edit on the old message.
- A crash between the post and the swap leaves an orphan root message.
- A question-card refresh held only in memory is lost on a crash; a later press gets "Already submitted".
- A notice is dropped (and logged) when the notice worker is saturated.
- In the no-live-card (uncarded) mode, a skipped close edit leaves the old card's buttons; a press gets "already handled".

## Testing decisions

- Goldens for `cardBlocks` (`api/internal/slacksvc/testdata/card_*.json`), one per mock state, including the exact plan JSON. Plus hostile-input cases asserting on emitted text, never counts:
  - a title with `<!channel>`, `*bold*` and `<https://evil|x>`;
  - a token-shaped string, built from pieces in the test source so `check:token-literals` and gitleaks stay quiet;
  - a 10 KB note;
  - a lone surrogate.
- Writer and refresher tests with a fake clock and a fake poster (follow `notifier_test.go`):
  - 10 telemetry marks in 5 s produce one write; the 20 s floor holds;
  - immediate marks have priority;
  - a 429 defers without blocking the drain;
  - an unchanged fingerprint skips the write;
  - sweep fairness: a failing prefix does not starve later rows;
  - a dropped event is caught by `card_seq`;
  - a terminal run stops telemetry, but a post-terminal change (needs landing, a cancelled run's PR) still re-renders; a publication hold renders as a live, non-final park card;
  - the plan falls back on `invalid_blocks`;
  - 60 milestones keep the active one in the window;
  - `WakeAt` fires once per key.
- One writer: with a source set, neither `handle` nor `updateRoot` calls `UpdateBlocks` or `PostBlocks` for the root. A fake poster asserts this.
- Delivery and replacement tests:
  - a relink while running, while awaiting approval and while awaiting input posts a new card, re-posts the gate or question, and refuses an old-card press;
  - a lost swap deletes the orphan message;
  - a decision post that fails after a successful root post is retried by the sweep;
  - a failed replacement root post (anchor left invalidated) is completed by the next sweep;
  - a successful relink at the same plan revision re-posts the gate, because the generation reset defeats the dedupe;
  - a gate as the very first Slack event for a run, and Slack linked while `awaiting_approval`, both end with a card and a gate card in its thread;
  - an unchanged run re-rendered by the sweep produces an identical fingerprint and no API call;
  - a denied `TryAdmit` in the drain never blocks it;
  - with the root fingerprint unchanged, a failed gate post and a denied gate close are both completed by a `threadReconcile` event;
  - a dropped terminal event and a failed final edit are both repaired by the sweep, while never-carded terminal anchors are untouched;
  - deactivated and opted-out owners trigger no Slack call;
  - a durable notice to a deactivated owner is marked delivered.
- Store: `*LiveDB` tests in `api/internal/store` for the fenced queries and the sweep selection (including terminal, chat and excluded kinds).
- Handler: the `RunDetail` equivalence `*LiveDB` test (module 1), plus the existing `GetRun` tests unchanged.
- Mutation discipline (`.claude/rules/go.md`): break the fingerprint strip, the `is_active` predicate, the fence predicate and the budget admission order once each, and watch the matching test fail.
- In-run boundary (AGENTS.md "Run economy"):
  - `task check:api`;
  - `go test -race -count=1` on `slacksvc`, `handler`, `store`;
  - `check:migration-numbering` and `check:migration-additive`;
  - sqlc regeneration (no drift);
  - `docs:sync` and `check-docs:web`;
  - `check:changelog-entry`, `check:token-literals`, and `scan:secrets` (this diff handles untrusted text and secrets).

  Full `test:api` and the LiveDB sweep stay pending on exact-head PR CI.
- Live Slack rendering is checked by the maintainer on a real workspace (acceptance issue #4851, linked from #4844; D25): static plan with pending tasks, collapse, date tokens, mobile client.

## Milestones

### M1: Run detail read callable without an HTTP request
- Module 1.
- Blocked by: none.
- Acceptance:
  - existing handler and contract tests are unchanged and green;
  - the equivalence test passes, and fails when a card-read overlay is wrongly skipped (mutation).

### M2: Verified delivery and anchor replacement on today's root
- Module 5 without the final card; module 6's delivery columns and fenced queries.
- Fixes the existing stale-recipient and deactivated-owner defects with today's root rendering.
- Blocked by: none (parallel with M1).
- Acceptance:
  - example 3 with today's root;
  - the delivery and replacement tests;
  - the regression tests fail on the unfixed code.

### M3: Live card for non-terminal runs
- Modules 2, 3, 4, the rest of 6, and 7.
- Module 4's reconcile sweep landed in M4 with the final card (D30).
- Blocked by: M1, M2.
- Acceptance:
  - examples 1, 2 and 4;
  - goldens for queued, planning, percent, waiting, parked, stalled and held;
  - the writer and refresher tests;
  - docs updated.

### M4: Final card and upgrade of in-flight runs
- Module 5's final card and upgrade path; the remaining goldens (completed, partial, cancelled with PR, needs landing, failed). Publication held is not a final-card golden: it is the non-final park card golden from M3 (D29).
- Blocked by: M3.
- Acceptance:
  - example 5;
  - a final card is never selected by the sweep again;
  - a legacy in-flight root becomes a card on the first sweep.

Landing obligations (not milestones):
- exact-head PR CI is green;
- the migration is renumbered above the live head;
- the combined relink tests exist if this PRD lands second (see "Landing with #4847");
- the acceptance issue is filed and linked.

## Decision Log

| # | Decision | Reason | Rejected |
|---|---|---|---|
| D1 | Card reads the same run-detail DTO as the web, through an injected `RunCardSource` with owner-only authorization | One computation for progress, activity, note and usage; an admin owner cannot widen the read | Extending `GetSlackRunContext` (re-derives progress, now-note gating and usage rules) |
| D2 | Edit the root in place; thread replies stay the actionable, notifying surface | Edits are silent; interrupts keep their pings (PRD #268) | A message per update (noise); streaming (10-minute cap) |
| D3 | The card writer is the only root writer, on its own goroutine | Two writers would overwrite each other; card writes must never delay decision posts in the serial drain | Rendering the card inside `handle` |
| D4 | Event marks plus a `card_seq`-driven fair sweep, no persisted dirty flag | Events give latency; the sweep repairs drops and restarts at low read cost and cannot starve | A persisted invalidation per event; a time-only sweep re-reading every run |
| D5 | Date tokens instead of relative times | Slack renders them per viewer without edits, so idle cards cost no API calls | "18 min ago" (an edit per minute per card) |
| D6 | 40 `chat.update` per minute with priority, deferred on 429, `postMessage` untouched | Tier 3 is 50+ per minute per workspace; leaves headroom; decisions never queue behind telemetry | Per-run timers alone |
| D7 | `is_active` on delivery, verified DM before every write, fenced writes, state-derived decision re-post | Maintainer decision 2026-11-29; the card exports more private data; a relink must restore an actionable thread | Trusting the stored anchor (today) |
| D8 | Read-only card; gate and question actions stay in the thread | The gatekeeper authorizes by `gate_ts`; one actionable surface per decision | Gate buttons on the card |
| D9 | Dollars only for `cost_status=metered`; "subscription" or "cost unavailable" otherwise; nothing without usage rows | `docs/run-cost.md`; never a fake $0 | Always showing `cost_usd` |
| D10 | Model: `observed_model`, else `requested_model` labelled "configured", else harness | `LeadPhaseConfigDTO` carries both; the label says which | `RunDTO.model` (a schedule override) |
| D11 | Documented plan wire shape (no nested `type`), explicit statuses including `pending` (production precedent, not in the static spec), per-write `block_id` nonce outside the fingerprint, rich_text fallback on `invalid_blocks` | Keeps the native folded plan where Slack accepts it, follows the fresh-`block_id` guidance, and degrades deterministically elsewhere; the maintainer verifies live | A rich_text list only (loses the folded native plan); a content-hash `block_id` (not fresh on telemetry-only updates) |
| D12 | Usage, cost and model on the owner's own DM card | Maintainer request for this epic; recorded as a content-minimization widening in the docs | Usage on the web only |
| D13 | Owner O1: card edits are idempotent renders; the fingerprint (sha256 of fallback plus blocks JSON without `block_id`) is recorded only after a successful edit; no pending sentinel, no settle wait | A re-render of the latest state is always safe; an unrecorded fingerprint just re-renders. Accepted edge: a late in-flight edit can leave an older display until the next differing write | A pending sentinel or a settle wait before recording |
| D14 | Owner O2: fenced writes (`channel_id`, `root_ts`, `delivery_invalidated_at IS NULL`) plus `VerifiedDM` and `is_active`; no `FOR SHARE`, no users predicate in the write | The fence stops a moved or invalidated anchor; row locks add contention for a rare race. Accepted edge: a relink racing one Slack call or write | `FOR SHARE` on users; a users join in each fenced write |
| D15 | Owner O3: delete a just-posted message only on our own no-row result (lost insert race or lost swap CAS), keep it on a DB error; on `ErrNoRows` skip the synthetic-anchor fallback and every thread post for that event and mark the run immediate | Deleting on an ambiguous DB error could remove the live root. Accepted: at most one orphan message per crash or ambiguous DB error | Delete on any error; continue thread posts after a lost race |
| D16 | Owner O4: `sendRun` takes an explicit expected destination: the anchor's channel for ordinary writes, the verified DM for the first root and a replacement | Each write states which recipient it is fenced to, so a stale anchor cannot be written through | Re-resolving the destination inside `sendRun` |
| D17 | Owner O5: one in-`Poster` process-wide `chat.update` token bucket (40 per minute, priority reserves telemetry 10 / status 5 / terminal 2 / decision 1, method-wide `notBefore` on 429), `TryAdmit` only, method-keyed `Admit`; inbound gate edits at decision priority fall back to an ephemeral; linker edits at decision priority without `VerifiedDM` | Every `chat.update` caller shares one budget without any wait or reservation, so nothing blocks the drain or an inbound handler | Blocking `Admit` with waits; reservations; per-caller buckets |
| D18 | Owner O6: no FIFO of dropped thread replies; mark and drop, decisions return by state-derived re-post | A queue of stale replies adds state and replays noise. Accepted: a park, resume, milestone or terminal reply can be dropped while no verified anchor exists | A persisted or in-memory FIFO of deferred thread posts |
| D19 | Owner O7: post the plan first, the gate card only if the plan post succeeded, stamp nothing on failure | A gate card without its plan is unreviewable; an unstamped failure is re-posted by thread reconciliation | Posting both and stamping partially |
| D20 | Owner O8: immediate-mark sources are `PublishState`, `PublishHealth`, gate open and close, question open and close, and link confirm (`OnLinkConfirmed`) | These are the decision and recipient changes the card must reflect at once; telemetry covers the rest | Marking only on state events |
| D21 | Owner O9: `VerifiedDM` before a durable notice post: undeliverable settles the notice, a transient failure retries it | A deactivated or unlinked owner never receives it; an outage does not lose it | Posting through the stored channel |
| D22 | Owner O10: chat placeholder edits at decision priority, no retry map; a denied chat final edit is logged | Chat edits are user-facing replies; the next frame re-edits, so a retry map adds state for little gain | Status priority with a coalescing retry map (the module 4 draft) |
| D23 | Owner O11: an idle card's budget figure refreshes per 10-minute bucket | Keeps budget used roughly current while idle cards stay byte-identical between buckets (Mock deviation) | A per-minute budget refresh; a frozen figure |
| D24 | Owner O12: the compact terminal layout and short fallback text are pinned in goldens | The final card is permanent; goldens stop silent drift | Unpinned terminal rendering |
| D25 | Owner O13: live Slack rendering checks belong to the maintainer in #4851; no new acceptance issue | The worker has no real workspace; #4851 already tracks it | Filing a separate acceptance issue |
| D26 | Gate buttons act only with `gate_state='open'` plus matching `gate_ts`, channel and a non-invalidated anchor; a press on a reject- or revise-pending gate gets that state's instruction, except that "Reject without reason" stays actionable on a reject-pending gate (it completes the pending reject) | A replaced or closed gate card can never approve; the owner learns what the pending state expects; the reject-pending card's own button must still finish the reject it offers | Authorizing by `gate_ts` alone |
| D27 | One additive migration (draft number, renumbered at landing), including the partial index `slack_run_messages_sweep_work_idx` for the sweep claim | One independently usable migration (see "Landing with #4847"); the index keeps the claim off a full anchor scan | Several migrations; an unindexed sweep |
| D28 | A `ForCard` read skips the overlays the card never projects (semantic gate and drift, completion-pending, the reset-state digest, the milestone reconciliation audit read, disk, salvage, landing capture, live milestones, Codex actions, forge cooldowns) | The card never reads them, and a failure in one (the audit read returns a 500) must not blank a card | Running the full read for every card write |
| D29 | A publication hold renders the live, non-final park card ("publishing held") and never sets `card_final_at` | `publicationParkOf` requires `recovery_wait` and the park queries move only running or queued runs, so a hold is never terminal | A final-card golden for publication held (the original module 5 text) |
| D30 | Milestone split as executed: M3 the live card for non-terminal runs; M4 the reconcile sweep, the final card and the upgrade of in-flight roots | The sweep's terminal predicate and the final card share the `card_final_at` lifecycle, so they land together | Sweep in M3 without the final-card predicate |
| D31 | Sweep claim uses `SKIP LOCKED`, which excludes a row only while another claim holds its locks; an after-commit re-claim is accepted | The api is a hard singleton and the drain is serial, so a re-claim only repeats an idempotent check | A persisted claim lease |
| D32 | After the writer creates or swaps a root it hands the drain a `threadReconcile` (open gate, question, pending close), not a full state event | A full state event could replay the original event's terminal or park reply a second time when that event also reached the drain after the root existed. A reconcile restores the decision and never replays a notifying reply | A full synthetic state event (duplicate replies); an anchor-keyed dedupe of state events (new state, with an ordering gap) |
