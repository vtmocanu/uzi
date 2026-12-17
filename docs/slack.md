---
title: Slack notifications
order: 90
audience: user
---

# Slack notifications

uzi can DM you about runs you own: started, needs your approval, needs your
answer, finished with a merge request, or failed — and you can **Approve**,
**Reject**, or **Request changes** to a plan gate right from Slack, answer a
question an agent stopped to ask, reply in the thread to steer a live run, or
press **Cancel run** on the run's card — or **Extend**, when the run is close
to its time limit or parked at it.
You can also **just message the bot** to open a [chat](./chat.md) — ask what's
running, why a run failed, or draft an issue or a run — all from the DM.
The app's **Home** tab gives you an overview of what is waiting on you, running
and recently finished ([App Home](#app-home)). The bot is
**outbound-only** (Socket Mode): it opens a connection out to Slack, so there's
no public URL or inbound port to expose. See
[ARCHITECTURE.md](../ARCHITECTURE.md#slack-integration-outbound-only) for the
trust model.

## 1. Create the Slack app

Go to [api.slack.com/apps](https://api.slack.com/apps) → **Create New App** →
**From a manifest**, pick your workspace, and paste this:

```yaml
display_information:
  name: uzi
  description: Run notifications and plan-approval buttons from uzi
features:
  app_home:
    home_tab_enabled: true
    messages_tab_enabled: true
    messages_tab_read_only_enabled: false
  bot_user:
    display_name: uzi
    always_online: true
oauth_config:
  scopes:
    bot:
      - chat:write
      - im:write
      - im:history
      - users:read
      - users:read.email
      - reactions:write
settings:
  event_subscriptions:
    bot_events:
      - message.im
      - app_home_opened
  interactivity:
    is_enabled: true
  socket_mode_enabled: true
  org_deploy_enabled: false
  token_rotation_enabled: false
```

`users:read.email` is what lets uzi match a workspace member to a uzi account
by email (see the privacy note below); `reactions:write` is only for the ✅
uzi adds to an accepted thread reply. The `app_home.messages_tab_enabled`
pair is what lets you TYPE in the bot's DM — without it Slack shows "Sending
messages to this app has been turned off" and thread-reply steering can't
work. `app_home.home_tab_enabled` and the `app_home_opened` event turn on the
[App Home](#app-home) tab; neither needs a new scope (`users:read` also covers
the `bots.info` call uzi makes to tell which app and workspace it publishes
to, and the Home's thread links use `chat.getPermalink`, which Slack documents
as needing none). An app created before App Home must add both: see
[Turn it on for an existing install](#turn-it-on-for-an-existing-install).
Nothing here needs a Request URL — Socket Mode carries events and interactive
actions over the same outbound connection.

## 2. Mint the two tokens

- **App-level token**: app **Settings → Basic Information → App-Level
  Tokens** → **Generate Token and Scopes**, add scope `connections:write`,
  generate. This is the `xapp-…` token.
- **Bot token**: **OAuth & Permissions** → **Install to Workspace**, approve,
  then copy the **Bot User OAuth Token** (`xoxb-…`) from the same page.

## 3. Configure uzi

Three ways, pick one:

- **Env overlay**: set `SLACK_BOT_TOKEN`, `SLACK_APP_TOKEN`, and
  `UZI_PUBLIC_BASE_URL` (the base URL Slack message links point at) on the
  `api` service. These win over anything saved in the UI and grey out the
  corresponding fields.
- **Startup seed**: set `UZI_SEED_SLACK_BOT_TOKEN`, `UZI_SEED_SLACK_APP_TOKEN`
  (and optionally `UZI_SEED_PUBLIC_BASE_URL`) instead. On first boot they are
  stored encrypted and Slack is enabled automatically; afterwards the admin UI
  stays fully editable and later `.env` edits are ignored — see
  [configuration.md](./configuration.md). Don't combine a seed var with its
  overlay counterpart (the API refuses to boot).
- **Admin UI**: as an admin, open **Admin → Instance → Slack**:

1. Paste the bot token and app-level token; uzi validates each against Slack
   (`auth.test` for the bot token, a Socket Mode handshake for the app token)
   before storing it, and never shows either again.
2. Set **Public base URL** if the default `http://127.0.0.1:8080` won't
   resolve for your teammates (a Tailscale/LAN URL works).
3. Check **Enable Slack notifications** and save. The status chip moves
   `disabled → connecting → connected` within a few seconds.

**A field set from the environment renders disabled** ("set from
environment") and a write to it is rejected server-side — the greying is
enforced policy, not just a hint.

## 4. Link your own account

Open **Settings → Notifications**:

- uzi first tries to match you by your account email against the workspace.
  On a match, you get a one-time **Confirm / Not me** DM — notifications
  start only after you press **Confirm**.
- If the email match misses (or you'd rather not rely on it), paste your
  **Slack member ID** (Slack profile → **⋯** → **Copy member ID**) into the
  override field and save; this also (re-)sends the Confirm DM to that
  target.
- **Send test DM** checks the link end to end without waiting for a real run.
- The notify toggle is a per-user kill switch, on by default; turn it off to
  stop DMs without clearing the link. To keep DMs on but quiet down specific
  kinds of events, see [Choosing what pings you](#choosing-what-pings-you).

If this instance has no Slack configured yet, the card shows an info alert
saying so instead of a silently-disabled form — notifications can't be
delivered until an admin sets it up under **Admin → Instance → Slack**. All the
card's controls (notify toggle, override field, **Save override**, and
**Send test DM**) are disabled in that state; you can't cause a stuck link by
clicking ahead of the admin.

## Using it

**Message format**: every DM is Block Kit, not plain text — a status line leads
with a rendered emoji + word (never emoji alone), secondary detail (progress,
health, links) rides in a `context` block underneath, and the deep link is
always a rendered "Open in uzi" affordance (a link or a button), never a bare
URL. No DM carries the `[uzi]` prefix or a raw `:shortcode:` — it's a 1:1 DM
with the bot, so the sender is already `uzi`. Glyph legend:

| | | |
|---|---|---|
| ⏳ Queued | ▶️ Running | ⏸️ Needs your approval |
| ❓ Needs your answer | ⏸️ Paused · usage limit → ▶️ Resumed · usage limit cleared | ✅ Completed |
| ❌ Failed | 🚫 Cancelled | 🔀 View MR/PR |
| 🧩 N/M milestones | 🔗 Open in uzi | 💬 Chat |
| 🔎 Judge review (verdict ✅ ideal/ok · ⚠️ issues) | 🔧 Self-improvement | 📝 Issue proposal |
| 💤 Stalled | 🔁 Looping | ⏰ Near timeout |
| ⏳ Waiting for a worker | ⏸️ Awaiting approval | 🔒 Vault locked |

- **Live run card**: the run's first DM (the root message) is a card that uzi
  edits in place as the run progresses; edits never send a new
  notification, so it stays quiet while the thread carries the alerts. It
  shows the run's state: status, a progress bar and percent, the current
  milestone and phase, any health warning and the deadline when shown, and a
  link to the PR once there is one. While the run is active the card is
  **compact** by default; turning on [Run card details](#run-card-details)
  adds the model-written [Now](./run-activity.md#now-summary) note (when your
  Now setting is on), the last activity (agent, tool, detail and when), when
  the run started, the time budget used of the total (refreshed at most every
  10 minutes while the run is idle), the harness and model (the observed ones,
  or the configured ones before the run reports), and tokens in and out. Cost
  appears only for metered usage: a subscription credential
  shows `subscription`, a run whose provider reported no cost shows
  `cost unavailable`, and a run with no usage yet shows nothing, never `$0`.
  The finished card shows its tokens and cost line in both modes.
  The milestones appear as a native Slack plan block; a workspace that
  rejects that block gets a plain list instead. Times are Slack date tokens,
  so each viewer sees them in their own timezone. Until the run ends, the
  card (except an eval trial's or holdout's) carries an owner-only **Cancel run** button,
  plus an **Extend** button
  while the run is close to its time limit or parked at it, each only while
  the card's run row agrees with the run (see **Card controls** below); the
  plan, gate card, question, milestone lines and health nudges stay in the
  thread, where you approve, answer and steer. The run's final reply is also
  a thread reply, and Slack additionally shows that same single message in the
  DM conversation, as a reference to the thread reply. When the run ends
  the card shows the final state, without buttons.
- **Card controls**: a card of a run that has not finished ends with an
  action row, the last row before the `Updated … · Open in uzi` footer: a
  danger-styled **Cancel run** button and, while the run can be extended and
  is close to its time limit or parked at it, a primary **Extend** button in
  front of it (`[Extend] [Cancel run]`). A final card has no buttons, and the
  card of an eval trial or holdout never has either: cancel one through its
  eval. A card draws its buttons only while its run row agrees with the run
  state the card shows; if the run changed between the two reads that build
  the card, it has none until its next refresh, about 20 seconds later.
  - **Confirm first.** Pressing **Cancel run** opens Slack's own confirm
    dialog, **Cancel this run?**: *An open PR stays open. Work not yet pushed
    or captured may be lost.* Its buttons are **Cancel run** and **Keep
    running**; nothing happens until you confirm.
  - **What a confirmed cancel does.** The run is cancelled through the same
    owner-cancel path in the server as the web page and the CLI, with the
    stop reason `cancelled from Slack`; an open PR stays open. If the run's
    worker is actively polling for it (a run with a live poller: one that has
    a worker whose heartbeat is fresh and is not queued, paused, or in a
    usage-limit, pool or recovery wait), you get a message only you can see,
    **Cancel sent; the run stops when its worker sees it.** Any other run
    (queued, paused, in a usage-limit, pool or recovery wait, without a
    worker, or on a worker that has gone quiet) is cancelled on the server and
    you get no message; the card then shows its final state. A run with a
    result waiting on its worker is refused instead (see below).
  - **When Extend appears.** **Extend** sits next to **Cancel run** on the
    card of a run that can be extended: while the run is **running** and
    within **15 minutes of its wall-clock deadline**, and while it is
    **parked at its time limit** (paused, out of wall-clock budget), where the
    button reads **Extend … and resume**. A run can be extended when it is a
    timed kind (not a chat, judge, job, cross-check, eval trial or eval
    grade), is not interactive, is not held for a missing base attestation,
    extending is turned on instance-wide (the admin's [Maximum per
    extension](./admin-settings.md#run-health) is above 0) and at least a
    minute of room is left under the run's [total-time
    limit](./run-health.md#how-much-time-a-run-can-have-in-total). A card
    outside those cases has no **Extend**. The card refreshes itself when the
    15-minute window opens, even if the run is quiet. If uzi restarts just
    before that, any later event on the run redraws its card and re-arms that
    refresh; only a quiet run's button can stay missing until the card's
    periodic reconcile sweep next revisits the run.
  - **What one Extend press adds.** Exactly one step: 1 hour, or the room
    left under the run's total-time limit when that is less (the admin's
    maximum per extension is at least 1 hour whenever extending is on, so it
    never shortens the step). The button names the step: **Extend 1 h**,
    **Extend 25 min**, **Extend 25 min 59 s**, or **Extend 1 h and resume** on
    a run parked at its time limit. A press applies exactly that step, to the
    second and not rounded, and resumes a parked run in the same step. There
    is no confirm dialog: the press applies at once. The extension is audited
    like any other, with a row such as `extend +25m 59s (1559s, from Slack;
    max 16h per extension)`. Extending from the web page and the CLI is
    unchanged: it takes any length up to the maximum.
  - **A press is bound to the card it was drawn from.** If the run's time
    budget changed since the card was drawn (another extension, a later park,
    a different deadline), or the run is no longer running (for example
    queued, waiting for your approval or answer, in a usage-limit, pool or
    recovery wait, or paused for another reason) or no longer parked at its
    time limit, the press is refused with **This run's
    time budget changed since this card was drawn; the card is refreshed**
    and the card is redrawn, unless one of the Extend refusals below applies
    first (a run that has finished, is held for a missing base attestation,
    or is moving to another worker). If a running run has since parked at its
    time limit, the press is refused with **This run paused at its time
    limit; the card now offers Extend and resume** and the redrawn card
    offers **Extend … and resume** (unless the run can no longer be extended, for example because
    extending was turned off). Nothing is extended by a refused press, and the
    same card pressed twice extends once.
    These redraws are paced: at most one forced redraw per run and per owner
    every 20 seconds, so a burst of stale presses costs at most about three
    redraws a minute per owner.
  - **The maximum is read at the press.** The admin's maximum per extension
    is read fresh at each press, not as it was when the card was drawn.
    Setting it to 0 refuses the next press (see the refusals below).
  - **Owner only, from your own DM, on the current card.** Only the run's
    owner can cancel or extend it, by pressing the button on the run's current
    card in their own DM with uzi. Any other press is refused with a message
    only the presser sees, and nothing is cancelled or extended. A forwarded
    copy of the card, or a press by anyone else, gets one of the first two
    messages below; if uzi cannot verify the DM it gets the third, and a store
    error gets the generic retry line under that button's other refusals:
    - **That run isn't yours, or it no longer exists.** The Slack account that
      pressed is not linked to a confirmed, active uzi account (it was
      unlinked, relinked to another Slack member or deactivated), the run
      belongs to someone else, or the run no longer exists. It is also shown
      if your Slack link or notification setting changes while the press is
      being checked.
    - **This card is no longer live. Use the newest run card in your uzi DM.**
      The message pressed is not the run's current card in your verified DM:
      a copy pressed outside your own DM with uzi, an older card (for example
      one left behind by relinking Slack away and back), or your DM can't be
      delivered to (for example notifications are off). If uzi cannot verify
      your DM at all, you get the next message instead.
    - **Couldn't check this card right now — try again in a moment.** uzi
      could not verify your DM; nothing was changed.
    - **That button can't be used. Open the run in uzi.** The button's value
      is not one uzi issued.
  - **Other refusals for Cancel run** are also shown only to you:
    - **That run has already finished.**
    - **This run has a result waiting on its worker; resolve it in uzi**
      The run finished on its worker but its result has not reached uzi yet.
      Cancel run from the card never discards a result, so nothing is
      cancelled or discarded; resolve it in uzi (the CLI's
      `uzi run cancel --discard-pending-outcome` is the explicit discard, see
      the [CLI reference](./cli.md)).
    - **Couldn't cancel that run right now — try again, or cancel it in uzi.**
      Any other failure, for example the run moved while it was being
      checked, or the server could not confirm the write. Press again, or
      cancel from the run's page, which shows the run's current state; when
      the server could not confirm the write, the run may already be
      cancelled.
  - **Other refusals for Extend** are also shown only to you, and nothing is
    extended:
    - **Extending runs is turned off on this uzi instance.** An admin set the
      maximum per extension to 0.
    - **This run has reached its total time limit, so it can't be extended.**
      No room is left under the run's total-time limit.
    - **This run can't be extended. Open it in uzi for its options.** The run
      is of a kind with no wall-clock time to extend, is an eval or a job, or
      is held for a missing base attestation.
    - **This run is moving to another worker; extend it in uzi once that
      finishes.** The run has a fresh resume in progress.
    - **That run has already finished.** The run ended before the press
      reached it.
    - **Couldn't extend that run right now — try again, or extend it in
      uzi.** Any other failure. Press again, or extend from the run's page,
      which shows the run's current time budget; when the server could not
      confirm the write, the run may already be extended, and the card is
      refreshed to show which.
  - Card presses, **Extend** included, share the **Interactive rate limit**
    below; presses over the limit are dropped without a reply. Gates,
    questions and steering stay in the thread.
- **Delivery rules for the card and thread**: Slack delivery requires an
  *active* uzi account, so a deactivated owner gets no Slack messages and any
  notices still pending for them are settled. Every send re-checks your
  current linked DM. If you relink Slack to another member, the next refresh
  posts a fresh card in the new DM and re-posts the open gate or question in
  its thread; the old message stops being edited, and pressing a button on it
  is refused with a short notice. The final reply's appearance in the DM
  conversation comes from the same send, so it follows the same check. Gate and question edits follow the same
  rules: each one re-reads your current linked DM first, so once a relink is
  seen they stop editing the old message. The one exception: an edit that
  already passed its final check before the relink was swapped in may still
  land on the old message. Card edits share one budget of 40 `chat.update`
  calls per minute across all runs: gate, question and terminal changes go
  first, telemetry refreshes last, and a Slack 429 pauses edits until its
  `Retry-After` and then writes each card's latest state once.
- **Plan gate**: the `awaiting_approval` DM carries **Approve** /
  **Request changes** / **Reject** / **Open in uzi**, and the plan body
  itself is posted into the run thread so you can read it without leaving
  Slack (see the privacy note below). Approve resumes the run immediately.
  **Request changes** and **Reject** each open a form instead of waiting for a
  threaded reply:
  - **Reject** opens a form with an optional reason (up to 2,000 characters).
    Submitting it, with or without a reason, rejects the plan.
  - **Request changes** opens a form with required feedback (up to 3,000
    characters) and an optional milestone picker. A chosen milestone is
    prepended to your feedback as `Milestone <id>: …`.
- **Requesting changes from Slack**: press **Request changes**, type your
  feedback in the form and submit — the feedback goes to
  the same planning session that produced the plan. The agent revises on
  the same run, and the updated plan (v2, v3, ...) posts as a fresh gate
  message in the thread with the previous one marked "superseded"; a click
  on a superseded message is refused rather than silently ignored, so you
  can never approve a plan you didn't actually see. Rounds are bounded, and
  a full round — see plan, request changes, submit feedback, see the
  new plan, approve — works from Slack alone. See [Plan approval
  gate](./run-activity.md#plan-approval-gate) for the web-side equivalent.
- **One decision per plan**: only one decision per plan revision is accepted,
  whichever button or form it comes from. A second press while the first is
  still being sent is told **A decision is being sent**; after it was sent,
  **A decision was already sent for this plan. Wait for the revised plan.** A
  form submitted after a newer plan replaced the one you were looking at shows
  **This plan was replaced. Open the newer one in the thread** on the form and
  sends nothing. If the form can't open, you get **Couldn't open the form —
  press the button again, or open the run in uzi.** If uzi can't tell whether a
  decision was recorded (a timeout or a lost connection), it says **This may
  not have been recorded. Check the thread before trying again.** and holds the
  gate, so check the thread (or the run in uzi) before pressing again. If
  nothing was recorded, the next press or run update at least 30 seconds later
  releases it.
- **Replying in the thread on a plan gate**: a bare thread reply on an open
  gate is not a verdict. It gets a nudge — **The plan gate takes Approve,
  Request changes, or Reject — a bare reply isn't a verdict. Press Request
  changes or Reject to open a form, or open the run in uzi.**
- **Choosing agents from Slack**: when the worker detects a repo roster in
  `.claude/agents/` or `.codex/agents/`, the gate shows **two** approve buttons —
  **Approve · repo agents (N)** and **Approve · my templates** — and lists the
  repo agent names. The message and repo confirmation show the same detected
  folder; missing or unsupported folder metadata displays `.claude/agents/`.
  Each button's confirm dialog states which roster it uses; that confirm is
  your opt-in record. Detection reads one folder, never merges rosters, and
  prefers the run harness's native folder. A present preferred folder is final
  even if empty or invalid; see [Repo agents](./repo-agents.md#which-folder-is-read).
  The repo card is a whole-roster choice only; to exclude individual agents,
  approve from the web UI instead. **Approve · repo agents (N)** comes first
  and is the primary button, unless the run's [default for the
  repo](./repo-agents.md#set-a-default-for-your-runs-on-a-repo) is **uzi
  templates**: then **Approve · my templates** comes first and is the primary
  button. With no detected roster, the gate shows the single **Approve** button
  (your templates). Mere directory existence does not enable the repo choice.
- **Answering a question**: an agent that hits a fork it shouldn't resolve
  alone can stop and ask you. The run parks, its status reads **needs your
  answer**, and the question is posted into the run thread with any suggested
  answers listed. You can answer in three ways, and the question card tells
  you which apply:
  - **One click.** When the agent asks a single, single-choice question with
    one to five suggested answers, each suggestion is a button. Pressing one
    sends that suggestion as your answer. The card then reads **Answer
    submitted · <the suggestion>** and loses its buttons.
  - **Answer…** Every card has an **Answer…** button. It opens a form with each
    question: radio buttons for a single choice, checkboxes when several can
    apply (up to 10 suggestions per question), and a separate optional
    free-text box (2,000 characters). A question with more than 10 suggestions
    lists them as text and needs your own words. Leaving a question with neither
    a choice nor text shows an error on that question and keeps the form open.
    A card with more than 10 questions can't be answered in Slack; the button
    points you to uzi. The card then reads **Answer submitted**.
  - **Reply in the thread.** A reply under the question is still an answer and
    the run picks up where it left off. You can answer a suggestion by naming
    it, or ignore the suggestions entirely.

  A button or the form answers **once**: a second press, or the same press
  racing from two devices, gets **Already submitted** and sends nothing. A
  thread reply is different: repeat replies are still accepted, as before
  (except on a card refreshed after you already answered, below),
  but a reply also counts as the answer, so the buttons stop working
  afterwards. When the run moves on from the question for any reason (it
  was cancelled, requeued, timed out or answered from the web or CLI) the
  card reads **Question closed**; that is all it says, because uzi can't tell
  which surface settled it. A closed card reopens, buttons and all, when the
  run asks the same question again and nobody has answered it from Slack (for example
  after a requeue). Only a suggestion's label is ever shown back on the
  card, never text you typed. A few things worth knowing:
  - **Your reply answers the question it comes after.** uzi orders your reply
    against the question message above it, so a reply that landed before the
    latest question is treated as answering an older one and is **refused**,
    with a note telling you to scroll down and answer the current question.
    That is deliberate: it is the only way to stop a reply you wrote against an
    earlier question from being silently applied to a newer one you never read.
    What uzi still cannot tell is *intent* — if a newer question is already on
    screen and you reply meaning the older one, your words go to the newer
    question, because both replies land in the same thread and look identical.
    Answer the question at the bottom of the thread.
  - **A changed question gets a fresh card.** A thread reply is bound to the
    question payload the card displayed. When the run asks the same question
    again with different content (same question id, changed questions or
    options), uzi edits the old card to read "This card was refreshed. Answer
    the latest question card when it appears." (best effort: only when Slack
    accepts the edit) and posts a fresh card. If you opted decisions into
    quiet hours, the fresh card waits for them. A thread reply sent before the
    fresh card is refused with a note and records no answer. An identical
    re-ask (for example after a requeue) keeps the same card and replies are
    accepted as before.
  - **A reply identifies the thread, not the card you read.** Slack gives uzi
    no way to see which card you were looking at, so uzi orders replies by time
    against the newest card. A reply sent after the fresh card is taken as an
    answer to it, even if you typed it from the old card's text. That is the
    binding issue #4869 chose (its option 2: post a new card on a changed
    same-id re-park, so the existing ts ordering applies); the "refreshed" edit
    on the old card is the mitigation.
  - **Already answered, then changed.** If the question was already answered
    from Slack and then comes back with changed content, the fresh card reads
    **Answer submitted** and does not take thread replies. Answer it from uzi
    (web or CLI) instead.
  - **Upgrade re-cards open questions once.** Question cards open when uzi is
    upgraded to this behaviour are re-carded once: a second card appears,
    buttons on the old card stop working, and replies in flight at the upgrade
    are refused. Answer the new card.
  - **One reply answers the whole card.** When the agent batches several
    questions into one message, cover them in a single reply; the agent reads
    it in full. It may re-ask anything you left unaddressed.
  - **Nobody answers ⇒ the run fails** once its parked-time answer
    budget is spent (24 hours by default, `QUESTION_TIMEOUT_SECONDS`, counted only
    while the run waits on a question). The budget is held by the
    worker, so if that worker dies and the run is picked up again it
    restarts. With no other fresh executor execution, worker-death retries
    contribute `QUESTION_TIMEOUT_SECONDS × (RUN_MAX_REQUEUES + 1)` and
    `QUESTION_MAX × (RUN_MAX_REQUEUES + 1)` (96h and 20 questions on defaults).
    Only the initial episode can use the once-per-run finalize-resume
    allowance (#1742) with a positive cap, giving the multiplier
    `RUN_MAX_REQUEUES + 2`. Ordinary transient/limit/credential redispatch
    can create fresh `execute()` within the same episode, resetting
    worker-memory question budgets without changing its number or charged
    `requeue_count`. `RUN_MAX_REQUEUES` bounds charged worker-death retries,
    not total attempts or questions per episode or lifetime.
  - **The ✅ means "recorded", not "delivered".** It is added once uzi has
    stored your answer for the run to collect. In the narrow window of a
    rolling worker upgrade, a run resumed onto a worker from before this
    feature shipped will discard a pending answer without acting on it — so
    you can get a checkmark for an answer that never reached the agent. If a
    run you answered doesn't move, open it in uzi and answer there.
- **Steering a live run**: reply in the thread outside a gate and it's
  submitted as a follow-up instruction, with a ✅ reaction as the ack.
- **Interactive rate limit**: thread replies, question buttons, run-card
  button presses and the question, feedback and reject forms (opening and
  submitting them) share one limit of 20 per minute per Slack user. Only
  presses that open a form, question buttons, run-card button presses and form
  submissions count; **Approve** does not. Over the limit, a press or a thread
  reply is ignored without a reply, and a form submission shows **Too many
  requests, try again in a minute** on the form; nothing is sent.
- **Usage-limit pause & resume**: when a run parks on an Anthropic usage
  limit, its root status line edits to `⏸️ Paused · usage limit` and a
  matching reply is threaded under it; the first time the run is working
  again, a single `▶️ Resumed · usage limit cleared` reply is threaded under
  the same message, carrying how long it waited and — from the second pause
  on — the pause count. A Slack *edit* raises no notification, so the resume
  is a new reply rather than just the root line flipping back to `▶️ Running`.
  The separate resume reply is posted only when the run goes back to
  `running`; if it comes back straight into the plan gate, a question, or a
  finished state, that reply carries the news and no resume reply is added.
  So one pause episode is at most one pause reply plus one resume reply
  (bounded by the per-run retry cap).
- **Publication waits and holds** (#1324): when a finished run cannot
  publish because the forge is unreachable, it parks and keeps its work. The
  thread gets one `⏸️ Publishing paused · forge unreachable` line per owner
  episode, saying uzi is retrying automatically; later automatic retries of
  the same episode are not announced again. If the wait reaches its bound
  (`RUN_PROVIDER_PARK_MAX_DURATION`) or publishing cannot continue without
  model work or the recorded source, one `⚠️ Needs your attention ·
  publishing held` line says why and offers Resume (a new publication-only
  attempt, no model work) or Cancel from the run page. A
  `▶️ Resumed · publishing again` reply is posted only after you Resume a
  hold, not when a timed wait retries on its own. The branch and merge
  request are shown when known.
- **Scope-capped completions** (PRD #634): if you or a teammate stopped or
  narrowed a milestone-structured issue run's scope from the CLI or web (`uzi
  run stop` / `uzi run scope --through N` — see [Stopping or narrowing a
  run](./run-activity.md#stopping-or-narrowing-a-run)), the run's completion
  DM in the thread is labelled **"Completed — narrowed by operator scope
  directive"** and its context line shows how many of the plan's milestones
  actually shipped (e.g. `3 of 7 milestones`). This is **surface-only** —
  Slack shows the outcome after the fact, but you can't set a scope ceiling
  or stop a run at its completed milestones from Slack itself; use the CLI or
  web run view. (The card's **Cancel run** is different: it ends the run.)
- For a [Plan cross-check](./cross-check.md) park, the plan-gate card
  includes `Plan cross-check: <reason>` (for example, changes requested,
  blocked or timed out), with bounded, sanitized reason text. When the
  automatic revision rounds run out, the card reads `checker still requests
  changes after N rounds` if the latest check is a current REVISE result
  (it checked the presented plan, with a positive round), adding the final
  check's non-zero error, warning and info finding counts when it has any
  (for example, `(2 error, 1 warning findings in the final check)`). An
  exhausted gate without such a result reads `revisions exhausted`. Checker
  findings themselves stay out of Slack, only those counts leave uzi; open
  the run in uzi or use
  `uzi run get` to read them. Approve, request changes or reject from the current gate card
  as usual; earlier-plan findings do not certify a revised plan.
- Otherwise only status, repository path, issue number and title, MR link,
  and failure reason ever appear in a message — diff content never leaves
  uzi. **The plan body is the one exception**, deliberately (see the
  privacy note below): a gated plan, and each revision, does leave the box
  for the run thread.
- Approving or rejecting from the web UI updates the Slack message too (and
  vice versa), so a stale button press just gets a quiet "already handled".
- **Run judge and self-improvement**: if you've opted into the [run
  judge](./judge.md), a finished review arrives as a DM leading with 🔎 *Run
  review ready*, a fact row (verdict glyph + word, recommendation count, and a
  `code` chip per category), and the summary as a blockquoted excerpt with an
  Open-in-uzi link. If you've enabled the `self-improve` default job (see
  [Scheduling](./scheduling.md#default-jobs)) on a repo, you get a DM when a
  cycle is skipped because your vault is locked or the repo already has
  its maximum of open self-improvement merge requests. A started cycle
  sends no DM: the run itself and the merge request it opens already
  carry it. A judge or self-improvement
  run's *own* state changes (queued, running, completed) are never DM'd on
  their own — only the review-ready / cycle-skipped messages above, so you
  don't get noise like "judge run completed" for a run you never see on the
  board. The one exception is a self-improvement run that stops at a human
  plan gate (for example when the plan cross-check runs out of automatic
  revision rounds): you get one DM, ⏸️ *Self-improvement run waiting for plan
  approval*, with a link to the run. There is no card and no in-Slack
  approval; the plan and the checker's text stay on the run page, where you
  approve or revise. The DM follows the rules of a plan decision: the
  automation preference does not apply, and [quiet hours](#quiet-hours) hold
  it only if you let decisions wait. A DM held by quiet hours is sent by
  uzi's scheduled retry after the window, and a repeated state change for
  the same gate does not send a second copy in the meantime. While it is
  still waiting it can appear in the *While you were away* summary; rarely
  (when uzi fails to record a delivered DM, or Slack's reply to the post is
  lost) a delivered gate can still be listed there. Delivery is best-effort: after an api restart, or when
  Slack's reply to the post is lost, the same gate can be DM'd again.
- **Cross-check runs**: a plan or code cross-check run gets no DM of its
  own, neither for its state changes nor for a health flag. A plan
  cross-check's reason can appear on the parent run's plan-gate message;
  code cross-check findings go to the merge request's Code cross-check
  section (see [Cross-check](./cross-check.md)).
- **Incomplete Code cross-check**: when a completed run's advisory Code
  cross-check failed (and was not interrupted or superseded), the run's
  completion message in the thread adds one line such as `Code cross-check
  incomplete: model error. Publication continued.` The reason is one of a
  fixed set of phrases (`reason unavailable` for anything else), never
  checker output or findings. "Publication continued." appears only when the
  run recorded a valid merge request link. The line rides the existing
  completion message, so it adds no separate message, mention or nudge. If
  the run has no Slack message yet when it completes (for example Slack was
  linked mid-run), only the top-level message is posted and the line is not
  shown.
- **Run health nudges**: if a run you own gets flagged (stalled, looping,
  near timeout, waiting for a worker, or stuck too long awaiting approval —
  see [Run health](./run-health.md)), the root DM's `context` block picks up
  a `⚠️ <flag>` element (the status label itself doesn't change), and you get
  one threaded nudge — leading with a per-state glyph (💤 stalled, 🔁 looping,
  ⏰ near timeout, ⏳ waiting for a worker, ⏸️ awaiting approval) — at most
  once per cooldown window (30 minutes by default, admin-tunable) even if the
  run flaps between flags in that time. An approval-idle nudge threads under
  the existing plan-gate message, right next to its action buttons.
  A run that enters its own custody hold bound (its open holds reach `custody_hold_limit`
  while your owner total may still be below it) gets a threaded nudge headed "⏳ This queued run
  cannot start." followed by the reason (its own custody hold limit has been reached),
  under the same cooldown; it is distinct from the owner-level custody DM (one coalesced
  direct message per owner blocked episode, sent when the owner reaches the custody hold
  limit; see [Run recovery](./run-recovery.md)).
  For that cause the root's context flag reads `⚠️ at its own custody hold limit`
  instead of `⚠️ waiting for a worker`; every other waiting-for-a-worker cause keeps
  the generic flag.
  When the run recovers, the `⚠️ <flag>` context element drops off on its own
  and nudging stops — no action needed.
  A cross-check run is never nudged (see above).
- **Vault-locked nudge**: Off users receive no vault-lock notice. If your
  protected vault is locked (e.g. after a deploy
  restarts the api) and it's blocking work that needs the vault — a run that is
  queued, awaiting your approval, or awaiting your input, or a due schedule — you
  get a one-time DM telling you to unlock so that work can proceed — it fires for
  any locked vault with blocked work, not only after a deploy, and clears once
  you unlock. Unlock the same way you always do: the in-app banner or password
  prompt, not from Slack.
- **Autofix, rework, and override decisions**: three more one-time DMs, each
  linking straight to where you act. **"CI auto-fix stopped"** fires when
  [automatic CI fixing](./ci-autofix.md#the-loop-guard) halts on a branch
  (attempt cap or no-progress), and links the pipeline when the URL is safe
  to show. **"MR rework stopped"** fires when [automatic MR
  rework](./mr-review-watcher.md) hits its per-MR cap, and links the run
  page. **Guardrail override decided** fires when an admin approves or
  rejects your [guardrail override
  request](./admin-settings.md#guardrail-override-per-repo), and links the
  Repos page. All three need Slack enabled and your account linked, like
  every DM here. If Slack does not take one of the two halt DMs the first
  time (a full queue, a Slack error), uzi retries it every few minutes for
  up to about a day, so you may rarely see one twice or a while after the
  halt; the override decision DM is not retried.

  The internal notification event log has a nominal retention target of 200
  rows per user. Pending halt DMs below the retry attempt cap are exempt;
  rows tied at the retention timestamp boundary can also keep the total above
  200. After a successful delivery stamp (including a terminal no-link outcome)
  or the final retry claim, uzi attempts best-effort pruning of eligible older
  rows, even if the final claim's stored render is corrupt. When pruning succeeds,
  cleanup needs no later notification, so an idle user's log can converge toward
  the target. Prune failures are logged without undoing delivery settlement or
  retry exhaustion. There is no historical settled-backlog sweep or unconditional
  cleanup guarantee.

### Choosing what pings you

Each informational notification belongs to one of four classes, and for each
you choose whether uzi pings you or stays quiet. **Ping me** is the default for
every class and behaves exactly as uzi did before this choice existed.

| Class | What it covers | Choices | Default |
|---|---|---|---|
| Run finished (`outcome`) | A run's final reply in the thread, also shown in the DM conversation (same single message): completed, failed, cancelled, plan rejected | Ping me / Card only | Ping me |
| Progress (`progress`) | Milestone lines; the timed usage-limit pause line; `Publishing paused · forge unreachable`; and the plain `Resumed` line after any pause or hold that did not involve a credential switch (usage-limit clear, publishing again) | Ping me / Card only | Ping me |
| Health (`health`) | Run health nudges: stalled, looping, near deadline, waiting for a worker, and the approval-idle reminder | Ping me / Card only | Ping me |
| Automation (`automation`) | A scheduled run paused, a self-improvement cycle skipped, CI auto-fix halted, MR rework halted, a judge review ready | Ping me / Digest only / Off | Ping me |

Set it in **Settings → Notifications** (the Slack section, under **Choosing
what pings you**), or from the CLI with `uzi settings slack get` and `uzi
settings slack set` ([CLI reference](./cli.md#slack-notification-settings)).
The controls are disabled while your Slack notify toggle is off, and that
toggle still overrides these choices: with it off, no run or automation
notification is sent whatever you chose here (the test DM you trigger yourself
still is).

**Always posted.** No choice turns these off:

- decisions: the plan approval gate and questions;
- holds that need you: publication held, iteration limit, provider hold,
  weekly reserve pause, any pause that waits for **Resume**, and a provider
  gateway limit with no retry time;
- a completion narrowed by an operator scope directive;
- a completion that carries a code cross-check advisory (or whose advisory
  could not be read);
- a usage-limit pause that carries the weekly-limit reason and fix;
- a resume that names a credential switched during the pause;
- account notices: vault locked, early limit reset, weekly limit warning,
  guardrail and guard-role notices, custody and health episodes, link
  confirmation and test DMs, and any notification kind uzi does not know.

These ignore your class choices. [Quiet hours](#quiet-hours) can still hold
all of them except account notices, and decisions only if you opt in.

**What Card only does.** It skips only the ping. The live card still updates,
so the run's current state stays visible, and uzi's bookkeeping advances as if
the reply had been posted. Switching back to **Ping me** therefore does not
replay old milestone or pause lines. A completion or health event that uzi
redelivers on its own after you switch back follows your current choice.

- Card only needs the live card. Runs that never get a card (chat,
  cross-check, judge and self-improvement runs) ping as before.
- The card is a best-effort refresh of the run's current state, not a log: a
  short pause that ends before the card's next refresh may never appear on it.

**What Automation = Off does.** The notice is not sent to Slack. uzi records it
as handled by preference and does not retry it.

**What Automation = Digest only does.** The notice is not sent as its own DM.
It waits and appears in your next [daily digest](#daily-digest) instead. Digest
only needs a daily digest time: see [Digest only](#digest-only).

The same settings are available over the API: `GET /api/me/slack/prefs`
returns your four choices and `PUT /api/me/slack/prefs` replaces the ones you
send (omitted classes keep their value). The `PUT` takes a session cookie with
CSRF or a `uzc_` CLI token; a read-only `uza_` admin token is refused. Values
are `ping`, `card_only` and `off` as each class allows above; Automation also
accepts `digest_only`, which needs a digest time (see [Digest only](#digest-only)).
The same route carries
[quiet hours](#quiet-hours): `quiet_start` and `quiet_end` (both `HH:MM`, sent
together, or both `""` to turn quiet hours off), `decisions_respect_quiet`
(boolean), and the read-only `tz` and `tz_source`. A single time, a malformed
time (`24:00`, `7:00`, seconds) or equal times is refused with a 400. It also
carries the [daily digest](#daily-digest) time as `digest_at`: `"HH:MM"` sets it,
`null` (or `""`) turns the digest off, and leaving the key out keeps it. `GET`
always returns the key, `null` when the digest is off; a server that predates
the digest leaves it out, which is not the same as off. A malformed `digest_at`
is refused with a 400.
The route also carries [Run card details](#run-card-details) as
`show_run_details` (boolean). A `PUT` that sends none of the settings is
refused with a 400.

### Run card details

The live run card is compact by default. **Show run details** adds the detail
lines back to the card of a run that is still active. It is off for everyone,
including users who had Slack notifications before the setting existed, and it
is separate from [what pings you](#choosing-what-pings-you): it changes what the
card shows, never what pings or when.

| | Compact (default) | Show run details on |
|---|---|---|
| Status line, body, holds and queue reason | shown | shown |
| Progress, milestone and phase; the milestone plan | shown | shown |
| Health warning, and the deadline when shown | shown | shown |
| Merge/pull request link | shown | shown |
| Cancel and Extend buttons, `Updated` footer | shown | shown |
| Now note | hidden | shown |
| Last activity (time, agent, tool, detail) | hidden | shown |
| Start time, budget, harness and model, tokens and cost | hidden | shown |

Health and the deadline stay on the compact card because they are state, not
telemetry: with **Health** set to **Card only**, the card is where the warning
shows. With details on, the card is the detailed card as before.

It applies to active (non-terminal) cards only. The finished-run card, with its
tokens and cost line, and [App Home](#app-home) are the same in both modes.

Set it in **Settings → Notifications** (the **Show run details** checkbox),
with `uzi settings slack set --show-run-details` (`--show-run-details=false` to
go back to compact; `uzi settings slack get` prints `Run card details: shown`
or `Run card details: hidden (compact card)`), or over the API with
`show_run_details` on `PUT /api/me/slack/prefs`
([CLI reference](./cli.md#slack-notification-settings)).

**When the change shows.** Each card redraw reads your stored setting, and
saving it does not redraw a card. The card changes at its next update: a run
event, a decision, or routine reconciliation (which re-checks a card on a new
event, a changed status or health, or a check older than 10 minutes). After the
upgrade, an active card is redrawn compact on its next update, which can come
from a run event, a decision, or routine reconciliation (the sweep re-checks a
linked, notifications-on owner's active cards on a new event, a status or
health change, or when the last check is over 10 minutes old), so an idle card
may be redrawn at startup or shortly after.

**When uzi cannot read the setting.** With no saved row, no store wired, or a
failed read, the card renders compact and the write goes ahead: a lookup
failure does not abort rendering. The lookup runs synchronously with its own
2-second deadline, which cancels the read; the card update waits for the read to
return, so a slow lookup can delay that update and the updates queued behind it.
uzi makes no elapsed-time guarantee.

**Rolling back.** The setting is a column added by a migration. Rolling back
past that migration drops the column (the migration's `Down` drops it) and loses everyone's choice; upgrading
again starts everyone at off. See also [Rolling back uzi](#rolling-back-uzi).

### Quiet hours

Quiet hours stop uzi from pinging you in Slack during a daily window, for
example overnight. Whatever would have pinged you waits, and when the window
ends uzi posts one **While you were away** DM instead of replaying each event.
Set a window in **Settings → Notifications → Quiet hours** (two times and
**Save quiet hours**), or with `uzi settings slack set --quiet 22:00-08:00`
([CLI reference](./cli.md#slack-notification-settings)). It is off by default.
The window is two times of day in your time zone; it may cross midnight
(`22:00` to `08:00`), and the two times must differ.

**What waits.** Inside the window, these do not post. Each waits for the
summary instead:

- the thread replies of Run finished, Progress and Health that are set to
  **Ping me** (a class set to **Card only** stays card only, and an automation
  class set to **Off** stays off);
- automation notices set to **Ping me**;
- the holds and replies that no class choice can turn off: holds that need you,
  scope-capped completions, completions with a cross-check advisory, the
  weekly-limit pause reply, and a resume that names a credential switch.

**What still posts.**

- **Account notices never wait**: vault locked, early limit reset, weekly limit
  warning, guardrail and guard-role notices, custody and health episodes, link
  confirmation and test DMs, and any notification kind uzi does not know.
- **A run's live card and its first message.** The card keeps updating, and the
  first message of a run that starts inside the window still notifies, as it
  does for every [class choice](#choosing-what-pings-you).
- **Decisions, unless you opt in.** The plan approval gate and questions post
  immediately. Turn on **Let decisions wait too** (CLI:
  `--decisions-respect-quiet`) to hold them as well. The switch is available
  once a window is saved (in Settings; the API and CLI accept it at any time).

**When the window ends.** uzi checks again before it posts anything:

- A plan gate or question that waited is posted to the run's thread as a normal
  actionable card, but only if the run still waits on that exact plan revision
  or question. One you approved or answered elsewhere in the meantime, or a
  plan revision that a newer one replaced, is dropped. A self-improvement
  run's gate is sent as its standalone DM instead (see *Run judge and
  self-improvement* above).
- One **While you were away** DM lists what survived. Decision lines read
  `Plan ready` or `Question`, the repository, issue number and title, and an **Open in uzi**
  link (no link when uzi has no base URL configured); a decision whose card is
  not yet posted ends with `waiting`, or `waiting, posting failed` after a
  failed post, which uzi keeps retrying. The other lines are re-checked: a
  progress line is dropped once the run has finished, a health line only while
  the run is still flagged, and a hold only while the run is still held. A line
  never claims a card exists. If nothing survives, no DM is sent. The summary
  does not replay or broadcast any individual final reply.
- If several windows passed (for example the API was down), one summary covers
  all of them, however old; there is no lateness cut-off for quiet hours.
- The DM lists at most 20 lines and ends with `N more in uzi` for the rest.
  Each owner keeps at most 200 waiting informational lines, quiet-hours and
  [Digest only](#digest-only) lines together (the oldest are folded into the
  `N more` count); decisions are never dropped to make room.

**Sent at most once.** Slack gives `chat.postMessage` no way to detect a
duplicate, so uzi never resends a summary whose result is unknown. Each
summary is recorded before it is sent. If Slack definitely refused it (rate
limit, bad auth, channel gone and similar), uzi tries it at most three times in
all (the first attempt and up to two retries). If the outcome is unknown (a timeout or a lost connection after the
request, a Slack 5xx, or the API restarting mid-send), the summary is marked
ambiguous and is **not** resent: the lines it covered are treated as handled,
so a lost summary is not retried and can leave those lines unseen in Slack.
A lost summary deletes no run or schedule from uzi: a run's live card still shows
its current state and the web UI still shows your runs and schedules. The lines
the summary carried were never posted to a thread (quiet hours held them instead
of posting them), and a notification line has no card or thread at all (a
schedule error, or a CI auto-fix or MR rework halt); uzi's notification record
follows its own retention, so a lost summary can leave those lines unseen. uzi tries to post each waiting decision's card to its run's thread before
the summary. If that post fails, the decision stays open in uzi and is retried
separately, so for a while you may see neither the card nor the summary in
Slack; the decision is always available in the web UI.

**Time zone.** The window is read in the zone Slack reports for your linked
account (the `tz` of `users.info`; the `users:read` scope is already in the app
manifest above). The [daily digest](#daily-digest) time is read in the same
zone. uzi fetches it when you link your account, when you save quiet hours or a
digest time with no zone fetched for the current Slack account, and in the
background (for owners with quiet hours or a digest time) when the last attempt
is more than 24 hours old, so a given account is fetched at most once a day
apart from the link confirmation. A failed fetch keeps the
previous zone. If Slack reports no zone, or an unusable one, uzi uses **UTC**
and Settings says "Times are using UTC: Slack did not report a time zone";
`uzi settings slack get` and the `tz` and `tz_source` API fields (`slack` or
`utc_fallback`) show the zone in use. Relinking, **Not me** and a re-match
clear the stored zone, so a previous member's zone never schedules your DMs.
Daylight-saving changes are handled by instant: a window end that falls in a
skipped hour is the moment the clock jumps past it, and a repeated hour does not
reopen a closed window or send a second summary.

**Pacing.** Summary DMs, digests and decision re-posts are paced at the moment
of the request so a burst of owners cannot flood Slack: at most one per second
per channel and 30 per minute across all channels, at the lowest priority for
the summary and the digest, and they back off on a Slack `Retry-After`. The
scheduler takes at most 100 owners per minute for summaries, least recently
checked first and then oldest slot, and 100 for digests, oldest due first; the
rest wait for the next minute. A post the pacer refuses is
not sent and does not use up one of the three attempts. One exception: a waiting
decision whose run has no Slack thread yet is handed to the live card, which
creates the thread and posts the decision on its normal path, outside these
limits.

**Retention.** Waiting lines hold only references (run, kind, plan revision or
question id), never message text, and are rendered when the summary is built. A
line already summarized or dropped is deleted after 7 days. An informational
line that is still waiting and that no send has taken is deleted too when it is
more than 7 days old and its owner cannot be reached at that moment
(deactivated, Slack notifications off, or unlinked), or when its first delivery
failure is more than 7 days old, whether or not the owner can be reached now. A
brief unlink can therefore remove a line that was already more than 7 days old.
A notice deferred again onto a different route (quiet hours, then
[Digest only](#digest-only)) starts its failure count over, so a failure
recorded on the old route cannot expire it before the digest that now holds it;
one deferred again on the same route keeps its first-failure age.
Open decisions are never deleted while they are open.

### Daily digest

The daily digest is one Slack DM a day that gathers what waits on you and what
happened since the last one. It is off by default. Set it in **Settings →
Notifications → Daily digest** (the switch, a time and **Save digest time**), or
with `uzi settings slack set --digest 08:30` (`--digest off` turns it off;
[CLI reference](./cli.md#slack-notification-settings)). Over the API it is
`digest_at` on `PUT /api/me/slack/prefs` (`"HH:MM"` or `null`). Like every DM here
it needs Slack notifications on and your account linked.

The time is a time of day in your time zone: the zone Slack reports for your
linked account, or **UTC** when Slack reports none or an unusable one (see
**Time zone** under [Quiet hours](#quiet-hours); Settings shows which one the
digest time uses). A time that does not exist on a daylight-saving day is due at the next valid
instant, and a repeated hour sends one digest, not two. A digest time you save
never sends for a time that has already passed today: save `08:30` at 10:00 and
the first digest is tomorrow's, and changing the time starts over the same way.

**What it contains.** A header with your local date (`Your uzi digest ·
Tuesday 1 Dec`) and up to three sections, each listing at most 10 lines and
ending with a link to uzi for the rest:

- **Waiting on you**: the plan approvals and questions that are open now,
  oldest wait first, each with how long it has waited and an **Open in uzi**
  link. The header count reads `10+` when more than 10 wait, and the link
  reads `more in uzi` with no number.
- **Finished since the last digest**: runs that completed, failed or were
  cancelled in the window below, with the merge request link when there is one
  and an **Open in uzi** link. The count is capped at `1000+`, and the link
  reads `N more in uzi` (`N+ more in uzi` past 1000).
- **Scheduled (latest fire each)**: for each of your enabled schedules that
  fired in the window, its latest fire: `started N`, `held (capacity)`,
  `skipped (<reason>)` (with `, +N more` inside the parentheses when more than
  one candidate was skipped), `nothing matched`, `nothing started` (matched
  but nothing started) or `fired` when the fire record cannot be read. Below those come the automation
  notices that waited under [Digest only](#digest-only), and an `N more in uzi`
  line for fires and notices past the 10-line limit or folded into the notice
  overflow count (see [Digest only](#digest-only)). Notices past the limit are
  counted without being looked up, and the send still treats them as handled.

Under the sections, one line gives your usage for the last 7 days, for example
`Last 7 days: 1.2M tokens · $4.10 est. (2 subscription, 1 unreported runs)`:
tokens always, a dollar estimate only when the metered cost is above zero, and
the subscription and unreported run counts whenever either is nonzero, with or
without dollars. A **Notification settings** link follows. Links open uzi, use
the **Public base URL** (step 3) and are left out when none is set. Titles,
repository paths and schedule names are cleaned and escaped like every other
Slack message, so a title cannot add a link or a mention.

**When no digest is sent.** If all three sections are empty, no digest is sent
that day. Usage alone does not trigger one.

**What the window covers.** Finished and Scheduled cover the time since your
previous *posted* digest (the first digest covers about the previous 24 hours),
but only Finished is lagged. Its window starts 5 minutes before the moment the
previous digest was built and ends 5 minutes before this one is built, so
windows are contiguous and a run that finished in the last few minutes before a
digest appears in the next one. Scheduled has no lag: it runs from the moment the
previous posted digest was built to the moment this one is built, because uzi
keeps only each schedule's latest fire and a lag would drop a schedule that fires
more often than every 5 minutes. A fire stamped just before a digest is built
but saved after uzi read it can still fall between two digests, as can a gap
between the API and database clocks. Neither window has a lower bound: after
days without a posted digest it reaches back to the last one, and a digest whose
result was unknown (below) does not move that start, so its lines can repeat in
the next digest.

**When it is sent.** At your time. If uzi was down, the digest can still start
sending up to 3 hours late. The 3 hours bound when the send starts: uzi checks
the cutoff immediately before it marks the send as started, and the final DM
check and send preparation can push the actual Slack request slightly past 3
hours. After the cutoff the day's digest is skipped and recorded as late, and
notices it would have carried wait for the next digest. A digest with nothing to
show whose reads finish after the cutoff is recorded as late, not as empty, and a
day more than 48 hours past its time is not picked up at all. Quiet hours do not
hold a digest: it posts at its time even inside your quiet window.

**Sent at most once.** Slack gives `chat.postMessage` no way to detect a
duplicate, so uzi accepts at most one digest per day for your account and never
resends one whose result is unknown. Each digest is recorded before it is sent.
If Slack definitely refused it (rate limit, bad auth, channel gone and similar),
uzi tries it at most three times in all. If the outcome is unknown (a timeout or
lost connection after the request, a Slack 5xx, or the API restarting mid-send),
the digest is marked ambiguous and is **not** resent: the Digest-only notices it
covered are treated as handled, so a lost digest can leave them unseen in
Slack. A lost digest deletes no run or schedule from uzi: a run's live card still
shows its current state and the web UI still shows your runs and schedules.
Digest-only notices are DMs, not thread posts, so none of them appears on a card
or in a thread (whether or not it names a run), and uzi's notification record
follows its own retention, so a lost digest can leave such a notice unseen.

### Digest only

**Automation = Digest only** posts no DM for an automation notice (a scheduled
run paused, a self-improvement cycle skipped, CI auto-fix or MR rework halted,
a judge review ready). Each waits and appears under **Scheduled** in your next
[daily digest](#daily-digest), whatever your quiet hours say. A halt notice is
recorded as handled by preference, so uzi does not retry it as a DM.

- **It needs a digest time.** Choosing Digest only with no daily digest time
  saved is refused with "Set a daily digest time before choosing Digest only for
  automation". In Settings, the option stays disabled until a time is saved. In
  the CLI, pass `--digest HH:MM` in the same command.
- **The digest stays on while it is chosen.** Turning the digest off while
  Automation is Digest only is refused with "Choose Ping me or Off for
  automation first". Change Automation first, or in the same save (`uzi
  settings slack set --automation ping --digest off`).
- **Notices wait at most 7 days.** A notice older than 7 days when a digest
  claims its slot is dropped, including one a skipped digest released after it
  crossed 7 days. A notice the digest has already claimed is still listed even
  if it crosses 7 days before the message is built. Only the Slack line is dropped: uzi's notification record follows its own
  retention. A repeated notice for the same event refreshes its age, and one
  that moves from quiet hours to the digest also starts its failure count over
  (see **Retention** under [Quiet hours](#quiet-hours)).
- **Switching away.** Notices already waiting stay with the digest and are not
  turned back into DMs when you switch to Ping me. If you then turn the digest
  off, nothing carries them and they are dropped after 7 days. A notice already
  queued for delivery when you switch back to Ping me can still post one DM.
- **At most 200 wait, and the extra count is a lower bound.** Past the limit
  (200 informational lines per owner, shared with quiet hours), the oldest fold
  into the digest's `N more in uzi` count. That count stops growing once its
  oldest folded notice is 7 days old, so it can under-report.
- **Failures favour not losing the notice.** If uzi cannot read your
  preferences at that moment, or can prove the notice was not recorded as
  waiting, it posts the DM as under Ping me. If it cannot tell whether the
  notice was recorded, it posts nothing.

## Markdown rendering

The bodies an agent or model writes — chat answers, judge/self-improvement
summaries, plan gate bodies, and clarification questions — are rendered from
CommonMark into Slack's own mrkdwn dialect (`SlackMrkdwn`,
`api/internal/slacksvc/mrkdwn.go`), not just escaped: **bold**, _italic_,
headings, bullets, numbered lists, ~~strikethrough~~, code spans/fences, and
blockquotes show up formatted, and an `[label](https://…)` link becomes a
clickable Slack link — only for `https://`; any other scheme prints as plain
escaped text, no link. Tables, images, and raw HTML degrade to escaped plain
text rather than breaking the message.

This is injection-safe on the same terms as the older whole-blob escape it
replaces: all text is still `&<>`-escaped, so a mention like `<@U123>` or an
attempted `<https://evil|Open>` inside model-authored text stays inert rather
than becoming a live Slack mention or link. The status/repo/title/link chrome
around these bodies is unaffected — it's still per-field escaped, not run
through this renderer, since it carries uzi's own trusted markup.

## Chatting from Slack

Send the uzi bot a **top-level DM** (not a thread reply) and it opens a
conversation — the same [Chat](./chat.md) you get on the web, answered by your
own worker on your own Anthropic token, streamed back into a thread on your
message.

- **Continue in the thread.** Reply in the thread to send the next turn. A new
  top-level DM while a chat is already live is refused with a pointer to the
  open one — you get one conversation at a time (a worker serves one chat at a
  time by default).
- **No worker connected?** The chat is queued and the status line says so —
  start your worker and it'll pick up where you left off; your messages are
  saved.
- **Draft an issue or start a run.** Ask uzi to file an issue or start a run on
  an existing issue and it posts a **card** with **Create** / **Start** buttons.
  Nothing is written until you click — the write goes through your own
  connection, gated exactly like the web (an issue without the `uzi` label is refused with
  the reason). A repo or issue that *says* "start a run on #42" can at most
  produce a card, never a run.
- **Cancel or steer a run.** Ask it to cancel a run and it posts a card with a
  danger **Cancel run** button gated by a confirm dialog — pressing it cancels
  through your own connection, the same as the web. Ask it to steer a live run
  and it posts a card with a confirm-gated **Steer** button; pressing that
  button sends nothing by itself — it asks you to **reply in the thread** with
  your instruction, and that reply is what's submitted as the follow-up to the
  target run (there's no modal). Steering only works on issue runs — pointed
  at a chat, it's refused with a message telling you steering applies to issue
  runs, not chats. The same guardrail as above holds: content that *says*
  "cancel run X" or "tell run X to …" can at most produce a card, never
  cancel or steer anything on its own.
- **End / Continue.** The status message carries an **End chat** button while
  the conversation is live and a **Continue** button once it ends (it went
  quiet, hit its turn limit, or you ended it) — Continue resumes it in a fresh
  thread.

## App Home

The uzi app's **Home** tab in Slack is your overview: what is waiting on you,
what is running, what finished in the last day, and your usage for the last 7
days. It shows your own runs only. uzi publishes it when you open the tab and
keeps it current as your runs change ([Staying current](#staying-current)).
Home is read-only: each row has a button that opens the run in uzi (**Open in
uzi**) or in its Slack DM thread (**Open thread**, see
[Thread links](#thread-links)), so to approve, reject or answer, use the run's
DM thread or the web UI. **Open in uzi** and the other uzi links on Home use the
**Public base URL** (step 3), so set it to an address your teammates can reach.

Like every Slack surface, Home is best-effort: if a read or a publish fails,
uzi logs it and retries or waits for your next open, and no run is affected.

### Turn it on for an existing install

An app created from the manifest in step 1 already has Home. An app created
before App Home needs two additions to its manifest:

1. Open [api.slack.com/apps](https://api.slack.com/apps), pick the uzi app, and
   open **App Manifest** in the sidebar.
2. Add `home_tab_enabled: true` under `features.app_home` and
   `app_home_opened` under `settings.event_subscriptions.bot_events`, exactly as
   in the manifest in step 1.
3. Save the manifest.

**No new OAuth scope is needed.** `app_home_opened` needs none, the
`bots.info` call uzi makes to identify its app uses `users:read`, which the
manifest already has, and the [thread links](#thread-links) use
`chat.getPermalink`, which Slack documents as needing no scope. uzi needs no new
setting and keeps its bot token. If Slack still shows a banner asking you to
reinstall the app, follow it; a new token for the same app and workspace is the
same installation to uzi (see [Replacing the Slack app](#replacing-the-slack-app)),
so paste it in step 3 and nothing else changes.

**Home stays empty until the manifest is updated**: until then Slack sends uzi
no open event, so there is nothing for uzi to publish. After you save, open the
app's **Home** tab in Slack; uzi publishes on that open.

### What Home shows

A **Last 7 days** line and when the view was last updated sit at the top, then
three sections in this order:

- **Waiting on you**: plan gates (**Plan ready**, with the revision number) and
  questions the agent is waiting for you to answer, longest wait first, each
  with when the wait began. A plan the agent is re-planning after your
  feedback is listed under Running instead. When more are waiting than fit, the
  section ends with **More decisions waiting in uzi** and a link to the Runs
  page.
- **Running**: every other run that has not finished (queued, working, paused,
  or waiting on a limit or recovery), newest first. A working run shows a
  progress bar, percent and milestone when it has an estimate; a queued run, or
  one waiting on a limit, recovery or re-plan, shows a line saying why.
- **Finished in the last 24 h**: completed, failed and cancelled runs that ended
  in the last 24 hours, newest first, each with its MR link when there is one,
  a failed run's failure reason, and when it finished.

Each section shows at most 10 rows. Running and Finished end with **…and N
more** and a link to the Runs page in uzi when they have more. Running and
Finished are drawn from your newest 200 runs, as the footer says; Waiting on you
is read separately, so an older plan gate still shows even when you have more
than 200 newer runs. Home lists the same runs as the Runs page, so chat, judge
and cross-check runs are not listed.

The **Last 7 days** line is your token total for the last 7 days and, when
there is one, an estimated cost (`$X est.`). If runs in that window used a
subscription credential or reported no cost, the estimate is marked
**(incomplete: K subscription, U unreported runs)**, naming only the counts that
are not zero, because it may not cover them. When the dollar sum is zero there
is no dollar figure, never a fake `$0` (see [run cost](./run-cost.md)). The
**Updated** time is when uzi read the data for the view on screen. uzi normally
skips republishing a view that has not changed, so it can be older than your
last open.

Each row is a line (status glyph and word, `repo#issue`, title) with a button to
the run (**Open in uzi** to its page in uzi, or **Open thread**, see
[Thread links](#thread-links)), and a detail line under it when there is one
(progress, when a decision started waiting, MR link and finish time). Content is
minimized and inert, like the live run card: titles, repository paths and
failure reasons are plain text, scrubbed of known credential patterns and cut to
length (titles, repository paths and failure reasons to 120 characters), so
markup, mentions and links in them do not act. Home carries no plan or question
text, no review comments, no Now note or activity, and no tokens or cost per
row. An MR link appears only when its URL passes the same safety check as the
card's PR link.

### Staying current

uzi is told when you open the tab, not when you leave it, so it keeps the Home
it has published current whether or not the tab is still showing. After you have
opened Home, uzi checks it again when one of your runs changes state or health,
or its plan gate or question status, and republishes only if what Home shows
has changed. A change to a run's activity, token usage or Now note does not
trigger a check, so a progress bar can be behind until the next one (the next
state change, or your next open; opening the tab refreshes it too). uzi reads
your runs and publishes them to one Slack member's Home at most once every 10
seconds, so changes within 10 seconds of the last refresh are combined into one
refresh of the latest state (see
[Good to know](#good-to-know) for the pacing and its one exception).

- **Only members who opened Home since `api` last started are refreshed.** A
  restart forgets them until they open Home again. uzi tracks at most 1,000
  such members: past that, the one whose Home was published longest ago drops
  out until it opens Home again. A member whose link ends or changes drops out
  too.
- **A refresh can be missed.** uzi drops a change when too many are pending at
  once, and a publish can fail. The view then waits for the next change or your
  next open.
- **Late blank views are repaired on a best-effort basis.** When uzi sends a
  blank view (a cleared Home, the link prompt or the first placeholder) and
  Slack's answer is lost or times out, Slack may still apply it late and wipe
  your Home. For the next 24 hours uzi therefore does not skip a refresh for
  that member as unchanged. A refresh republishes against the newest view
  hash uzi holds (an open can supply a newer one than Slack last
  acknowledged), or starts over from a placeholder when it holds none. If
  Slack reports a conflict, uzi reads and publishes your Home once more; a
  conflict only says the view changed, not that it is blank. This needs an
  open or a run change to trigger it, and is forgotten on an `api` restart,
  when the member drops out of the tracked set or when the Slack installation
  changes. After 24 hours the usual unchanged-view skip resumes, though an
  unchanged refresh still republishes while no fingerprint is recorded (a
  publish inside the window records none; a later successful publish of
  changed content records one). A second conflict ends that
  refresh; a later open tries again. The conflict retry skips the 10-second
  pacing but stays within the Slack rate limit.

### Thread links

A row's button opens the run's Slack DM thread (**Open thread**) only when uzi
holds a verified link for it. Every other row opens the run's page in uzi
(**Open in uzi**). A row gets **Open thread** only when all of these hold:

- uzi has a verified DM for you: your Slack link is confirmed and active, your
  notify toggle is on, and that DM belongs to the Slack member whose Home is
  being published. With notifications off, every row keeps the web link.
- The run's card is in that same DM and uzi has not marked it for replacement
  (see the last paragraph). A run uzi never posted a card for has no thread to
  link.
- uzi holds that message's permalink, which it asks Slack for with
  `chat.getPermalink`.

uzi fetches permalinks in the background after each refresh: at most 10 per
refresh, within their own rate limit, so a row shows **Open in uzi** first and
**Open thread** on a later refresh (your next open, or the next time one of your
runs changes). A permalink that Slack does not return, or that uzi will not put
on a button because it is not a safe `https` link, is not asked for again for 10
minutes, and its row keeps the web link.

uzi keeps up to 1,000 fetched permalinks in memory, so a restart of `api` sends
the rows back to the web link until they are fetched again. It does not re-check
a kept permalink against Slack, so one can outlive a message you deleted in
Slack. When a run's card moves to a new message (uzi does this when your
verified DM changes, for example after you relink to a different Slack account),
its row falls back to the web link on the next refresh and picks up the new
thread's link once uzi has fetched it.

### Who sees Home

Only a Slack member whose account is linked (step 4) to a confirmed, active uzi
user sees run data, and only that user's own runs, an admin's included. Anyone
else who opens the tab, including an unconfirmed link or a deactivated account,
sees a prompt to link ("Link your uzi account in uzi → Settings →
Notifications to see your runs here.") with no run data. Home does not depend on
the notify toggle: turning notifications off stops DMs, but Home keeps showing
your runs for as long as the link stays confirmed (its rows then open the run's
page in uzi, not its [thread](#thread-links)). After you confirm a new link,
open the Home tab again to see your runs.

When a link ends or changes, uzi replaces what that Slack member was shown, so
the runs shown before are cleared. This holds whether or not the notify toggle
is on. The changes it reacts to:

- You press **Confirm** or **Not me** in the link DM, the email auto-match links
  or relinks a Slack member, you change or clear your own override (Settings →
  Notifications), or an admin deactivates or reactivates the account. These are
  queued for clearing the moment they are saved, and the clear goes out as soon
  as uzi can send it.
- Any other change, such as an edit made directly in the database, is caught by
  a re-check that runs when uzi starts and every 5 minutes. The re-check works
  through at most 200 rows per pass, so a large backlog or Slack rate limits can
  delay it.
- A clear that Slack does not accept (rate limit, outage) is retried: a queued
  clear at the next attempt, and otherwise by the re-check, until Slack accepts
  it.
- A change that commits at the moment a Home is being published can leave that
  one view on screen until the clear that follows it.

A Slack member who still has a confirmed, active link after the change (for
example, one relinked to a different uzi user) sees a neutral "Your uzi Home is
updating." placeholder until they open Home. A member with no such link sees the
link prompt. Clearing needs a working bot token: with Slack unconfigured, uzi
cannot clear anything.

### Replacing the Slack app

uzi works out which Slack installation it publishes to from its current bot
token: the workspace (and enterprise, on Enterprise Grid) and the app, read with
`auth.test` and `bots.info`. It keeps its record of which Homes show run data
per installation, and it holds one bot token, so it can only reach the Homes of
that token's installation. A new token for the same app and workspace (a
rotation or a reinstall) is the same installation. A token for a different app
or workspace is a different one, and from the moment you switch:

- uzi cannot clear the Homes of the old installation, so they keep their last
  view, and the new installation's re-check does not touch the rows written
  under the old one. They stay in `slack_home_views`.
- Home opens that Slack delivers for the old installation are ignored, and uzi
  no longer refreshes those Homes.

Before you switch to a different app or workspace, do one of these:

1. Keep the old bot token configured until no row of the old installation is
   mismatched, meaning every Home whose link ended or changed has been cleared
   (the re-check runs every 5 minutes). Find the old installation's key in the
   `api` log (the `slacksvc: home installation` line, logged once `api` has
   identified the bot token's installation after each start, and whenever that
   installation changes), or with
   `SELECT DISTINCT install_key FROM slack_home_views;`, then check that this
   returns 0:

   ```sql
   SELECT count(*) FROM slack_home_views s
   WHERE s.install_key = '<old key>' AND s.has_run_data
     AND NOT EXISTS (
       SELECT 1 FROM users u
       WHERE u.id = s.user_id
         AND u.slack_resolved_id = s.slack_user_id
         AND u.slack_link_confirmed_at IS NOT NULL
         AND u.is_active
         AND fn_slack_link_generation(u.slack_resolved_id, u.slack_link_confirmed_at)
             = s.link_generation);
   ```

   A Home whose last publish had an unknown outcome can keep a row counted for
   up to 24 hours (see [Rolling back uzi](#rolling-back-uzi)).

2. Or remove the old app from the workspace in Slack. Check in Slack that the
   old app is gone and its Home tab no longer opens: uzi cannot verify this.

Then switch the token (step 3). Option 1 clears the Homes whose link already
ended, but a Home of a user who is still linked is not mismatched: it stays on
screen in the old app, and if that link ends later uzi can no longer clear it.
Only option 2 can remove those, and only if Slack drops the old app's Home with
the app.

### Rolling back uzi

The `slack_home_views` table is uzi's only record of which Slack Homes show run
data, and a uzi release without App Home cannot clear them. Before you roll
back past the migration that adds it (its `Down` drops the table), check:

```sql
SELECT count(*) FROM slack_home_views WHERE has_run_data;
```

Run this final check with every `api` replica stopped: while a Home-capable `api`
runs, a member can open Home after the count reads 0, and that publish counts
again. So first let the Homes whose links ended or changed clear, then stop
`api`, then check the count; if it is not 0, start the Home-capable `api` again
until it is, and repeat.

The count must be 0. If it is not, those Homes keep the last published run data
after the rollback, because the table was their only record: an older uzi never
replaces a Home, so one whose link ends under it stays on screen. A newer uzi
replaces such a Home only when it next publishes to that Slack member (when
they open it, or with the link prompt after a link change that names them), or
you remove the app and Slack drops its Home with it (see
[Replacing the Slack app](#replacing-the-slack-app)). Two things to know about
the count:

- A Home whose link is still current legitimately shows its owner's runs, so its
  row stays counted and the re-check does not lower it; it clears only a Home
  whose link ended or changed. On an install where people use Home the count is
  therefore not 0 until those links end (a link that ends empties its Home), and
  you either end them first or accept that those Homes keep their last view.
- A Home whose last publish had an unknown outcome stays counted for up to 24
  hours after that publish, even once cleared, because Slack may still apply the
  late request. The re-check keeps clearing it meanwhile. The count also includes
  rows of an installation uzi no longer holds, which nothing clears (see
  [Replacing the Slack app](#replacing-the-slack-app)).

Rolling back past the migration that adds the [daily digest](#daily-digest)
discards every notice still waiting for a digest. A notice that waits under
**Digest only** is already marked handled in uzi, so no older release sends it
again, and the migration's `Down` deletes the waiting copy. To keep them, drain
the queue first:

1. Stop new Digest-only waits while keeping the digest on: move every owner's
   automation choice off Digest only (in SQL,
   `UPDATE slack_notify_prefs SET automation = 'ping' WHERE automation = 'digest_only';`),
   and leave their digest time set.
2. Let the pending digests go out at their next digest times, so the waiting
   notices are sent and settled.
3. Stop every `api` replica, then check that nothing is still waiting. An
   overflow row counts only while it holds folded items and is inside the
   7-day digest retention; older or empty overflow rows never reach a digest:

   ```sql
   SELECT count(*) FROM slack_deferred_items
   WHERE route = 'digest' AND consumed_at IS NULL
     AND (class <> 'overflow' OR (folded > 0 AND created_at >= now() - interval '7 days'));
   ```

4. Run the `Down` only when the count is 0.

If you cannot drain the queue, the `Down` discards those pending Slack
deliveries; the notifications stay in uzi itself. Do not re-send a digest whose
send outcome is unknown (a claim left `ambiguous`): Slack may already have
posted it.

## Good to know

- **Privacy**: the `users:read.email` scope lets uzi resolve workspace
  members' emails to match them to uzi accounts. Turning Slack on also means
  run status metadata (status, repository paths, issue numbers and titles, MR
  links, failure reasons) leaves the box for Slack's cloud — nothing
  sensitive, but it's no longer loopback-only once enabled. The [live run
  card](#using-it) adds run state from the run's own page; these go only to
  your own 1:1 DM and get the same credential-pattern scrub as every other
  message (a secret quoted verbatim into a Now note or tool detail is not
  caught). On an active card the compact default (see [Run card
  details](#run-card-details)) leaves out the Now note; the last activity (its
  time, agent, tool and detail); and, from the details line, the start time,
  budget, harness and model, tokens and cost. Turning on **Show run details**
  sends them. Both modes send, among other things: status, progress,
  milestone and phase; the plan; the health flag, and the deadline when shown;
  the PR link; the footer's Updated time (which can follow activity, Now note
  and usage times); body lines with their timestamps, and the harness where a
  line names it (for example limit waits); the card's hold lines and queue
  reason; the Extend button's value (start time, budget and extension data, or the
  park's timestamp and extension data in wall-park mode) when Extend is offered; the finished card's usage line (tokens and cost);
  and App Home (per-run times, held lines, failure reasons, PR links, its
  Updated time, and the seven-day tokens and cost line). The setting does not
  make times opt-in. When a repo roster
  is detected in `.claude/agents/` or `.codex/agents/`, its folder and agent
  **names** (short kebab-case identifiers, at most 16, ≤64 chars each) also
  appear in the gate DM so you can choose that roster. Directory existence
  alone sends no roster; agent **descriptions** and full roster JSON are never
  sent. See [folder selection](./repo-agents.md#which-folder-is-read).
- **App Home content leaves the box too, on the same terms as the live run
  card.** Home publishes status, repository paths, issue numbers and titles,
  progress, MR links, failure reasons and your 7-day token and cost totals to
  your own Home tab, which Slack shows only to you and keeps in its cloud like
  the DMs. Titles, repository paths and failure reasons get the same
  credential-pattern scrub, so a secret without a known prefix is not caught.
  A thread link is a permalink Slack returns for a message uzi already posted in
  your DM. Slack keeps the last view uzi published until uzi replaces it. See
  [App Home](#app-home).
- **Question content also leaves the box, on the same terms as the plan.**
  When an agent asks you something, the question text (and any suggested
  answers) is posted into your run thread, with the same credential-pattern
  scrub and the same limit: a secret quoted verbatim into a question is not
  caught by any layer. Two things are specific to questions. The text is
  written by the agent from repository and issue content, so a hostile file in
  a repo can influence what you are asked — uzi instructs agents never to ask
  for a credential, token or password, and **you should treat any such request
  as a red flag and refuse it**, from Slack or anywhere else. And the widening
  runs both ways: your answer is stored and replayed into the agent's context,
  so it is scrubbed of known credential patterns and length-bounded before it
  goes anywhere, whichever surface you answer from.
- **Plan content also leaves the box, deliberately.** Every gated plan (and
  each revision from a Request-changes round) is posted into the run's
  Slack thread in full — a user-approved trade so a whole approval round can
  be driven from Slack alone. This is a real widening of what leaves uzi:
  plan bodies quote source and issue content, and **only known credential
  *patterns*** (Slack/Anthropic/GitLab/uzi token shapes) are stripped before
  posting — a secret a model happens to quote into a plan verbatim (a pasted
  API key, a password) is **not** caught by any layer. Gate posts still go
  only to your own 1:1 DM, so the added exposure is Slack's cloud (retention,
  admin export, e-discovery) and your workspace's own admin boundary, not
  other members. See [ARCHITECTURE.md](../ARCHITECTURE.md#slack-integration-outbound-only)
  and `prds/done/41-plan-revision-gate.md` (Decision 10) for the full rationale.
- **Chat content leaves the box — and can quote a *run's* content into Slack.**
  Chat answers are posted into your DM thread by default wherever Slack is on,
  on the same terms as the plan above: scrubbed of known credential *patterns*
  only, so a secret a model quotes verbatim into an answer is **not** caught.
  There is a second-order widening worth naming: the chat agent's read tools can
  investigate **your other runs**, so you can ask it to quote an issue run's
  content — a plan body, a diff, tool output — into Slack. The run-status
  notifications for non-chat runs are unchanged; what's new is that run
  *content* now has a route to Slack, through chat. Chat DMs are still 1:1 (your
  own), so the added exposure is Slack's cloud and your workspace's admin
  boundary, not other members. Prefer the web Chat page if you'd rather that
  content stay off Slack.
- **Rotating a token from Settings**: uzi hot-reloads a changed token within
  one settings poll (about 5 seconds) and tears down the old socket — there's
  a brief window where the previous connection can still be live. A token for
  a different Slack app or workspace is a different installation for
  [App Home](#replacing-the-slack-app): read that before you switch.
- **DM rate limits**: the account-link override and test-DM actions are
  throttled per user (`SLACK_DM_RATE_LIMIT_MAX`/`_WINDOW`,
  [configuration.md](./configuration.md)) plus a 30-second cooldown per Slack
  target, so repeatedly hammering either can't be used to spam an arbitrary
  workspace member.
- **Home publishing is paced**: uzi reads your runs and publishes them to one
  Slack member's Home at most once every 10 seconds. The one exception is a single immediate re-run
  after Slack refuses a publish with `hash_conflict`, Slack's way of saying the
  stored Home is not the one uzi expected. The link prompt sent to a member with
  nothing to clear is spaced the same way, and clears (which replace a Home
  after a link change) are not. Publishes share one budget of 80
  `views.publish` calls a minute, and uzi honours a Slack 429's `Retry-After`.
  When the budget runs low, refreshes triggered by a change wait first, then
  opens, and clears can still go out. Fetching [thread
  links](#thread-links) has its own budget of 40 `chat.getPermalink` calls a
  minute. A busy workspace can therefore see Home a little late.
- Slack outages or a dropped socket never affect a run — notifications are
  best-effort and the web UI stays the source of truth throughout.
- Run health nudges follow the same delivery rules as every other
  notification: they need Slack enabled and your account linked, and
  turning your notify toggle off stops them immediately, mid-run included.
