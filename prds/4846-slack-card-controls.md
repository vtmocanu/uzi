# PRD #4846: Cancel and Extend from the Slack run card

**Issue**: #4846
**Status**: Draft
**Priority**: Medium
**Umbrella**: #4844
**Blocked by**: #4845 (the live run card: `cardView`, the single root writer, `cardRefresher.WakeAt`, `VerifiedDM`, the anchor fence `(run_id, channel_id, root_ts)` and `slackBudget`)
**Design mock**: `prds/mockups/4845-slack-live-run-card.html`, tabs "All states" (Near deadline) and "Modals" (Cancel this run?). Open the file in a browser; yellow notes name the block and data source.

Mock contract: the mock is the presentation reference (layout, order, glyphs, wording); small deviations for consistency with the existing Slack surface are expected; a larger deviation (a dropped element, different layout or information) only when necessary, listed in the PR body under `Mock deviations` with its reason (an absent list claims parity). Validation compares the rendered blocks with the mock side by side (golden JSON plus a screenshot from a test workspace in the acceptance issue). The PRD text wins where it specifies; the mock governs what the text leaves out. The mock draws the cancel confirmation as a modal with a reason field; this PRD uses Slack's native confirm dialog with a fixed reason (D2), which is a listed mock deviation.

## Problem

A run owner following a run in Slack cannot act on it from the run's card. Today:

- Cancel exists only on Chat surfaces: the chat run card's Cancel (PRD #322, `CancelRunFromCard`, `api/internal/slacksvc/chatactions.go:105`, adapter `api/cmd/server/main.go:2173`). An issue run's DM thread has no cancel control; the owner opens the web UI or the CLI.
- Extend is a CLI hint only: the near-timeout health nudge and park replies print `uzi run extend` / `uzi run resume` (`api/internal/slacksvc/health.go`, `notifier_state.go`). A run that hits its wall clock while the owner is on their phone parks or fails before they reach a laptop.

## Outcome

The live run card (PRD #4845) carries two owner-only controls, each executed through the same `workersvc` admission web and CLI use:

- **Cancel run** on every non-terminal card, behind a Slack confirm dialog.
- **Extend** when the run is timed, actively running and within 15 minutes of its deadline, or **Extend 1 h and resume** when the run is wall-parked (`status='paused'`, `hold_reason='budget_exhausted'`).

Acceptance examples:

1. A running issue run with 12 minutes of budget left. The card shows `Extend 1 h`. The owner presses it: one `kind='extend'` audit row is written, `budget_extension_seconds` grows by 3600, the card re-renders on its next decision-priority refresh with the new budget line, and the button disappears. A second press of the same (now stale) button, or a press from a second Slack client of the card rendered before the first press, gets the ephemeral "This run's time budget changed since this card was drawn; the card is refreshed" and writes nothing.
2. Race: the card was rendered while the run was running with 2 minutes left (`Extend 1 h`). Before the press arrives the run hits its wall clock and wall-parks with the same `budget_extension_seconds`. The press writes nothing and does not resume the run: ephemeral "This run paused at its time limit; the card now offers Extend and resume". The refreshed card shows `Extend 1 h and resume`.
3. The owner presses Cancel run, confirms, and the run is cancelled with stop reason "cancelled from Slack". An open PR stays open; the final card keeps today's cancelled-with-PR label. A run with a journaled pending outcome is refused with an ephemeral pointing to uzi ("This run has a result waiting on its worker; resolve it in uzi"), and nothing is discarded.
4. A user who is not the owner (or an unconfirmed/deactivated Slack link) presses a forwarded card's button: ephemeral "That run isn't yours, or it no longer exists.", no write. A run that went terminal between render and press: ephemeral "That run has already finished."

## Out of scope

- Stop (graceful finalize of completed milestones, `kind='stop'`) and scope caps. Distinct semantics; a later PRD if wanted.
- Resume of other holds (usage limit, provider park, publication hold, iteration hold) and token switching.
- Gate actions on the card. Gates stay thread-only (the gatekeeper binds to `gate_ts`, `api/internal/slacksvc/gatekeeper.go`).
- A custom extension amount picker. One fixed step: `min(3600, cap, room)` seconds.
- Steer from the card (thread reply steering already exists).
- The discard-pending-outcome path from Slack.
- A reason modal for cancel (needs PRD #4847's `view_submission` transport; D2).

## Modules and seams

### 1. `slacksvc.CardActions` (new InboundHandler)

- Registered in `InboundMux` (`api/internal/slacksvc/gate.go` `InboundMux.HandleBlockAction`) beside `Gatekeeper`, `ChatActions`, `Linker`. Action ids `slack_card_cancel`, `slack_card_extend` (new; no collision with today's ids).
- Actor is always the envelope user (`routeInteractive`, `socket.go`), resolved through `GetConfirmedUserBySlackID` (active + confirmed). The button value is untrusted and is a render-time snapshot only: `{"run_id": <uuid>, "mode": "active"|"wall_park", "ext": <budget_extension_seconds>, "dl": <opaque deadline-identity token, module 3>, "secs": <rendered step>}`, max 200 bytes, strict decode, unknown fields rejected.
- Live re-read first: `run_id` is re-resolved ownership-scoped; the snapshot is compared with the live row before any write (expectations are taken from the button only after this re-read confirms the run is the owner's, non-terminal and in the rendered mode). The write statement re-checks every expectation (module 3).
- Anchor fence (PRD #4845): the press's `ChannelID` and `MessageTS` must equal the run's live anchor `(channel_id, root_ts)` and `channel_id` must equal `VerifiedDM(ctx, ownerID)`. A press on any other message (an invalidated card after a relink, a forwarded copy) is refused with an ephemeral, so an orphaned card cannot act.
- Outcome: on success the card is marked dirty at decision priority through PRD #4845's refresher (the only root writer; `CardActions` never edits the root itself). Refusals are ephemerals mapped from typed errors, never `err.Error()` of an internal error.

### 2. Cancel (reuses the chat cancel adapter)

- Reuse `CancelRunFromCard` (`chatactions.go:105`, `main.go:2173`), adding a `reason string` parameter: the card passes "cancelled from Slack"; the chat cancel card passes "" (today's body, unchanged behaviour). The adapter keeps its user-safe message mapping (`cancelRunCardMessage`); the pending-outcome refusal (PRD #1391 Run B M3d, `submit.go`) gets its own user-safe line.
- Confirm dialog (Block Kit `confirm` object on the button: title "Cancel this run?", text "An open PR stays open. Work not yet pushed or captured may be lost.", confirm "Cancel run", deny "Keep running", style danger). No modal.
- Label is **Cancel run**, never "Stop": uzi's `stop` is the separate finalize action.

### 3. Extend, bound to the displayed mode, leg and budget

- Visibility (computed in `cardView`, PRD #4845): timed kind (not chat, judge, interactive, job or cross_check; the same kind set `CreateExtendInput` admits, `runtime.sql:11142`), non-terminal, not base-attestation held (`IsBaseAttestationHeld`, `workersvc/base_attestation_hold.go:41`), extension cap > 0 (`runExtensionCap`, `submit.go:1452`), step `min(3600, cap, extensionRoom(run)) >= 60` (`extensionRoom`, `submit.go:1468`), and either (active mode) `deadline_at - now <= 15 min` (`RunDTO.deadline_at`, computed from `started_at`, wall budget and paused seconds) or (wall-park mode) `status='paused' AND hold_reason='budget_exhausted'`. Labels: "Extend 1 h" (active), "Extend 1 h and resume" (wall park), or the actual step when it is under an hour ("Extend 25 min").
- **Binding at the write.** Today two accepted extends add two deltas: `CreateExtendInput` (`runtime.sql:11142`) adds `@secs` with no expectation, and `ExtendAndResumeWallPark` (`runtime.sql:11201`) likewise. M2 adds optional expectations to both statements (all `sqlc.narg`, NULL = today's behaviour):
  - `expected_extension_seconds`: `AND (narg IS NULL OR budget_extension_seconds = narg)`, the replay guard;
  - mode, positively: `CreateExtendInput` gains `AND (narg_require_running IS NULL OR status = 'running')`, so an active-mode press extends only a row that is running at the write (not paused, not wall-parked, not awaiting a gate or input); `ExtendAndResumeWallPark` is reached only for wall-park presses and keeps its own `status='paused' AND hold_reason='budget_exhausted'` predicate;
  - leg identity: active mode expects `started_at` (the leg the rendered deadline counts from); wall-park mode expects `status_since` (when this park began, `00163_run_status_since.sql`), so a press drawn for an earlier park cannot resume a later one;
  - rendered deadline: active mode also expects `budget_paused_seconds` (`00173_run_budget_paused_seconds.sql`) and `budget_wall_seconds`, the remaining inputs of `RunDeadline` (`workersvc/health.go:2407`) besides `started_at` and the extension counter, so paused time that moved the deadline since the render makes the press stale.
  - precision: the button carries these expectations as one opaque, versioned token (`dl`, base64url of the exact column values: `started_at` / `status_since` as RFC 3339 with microseconds as stored by Postgres, the integers verbatim), decoded server-side into the narg parameters and compared with `=` against the columns. No Unix-seconds rounding, so two distinct states never share a token and an unchanged state always matches. The token replaces the earlier `leg` field; the button value stays ≤ 200 bytes (decode refuses larger).
- **Rendered step and near-deadline rule enforced at press time.** A new entry `workersvc.ExtendFromCard(ctx, userID, runID, snapshot)` factors the extend branch of `SubmitInput` (`submit.go:254-286` job/attestation/wall-park refusals and `submit.go:373` admission) into one helper both entries call, then additionally recomputes the step from the live cap and room and refuses (stale) unless it equals `snapshot.secs`, and, in active mode, refuses unless the live `deadline_at - now <= 15 min` (with 60 s grace for clock skew). The cap and room are never trusted from the button. A 0-row write with expectations set and every other predicate satisfied maps to `ErrExtendStale`; a mode mismatch maps to `ErrExtendModeChanged` (example 2's ephemeral).
- Web and CLI pass no expectations and behave exactly as today (`uzi run extend` twice still adds twice).
- **Quiet-run visibility.** Each render of a timed active card calls PRD #4845's `cardRefresher.WakeAt(runID, deadline_at - 15 min)`. `WakeAt` is one-shot per deadline identity `(run_id, started_at, budget_extension_seconds, deadline_at)`: once it fires (or the deadline identity changes) it is consumed or replaced, and a render inside the last 15 minutes schedules nothing for an already-fired identity, so the timer can never stay permanently due. Restart: PRD #4845's reconcile sweep covers a lost in-memory wake. No new column.

### Resource bounds (untrusted input = button values and presses)

- Button value: 200-byte cap, strict JSON decode, unknown fields rejected.
- Press rate: the per-Slack-user flood window (20 events/min, today in `replier.go`) is shared with `CardActions` (PRD #4847 extracts the shared limiter; if #4846 lands first it extracts it, and the second to land reuses it); excess presses are dropped with no write.
- Each accepted press costs at most one live run read, one `SubmitInput`/`ExtendFromCard` call and one card refresh admitted through `slackBudget` at decision priority. No other background work.
- Nothing irreversible happens on a declared value: ownership, terminality, mode, leg, the expectation, the step and the cap are all verified server-side, the last four in the write statement or immediately before it on a live read.

## Testing decisions

- `slacksvc` unit tests on `CardActions` with fakes (pattern: `chatactions_test.go`, `gate_test.go`): non-owner, unconfirmed, deactivated, wrong anchor message, invalidated anchor after relink, terminal run, malformed or oversized value, flood, pending-outcome refusal, cap 0, job kind.
- Render goldens for the card's action row per state (running far from deadline: Cancel only; near deadline: Extend + Cancel; wall-parked: "Extend 1 h and resume" + Cancel; step under an hour; terminal: none), alongside PRD #4845's goldens.
- `workersvc` LiveDB tests (`*LiveDB`; `workersvc` is in `e2e/run-store-it.sh` PKGS): two `ExtendFromCard` calls with the same snapshot apply exactly one delta; NULL expectations keep today's additive behaviour (regression for web/CLI and for `CancelRunFromCard`'s chat caller); running-to-wall-park race (snapshot drawn active, row wall-parked with the same counter) writes nothing and does not resume; wall-park snapshot against a later park (`status_since` moved) writes nothing; an active snapshot after a pause and resume (`budget_paused_seconds` moved, counter and `started_at` unchanged) writes nothing; an active snapshot while the run is `awaiting_input` writes nothing; a token round-trips a microsecond `started_at` exactly; step mismatch after a cap change refuses.
- Mutation (`.claude/rules/go.md`): drop the extension narg and, separately, the active-mode predicate in the generated consts (`api/internal/store/*.sql.go`) and watch the double-apply and race tests redden.
- Refresher test (fake clock): a timed card rendered at `deadline - 40 min` with no further events re-renders at `deadline - 15 min` and shows Extend; a second render inside the window schedules no further wake; an extension (new identity) schedules a new one.

## Milestones

### M1: Cancel run from the card
- Blocked by: none (within this PRD; the PRD is blocked by #4845).
- `CardActions` with the cancel action, `CancelRunFromCard` reason parameter, confirm dialog, anchor fence, ephemerals, shared flood bound, decision-priority refresh on success; docs (`docs/slack.md` controls section, `task docs:sync`), changelog fragment.
- Acceptance: examples 3 and 4 as unit tests; goldens for the Cancel button; chat cancel card regression unchanged; `docs:sync` + `check-docs:web` clean.

### M2: Extend with mode/leg binding, replay protection and quiet-run visibility
- Blocked by: M1 (shares `CardActions` and its routing).
- All Extend store changes live here: the narg predicates on `CreateExtendInput` and `ExtendAndResumeWallPark`, sqlc regenerate, `ExtendFromCard` sharing the extend validation helper, the two labels, `WakeAt` scheduling, ephemerals for stale, mode-changed, cap and limit refusals, docs.
- Acceptance: examples 1 and 2 (LiveDB double-press applies once; race writes nothing), NULL-expectation regression, quiet-run refresher test, goldens for both labels.

Landing obligations (not milestones): exact-head PR CI for `test:api` and the LiveDB sweep; in-run boundary per AGENTS.md "Run economy" (`task check:api`, `go test -race -count=1` on `slacksvc`, `workersvc`, `store`, `api/cmd/server`; `check:sqlc-drift`; `docs:sync` + `check-docs:web`; `check:changelog-entry`); a linked `acceptance` issue (maintainer-owned) to press both buttons in a real workspace and screenshot the confirm dialog.

## Decision Log

- **D1 Cancel, not Stop.** uzi's `stop` finalizes completed milestones and resumes; `cancel` ends the run. The button says what it does; Stop is out of scope.
- **D2 Confirm object, not a modal.** Native confirm needs no `view_submission` handling (that transport lands in PRD #4847) and cannot be submitted without a second deliberate press. Rejected: a reason modal (adds PRD #4847 as a blocker for little value). Listed as a mock deviation.
- **D3 Reuse `CancelRunFromCard`.** One cancel adapter for chat and run cards keeps the user-safe error mapping in one place. Rejected: a second cancel path in `CardActions`.
- **D4 Bind mode, leg and counter at the write.** A counter alone stops a repeated successful extend but not an active-mode press landing after a wall park with the same counter (which would extend without resuming, or resume a park the owner never saw). Only the database statement sees every racer; the live recompute of step and window enforces what the card promised. Rejected: a Slack-side lock (lost on restart, blind to web), an idempotency-key table (more state than three predicates).
- **D5 Web/CLI unchanged.** NULL expectations keep today's additive semantics, as documented.
- **D6 Fixed step.** One button with `min(3600, cap, room)` keeps the card to one row and the decision obvious. Rejected: a static_select of amounts.
- **D7 Separate label for the wall park.** `ExtendAndResumeWallPark` also resumes; the label says so.
- **D8 One-shot wake per deadline identity, not a persisted due time.** Surfaces Extend on a silent run without a column that can stay permanently due; the PRD #4845 sweep covers a restart. Rejected: `card_due_at` on `slack_run_messages` (earlier draft).
- **D9 Anchor-fenced presses.** Acting only from the run's live anchor in the verified DM reuses PRD #4845's delivery invariant and makes relinked or forwarded cards inert.
