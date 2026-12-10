---
title: Anthropic tokens
order: 40
audience: user
---

# Anthropic tokens

uzi runs your agents with **your own** Anthropic credentials. You can store
several, each under a name you choose, and point individual workers (and the
run judge) at a particular one. Everything that doesn't name a token spends
your **default**.

The token value itself is sealed at rest and is never shown again after you
save it — not in the UI, not in an API response, not in a log.

## Which credential to use

Either works; pick the one that matches how you pay for Claude.

| Credential | How you get it | Best for |
|---|---|---|
| **OAuth token** | `claude setup-token` (needs the Claude Code CLI and a Claude Pro/Max subscription login) | Anyone already on Claude Code; billed against your subscription. |
| **Console API key** | [platform.claude.com](https://platform.claude.com/) → **API keys** → **Create key** | Anyone on usage-based API billing without a subscription. |

Both paste into the same field; uzi doesn't check for a particular prefix,
so either kind is accepted. Storing one of each is the common reason to hold
more than one token: subscription for the work, console key for the
retrospectives.

### Whose credentials

uzi is self-hosted: it runs the official Claude Agent SDK (the Claude Code
binary) on your own infrastructure, with a credential you minted yourself.
uzi technically supports both kinds; which one your use is authorized for is
set by Anthropic's terms, not by uzi.

- **Use only your own credentials.** Never store someone else's token or
  share yours; Anthropic's terms forbid sharing account credentials.
- **Subscription (OAuth) tokens.** The
  [Agent SDK overview](https://code.claude.com/docs/en/agent-sdk/overview)
  says Anthropic does not allow third-party developers to offer claude.ai
  login or rate limits for their products, including agents built on the
  Agent SDK, unless previously approved. uzi has no such approval; the
  docs do not say whether a self-hosted tool running your own token counts,
  so decide for your own use. Subscription use falls under the
  [Consumer Terms](https://www.anthropic.com/legal/consumer-terms).
- **Console API keys** fall under Anthropic's
  [Commercial Terms](https://www.anthropic.com/legal/commercial-terms), the
  authentication the Agent SDK documentation directs third-party products to.

## 1. Mint a credential

- **OAuth token**: install the [Claude Code CLI](https://code.claude.com/docs/en/overview)
  if needed, then run `claude setup-token`. It opens your browser to sign
  in and prints a long-lived token to your terminal: copy it, then clear
  your terminal scrollback/history if it persists.
- **Console API key**: sign in at [platform.claude.com](https://platform.claude.com/),
  open **API keys**, **Create key**, and copy it; the console shows it
  only once.

## 2. Store it in uzi

Open **Settings → Anthropic tokens**, paste it, and click **Save token**.
Your first token needs no name — it is stored as `default` and becomes your
default automatically.

![Settings, Anthropic tokens, showing the paste field and the stored token](img/anthropic-token-settings.png)

To store another, paste it in **Add another token**, give it a **Name**, and
click **Add token**. Names are yours to pick (`subscription`, `console-key`,
`team-billing`), up to 64 characters, and must be unique within your account
— they are compared case-insensitively, so `Console` and `console` are the
same name. A name is not a secret: it appears in the UI, in the CLI, and in
admin views. The value never does.

## The default token

Exactly one of your tokens is the default, marked with a **default** badge.
It is what runs whenever nothing more specific applies:

- every worker you have not bound to a particular token;
- every **chat** run, on any worker, bound or not (see below);
- the run judge, unless you point it somewhere else.

While you hold any enabled token, you have exactly one default — uzi will
not let you end up with none. To move the default, click **Make default** on
another token; the badge moves in one step, with no window in which you have
none. The default is always an enabled token; the one way to be left without
a default is to [disable](#disabling-a-token) every token you hold.

## Pointing a worker at a token

**Settings → Workers** lists each worker with the token it spends. With more
than one token stored, each row gets a picker: choose a name to bind it, or
**default token** to clear the binding.

The change takes effect on that worker's **next claim** — no restart, no
re-issued join token. The credential has never lived on the worker; it rides
each individual claim response, so re-pointing a worker is a server-side
change the worker learns about the next time it picks up work.

From the CLI:

```sh
uzi token list                                 # the names you can pass below
uzi worker set-token <worker-id> console-key   # bind
uzi worker set-token <worker-id> --default     # clear the binding
```

> **A bound worker's *chat* runs still spend your default token.** The
> binding covers the run lane — issue runs, autopilot runs, and CI-fix runs.
> In-app [chat](./chat.md) resolves your default on every claim, whichever
> worker serves it. So "worker `alpha` spends `console-key`" is a true
> statement about `alpha`'s *runs*, and chatting with an agent on `alpha`
> will still move the meter on your default token. If you are reconciling a
> meter against what you thought you spent, this is usually the reason.

## Letting uzi pick the token (auto-selection)

A worker can choose its token per claim instead of being pinned to one. Set
its picker to **Auto-select from the pool** (or `uzi worker set-token
<worker-id> --auto`) and each claim spends whichever of your **pooled**
tokens resets its weekly allowance soonest (see [How it
chooses](#how-it-chooses)).

Your **first (or only) token starts in the pool automatically** — a
single-token account gets auto-selection for free, nothing to opt in. That's
safe by construction: with one token, the pool and your default are the same
credential, so pooling it opens no new spend surface.

**Every token after that starts opt-in**, and stays out until you say
otherwise. On **Settings → Anthropic tokens**, tick **Auto-select from this
token** on each one you are happy for uzi to spend; `uzi token pool <name>
--on|--off` does the same. That's deliberate — a second token that helped
itself into the pool would spend a credential you reserved for something
else, which is the whole reason it starts out.

> **New workers default to auto-select when a pool exists.** Pin a worker to a token
> (above) and it stays **pinned**. Otherwise, a newly created worker — a
> [worker uzi
> auto-provisions for an unmet
> capability](./scheduling.md#auto-provisioning-a-worker-for-an-unmet-capability),
> a hosted worker you provision yourself, or one you join with a plain join
> token — comes up set to **Auto-select from the pool** as long as you have
> at least one pooled token, so you don't have to pick a credential for each
> new worker. If your pool is empty at worker
> creation, the worker starts in **Default** mode instead. This is a
> creation-time choice, not a fallback for an **Auto-select** worker: an
> existing auto-select worker whose pool becomes empty holds its run and
> does not spend an unpooled default token.
> This is the default for **newly created** workers only: it does not
> retroactively re-point a worker you already set up, so an existing worker
> keeps whatever mode it already has until you change it yourself.

**Opting a token in does not guarantee it gets picked.** Beside the toggle,
each pooled token shows whether auto-selection could pick it *right now*:

| chip | what it means |
|---|---|
| **in pool** | it can be picked |
| **rejected** | the current value was rejected; auto-selection excludes it, including from the last-resort pooled-token floor |
| **never polled** | uzi has never read a usage figure for it, so normal ranking cannot rank it and passes it over — though, if it is pooled and nothing pooled has a usable reading, the last-resort floor can still spend it |
| **no usage data** | it was polled, but the reading carried no percentage |
| **stale reading** | the last reading is too old to steer a choice |
| **low headroom** | it is nearly exhausted, so it is picked only if every pooled token is |

These chips explain normal ranking. A pooled token without a usable usage
reading can still be selected by the last-resort pooled-token fallback
described below; a rejected token cannot. Check them after opting a token in.

Creation-time mode and claim-time fallback verified against worker creation
and `autoChoice` on 2026-09-08.

This pool is for Anthropic tokens only. Codex subscription logins have their
own opt-in pool and per-user mode, see [Letting uzi pick the
account](codex-credentials.md#letting-uzi-pick-the-account).

### How it chooses

Headroom is whichever window is fuller: `min(100 − 5-hour %, 100 − 7-day %)`.
A token whose plan has no 5-hour window is measured on its 7-day headroom alone.

By default (`UZI_AUTOSELECT_ORDER=reset_first`) uzi spends the allowance that
expires soonest. Among the tokens that are measurable, not held back and have at
least the minimum headroom (`UZI_AUTOSELECT_MIN_HEADROOM`), the one whose
**7-day window resets soonest** wins. Allowance left on a token when its week
rolls over is lost, so it is spent first. Ties on the reset are broken by
headroom (with the in-flight nudge below), then deterministically, so the same
inputs always give the same answer. A token with no known upcoming 7-day reset
sorts after every token that has one. The 5-hour window still counts toward
headroom and the floor, and its reset still decides when a limit-paused run
resumes; it just no longer decides which token goes first.

If every measured token is below the minimum headroom, uzi falls back to the
previous ranking: the emptiest token wins, and tokens within a few points
(`UZI_AUTOSELECT_HEADROOM_TIE_PCT`) of each other go to whichever replenishes
soonest, the reset of the window that is actually holding it back. This
fallback applies under either order.

**Cost:** reset-first deliberately concentrates work on the soonest-expiring
token until it falls under the floor, instead of spreading it. Each run
already in flight on a token counts slightly against it
(`UZI_AUTOSELECT_INFLIGHT_PENALTY`), but under reset-first, for picks above
the floor, that only breaks exact reset ties. A burst of claims inside one polling interval, such as a
sweep firing several issues, therefore lands on one token that may sit just
above the floor, which can mean more mid-run usage-limit pauses and resumes. If
you prefer to spread work, set `UZI_AUTOSELECT_ORDER=headroom_first`: the
emptiest token wins, near-ties go to the soonest reset, and the in-flight
nudge spreads simultaneous claims. See
[Configuration](configuration.md#auto-selecting-an-anthropic-token-prd-111).
The decision is recorded in [ADR-3844](../adr/3844-reset-first-pool-order.md).

A credential that just paused a run on a usage limit is excluded from that
run's next claim, so an `auto` worker doesn't immediately pick the token that
just refused it back up. Its meter also reads 100% for the window it hit as
soon as the pause happens, so every other run's claim ranks it as exhausted
too — see [Paused on a usage limit](run-limit-wait.md).

### When a parked run did not switch

A run parked on the 7-day window says why it stayed on its token: pinned, not auto, a usable token outside the pool, an exhausted pool, or no alternative at all. If the reason is that another token has headroom but is not pooled, `uzi token pool --on --kind anthropic -- <label>` adds it to the pool; a pinned run is switched with `uzi run set-token <run-id> -- <label>`. See [Why the run did not move to another token](run-limit-wait.md#why-the-run-did-not-move-to-another-token).

### "Auto" means "only my pool"

**An `auto` worker never spends a token you have not opted into the pool** —
not even your default, if you kept it out. If it can pick, it does. If it
can't pick but the pool has a non-rejected value with no usable reading,
it spends the **best non-rejected pooled token anyway**, stale reading and all,
rather than reach outside the pool. At that last resort it passes over a token
whose last reading showed a usage window at 100% with its reset still ahead,
unless every pooled token looks like that. A rejected value is excluded even at this
last-resort floor. If the pool is empty or every pooled value is rejected,
the run **holds**, waiting for a spendable pooled token (or for you to resume
it yourself).

So a token you deliberately kept **out** of the pool is safe from ordinary
auto runs, full stop — that's the whole point of the toggle. The one thing
auto-selection does not do is fail a run outright: a thin pool can still run
on a stale, non-rejected value, while a pool with nothing spendable waits.

The run view says which of these happened — see below.

### Waiting for a token

When an `auto` worker's pool has nothing spendable (empty or only rejected
values), the run doesn't fail and doesn't reach for the default — it **holds**, showing "Waiting for
a pooled token" on the run view and `pool_wait` as its status everywhere
else. It resumes on its own once a spendable token is pooled (for example, after
you opt one in or replace a rejected value), or you can skip the wait with `uzi run resume-now <run-id>` or the run view's
**Resume now** button. This is a different wait than
[a usage-limit pause](run-limit-wait.md): a `pool_wait` hold means there was
no spendable pooled value, not that a pooled token hit its rate limit.
It is also different from [a transient-recovery
park](run-recovery-wait.md): `pool_wait` means there was nothing spendable in the pool, not that a resumed turn hit a transient interruption.

### Reading it back

Every run names the credential it spent **and why**, as a chip in the run
view and an `ANTHROPIC_TOKEN` row in `uzi run get`:

| what you see | what happened |
|---|---|
| `console-key — auto, 62% headroom` | auto-selection picked it; it had 62 points of headroom |
| `console-key — auto (best of pool), 8% headroom` | every pooled token was nearly exhausted, so it spent the least-consumed one |
| `console-key — pinned` | the worker is bound to this token |
| `console-key — default` | nothing named a token, so your default paid |
| `review-key — judge binding` | your judge setting chose it, not a worker's |
| `console-key — auto (pooled token, no fresh readings)` | no pooled token had a usable reading to rank, so auto floored onto this pooled token as a last resort — still one of yours, never your default |
| `console-key — auto (fell to another pooled token; the chosen one would not open)` | auto's first pick would not decrypt, so it floored onto this other pooled token instead — never your default (the run-view chip shortens this to `auto (fell to another pooled token)`) |
| `meta — default (auto: pool was empty — legacy)` | historical only, from a run claimed before this floor/hold behavior shipped, when an empty pool really did spend the default (`meta` here is that default). A new run never shows this: an empty pool [holds instead](#waiting-for-a-token) |

The two floor reasons are shown in amber and linked to this page, because
the worker is set to auto and its pool needed to fall back to a weaker
signal to keep the run going — worth knowing about, even though nothing
outside your pool was spent. Pool in a fresher token, or look at why the
readings are missing or unusable, to get back to an ordinary pick.

A run whose token you later delete still names it, with **(deleted)** — the
name is a snapshot taken when the run was claimed, so history stays readable.

Once you hold **more than one credential across Claude and Codex**, the **Runs**
list shows a compact badge for each run's account label (see `default` below).
Claude badges also show a small dot when the selection state is worth a look
(info or amber), with the mode and reason on hover; Codex badges are neutral.
The list refreshes credential counts with its normal visible-tab poll, so adding
or removing a credential updates the badges without reloading. A failed refresh
keeps the last-good counts. With just one credential in total, personal lists
hide the badge.

The personal web list and TUI board display `claude` or `codex` in place of the
exact label `default` when you hold exactly one credential for that run's harness
and the recorded credential has not been deleted. Other labels, deleted snapshots,
admin views and run details keep the recorded label. Disabled credentials count;
Codex subscription logins and OpenAI API keys count together.

The TUI board keeps the account before its cost, with shared cell widths fitted
to the rows currently on screen (up to 10 columns for accounts and 6 for costs).
The title column can move when that set changes. Visibility still reserves the
maximum widths to preserve title room: on the personal board with the account
column enabled, cost appears at 95 columns and milestones at 111.

## Pointing the judge at a token

**Settings → Run judge** has a **Token the judge spends** picker (shown once
you hold at least one token), offering your default token, a token you name
for the judge lane specifically, or **Auto-select from the pool** — the
default. It covers the [run judge](./judge.md) and uzi's own self-improvement
runs — retrospective work, which you may well want billed separately from the
runs being reviewed. Leave it on **your default token** to keep everything on
one account.

## Choosing the token for one run

A worker's or the judge's binding is the default a run picks up, but you can
also choose the token for **one run**, or one scheduled job, without touching
either binding. The choice lives on the run itself, so a worker bound to
`console-key` can still spend `subscription` on one run you ask for.

Four modes:

| Mode | Meaning |
|---|---|
| **Inherit** (default) | No override — the run follows whatever the worker is bound to, exactly as today. The picker's option reads **Default · worker's token (worker binding)** wherever it renders (the start dialog, the plan gate, a run's token switch and the schedule modal). |
| **Pin** to a named token | Spend that token, whatever the worker is bound to. |
| **Auto** | Auto-select from your pool for this run, even on a worker that is itself pinned or set to default. |
| **Default** | Spend your default token, even on a worker that is pinned or set to auto. |

`default` is not the same as `inherit` on a worker that isn't itself on
default — `inherit` follows whatever the worker is currently bound to (auto,
pinned, or default), while `default` always means your default token
regardless of the worker.

### Where you can pick it

- **Starting a run**: the token picker in the Run options dialog (**Options**
  beside **Start run**), or `uzi run create --token <label>|auto|default|inherit`.
- **A schedule**: the same picker in the schedule modal, or
  `uzi schedule create/edit --token <label>|auto|default|inherit`; every run
  the schedule fires inherits its choice.
- **At the plan gate**: a token picker next to the agent-source picker,
  defaulting to inherit and shown explicitly rather than left blank; the
  implementation phase runs on whatever you leave it at when you approve.
  `uzi run approve --token <label>|auto|default|inherit` switches and
  approves in one step.
- **On a run already underway**: the run page's **Switch token** action, or
  `uzi run set-token <run-id> <label>|--auto|--default|--inherit`. A queued
  run picks the choice up at its next claim; a run parked on
  [a usage limit, a pooled-token wait, or a transient recovery
  park](run-limit-wait.md) promotes straight back to `queued`; a running run
  or one held at the plan gate switches in one of two ways. On a worker
  that supports **in-place switching** (and an api that serves it), the run
  keeps its worker, claim and working directory: the worker proves its own
  processes stopped, gets the new token from one fenced step, and restarts
  the agent on it, resuming the same session. The agent CLI looks for that
  session's saved transcript in the run's own home directory, whatever the
  account. When it confirms the transcript is missing (for example the switch
  landed before the session was saved), the run restarts once in a fresh
  session in the same directory and the feed notes the break
  (`resume_lineage_break`, reason `credential_switch_resume_refused`), but only
  when the prompt can be rebuilt without the lost session: the session started
  in this execution of the run (not inherited from an earlier claim), the run's
  earlier owner follow-up history was read successfully and is empty, no other
  follow-up, answer or guidance was delivered earlier in this run's current
  execution (a follow-up, an answer to the agent's question other than a park answer, steering, a
  completion rework not answered by the owner, or revision feedback may ride the refused turn again; a
  planning clarification answer or plan-missing guidance given in this
  execution always prevents the restart), and no
  note about interrupted work from a previous attempt (the
  interrupted-snapshot or interrupted-calls note) reached an earlier turn of
  this execution or is missing from the refused turn. With a separate planning
  model, that fresh session must first pass the planning settings check. When
  the prompt cannot be rebuilt, no fresh session starts: the run is held if
  the refusal hit the planning settings check
  ([planning model](worker-model.md)), otherwise it fails with the original
  error. An older worker releases its claim at
  the next opportunity instead, losing at most the step in flight (the run
  page says so before you confirm); the next claim then carries the token. Switching to a token that looks tight can warn instead of refuse
  — see [Claude rate limits](rate-limits.md).

  A run parked on an owner hold (for example worker memory pressure, worker
  requeue exhausted, or a retained recovery cause) does not promote: `set-token` is
  refused with a 409 naming the hold, and nothing is written. Resume (which may
  re-hold the run) or Cancel are the ways out.

  A run that still carries [retained recovery work](run-recovery.md) takes a
  stricter route. Before it reports the switch, the worker first proves the
  run's own processes stopped, within a bounded allowance. If that is
  proven, the switch goes ahead as above. If it is not, the run is **held for
  you** instead (`paused`, `credential_switch_settling` then
  `credential_switch_unsettled`) and nothing is released until you choose
  Resume or Cancel; see [Credential-switch holds](run-recovery.md#credential-switch-holds).
  Three cases still stop the flight without
  reporting a terminal state and the run stays non-terminal: an API without
  the `credential_switch_hold` protocol feature (mixed-version rollout), a
  hold report the API refuses or that stays unconfirmed after one retry and
  an ownership read (this is the v1, op-less path; an in-place, op-carrying
  held or uncertain report instead retries transient failures, meaning
  transport errors, 5xx, 408 and 429, on a capped exponential backoff, with an
  ownership read from the fifth attempt, until it is confirmed, refused, the
  claim goes stale or the run is stopped, and any other failure ends it
  unconfirmed with work and custody kept), and a retained flight whose
  ownership read shows the run
  at an `awaiting_*` gate. An unconfirmed report may already have applied; the
  worker still acknowledges it after its own operations join, as described in
  [Credential-switch holds](run-recovery.md#credential-switch-holds).
  In each case, the next claim's predecessor proof still
  fails closed. In a narrow race a refused `set-token` can still save the
  token you chose.

  **When an in-place switch cannot be confirmed.** The worker proved its
  processes stopped, but it cannot tell whether the new token took effect (the
  reply was lost, or the token can no longer be handed out). It does not guess
  and does not go back to the old token: the run **pauses for you** with no
  hold reason and a `credential_switch_uncertain` message in its feed (the
  worker posts it, so you see it in the run feed). Choose
  **Resume** (`uzi run resume <run-id>`); Resume re-reads the token from the
  run's current choice, so whatever `set-token` last set is the token that
  runs. See [Paused after an uncertain token switch](run-pause.md#paused-after-an-uncertain-token-switch).
  Per-epoch usage in the run view is computed from the usage the run
  reported while each token was active; usage reported on a side channel
  that carries no epoch is not attributed to a token.

  **Cross-check human gate: what is and is not covered.** If the run is held
  at a [Plan cross-check](cross-check.md) human gate (a gated check, or a
  required check that was forced to a human gate) and the worker is reclaimed
  before you approve, a Claude run can now get the same gate back unchanged.
  This needs the same worker to reclaim it with its retained work still on
  disk, the claim's recovery hold to be verified, and a worker and api new
  enough to support it; otherwise the run takes the previous path. The
  worker re-presents the same plan at the same revision, waits until your
  approval is durably applied and the api confirms the run is `running`, and
  only then restarts, so a plain approve (no pending input) no
  longer loops waiting for an approval it cannot receive. What happens when
  something else is pending at that moment depends on the case, and none of
  them records a failure or discards your work:

  - **Pending token switch:** a switch that interrupts the handoff before the
    `running` acknowledgement stops the worker with your work kept. A later
    claim can handle the switch, and you may need to approve again. Once the
    acknowledgement lifts custody, a pending switch can be served in place at
    executor entry without another claim or approval.
  - **Pending plan revision:** not served yet. The worker stops with your work
    kept, but the api still treats the gate as retainable, so each later
    reclaim on the same worker stops again before re-presenting the gate (the
    run stays claimed), and an approve cannot get past the pending revision.
    The repeated stops are expected to end in a `recovery_wait` park for you,
    but that bound is not yet proven by a test. Cancel the run, or wait for the
    remaining work in [#4158](https://github.com/vtmocanu/uzi/issues/4158); see
    [Recovering from a transient interruption](run-recovery-wait.md) for the
    park and [Recovering unpublished work](run-recovery.md) for kept work.
  - **Uncertain approval or shutdown:** the worker stops with your work kept;
    the next claim picks the gate up, and you may need to approve again.
  - **Pause:** the run is not paused. A pending pause (one carried over from
    when the run was running, or a system wall pause) stops the worker with
    your work kept. A later claim may present the gate again, and the pause
    then takes effect after you approve; that later-claim behaviour is not
    yet covered by a test.

  Rejecting the plan, a definitive refusal of the approval, or a
  trusted-execution refusal fails the run visibly. Letting the approval time
  out does not fail it here: the worker stops with your work kept, and the
  next reclaim presents the gate again.

  Not covered, and tracked in [#4158](https://github.com/vtmocanu/uzi/issues/4158)
  (which stays open): serving a token switch or a revision before the handoff
  confirms `running`
  (a switch made at the gate by `uzi run approve --token`, the plan-gate picker
  or `set-token` still ends the worker's attempt with your work kept, rather
  than being applied at that moment), gates that carry semantic planning,
  have no saved session or a checkpoint witness, workers or api versions
  without the matching capabilities, restore-route claims, worker-memory
  receipt continuations, fresh resumes, eval trials, flights without an
  in-place credential route, and a reclaim on a different worker (no retained
  journal there). Those keep the previous behaviour, where the api refuses the
  restarted flight's `running` report unless an applied approval is bound to
  the gate's current revision.
  On that previous path, if you had requested changes (a revise) before the
  release and the worker and api both support plan revision recovery, the
  restarted flight re-presents the unchanged gate and, once the api confirms
  it, revises (#4917). A guarded retained claim that cannot use the handoff
  and whose first `running` report is refused can stay `claimed` and stop
  before the executor takes the revision, even when an approval is buffered.
  The flight also stops without revising, usually with a feed notice naming
  why, for a legacy gate without a presentation id, a
  claim with frozen execution milestones, a flight enrolled in the worker
  memory guard, or a re-presentation the api refuses or that cannot be
  confirmed; the run is then requeued or parked, and after an unconfirmed
  re-presentation the plan gate may already be shown again.
  Retiring that release path is tracked in
  [#4201](https://github.com/vtmocanu/uzi/issues/4201). Cancelling
  such a run is a separate decision from what happens to work it preserved:
  if it carries retained recovery work or a credential-switch hold, settle
  that through [Recovering unpublished work](run-recovery.md) rather than
  discarding it.

### Which choice wins

Only one thing ever outranks a per-run choice: the [run judge](./judge.md)
and uzi's own self-improvement runs always follow the **judge's** binding (see
[above](#pointing-the-judge-at-a-token)) — a run override never reaches them.
For every other run, the ladder is:

1. A per-run override, if one is set — pinned, auto, or default.
2. Otherwise, the worker's own binding.

So setting a per-run token never changes what the worker itself is bound to,
and clearing it (`--inherit`) hands the run straight back to that binding.

`uzi run get` shows the current choice in a **TOKEN** row (next to the
**ANTHROPIC_TOKEN** row for what the run actually spent), any switch that's
in flight, and — once a run has spent more than one credential — a
**TOKEN_HISTORY** of the switches that were actually applied; `--json`
carries the same as `credential_override`, `credential_switch` and
`credential_epochs`.

## Rotating a value

Rotation is **not** destructive and no longer replaces "the" token: it
replaces *one* token's value, in place, leaving its name, its default flag,
and every worker bound to it exactly as they were.

Under **Replace a token's value**, pick the token, paste the new value, and
click **Replace value**. The new value is used from the next run; nothing
else changes. Renaming is likewise safe — bindings follow the token, not its
name, so a rename never silently re-points a worker.

## Disabling a token

A token you have stopped using does not have to be deleted. Click
**Disable** on its card (beside **Rename**, **Make default** and **Delete**)
to put it aside, and **Enable** to bring it back. Disabling is a pause, not
a deletion: the stored value, the name, the pool opt-in and your sidebar
choice are all kept, and come back unchanged when you enable it again. It
does not revoke the token at Anthropic.

While a token is disabled:

- nothing new spends it: no new run, no chat, no judge or self-improvement
  run, and no scheduled fire;
- uzi stops checking its usage in the background, and it disappears from
  the sidebar meters, from `uzi rate-limits`, and from the admin **Rate
  limits** page;
- it is left out of the token pickers (starting a run, switching a run's
  token, the plan gate, the schedule dialog) and of the auto-selection
  pool, and the pickers say how many disabled tokens they are not listing;
- you cannot point anything new at it: binding a worker, pinning a run or a
  schedule, choosing it for the judge, adding it to the pool or making it
  the default are refused with a message that sends you to **Settings**.

What it has already done stays on record: past runs keep its name and their
usage and cost, as before.

**A run already using it finishes first.** Disabling stops future use; a
run that is already working with the token keeps it until that run is done
with it.

### The disable dialog

**Disable** opens a dialog that explains the above and lists what relies on
the token right now: workers bound to it (they will wait), schedules pinned
to it (their fires will be skipped), runs in flight (they finish first),
and whether the judge uses it.

If the token is your **default**, the dialog asks you to pick which of your
other enabled tokens becomes the default, and applies both changes
together. uzi never picks a replacement for you. If it is your **last**
enabled token, there is nothing to pick: the dialog tells you that you will
be left with no default token. Runs that rely on the default then fail, as
they would with no token at all, while chat, the judge and self-improvement
wait until you enable a token (a new run that doesn't name a harness may
start on Codex instead if you have a usable Codex credential).

### Where it goes

A disabled token moves into a **Disabled** section at the bottom of the
Anthropic tokens card, collapsed by default (your browser remembers whether
you expanded it). Each row shows the name, **Disabled since** and the date,
and **Enable** and **Delete** buttons. The pool and sidebar checkboxes are
hidden while it is disabled, not cleared.

When every token is disabled, a notice at the top of the card says you
have no default token, even with the Disabled section collapsed, and each
disabled row's button reads **Enable and make default**.

### Work that needs a disabled token waits

uzi never quietly spends a different token in its place, because that
changes which account pays. Work that needs this token specifically waits
instead:

- a run on a worker bound to it, or a run pinned to it;
- the judge or a self-improvement run when the judge is set to it, or when
  it uses your default and every token is disabled;
- a chat, when every token is disabled and you have no default.

A waiting run shows **waiting: credential disabled** on the run page, with
an **Enable** button for the token, plus **Run with another token** when
the page offers a per-run token switch (it does not for chats, judge and
self-improvement runs, task reviews or Codex runs; for those, enable the
token or change the default or the binding in Settings). The run resumes on its own
as soon as you enable the token, and the time it spends waiting does not
count against its time limit. In the CLI the run's status is `paused`, and
`uzi run get` prints a `HOLD` row reading `credential disabled` with the
same next step.

An auto worker is different: disabled tokens simply leave its pool. If the
pool ends up empty, its runs [wait for a pooled token](#waiting-for-a-token)
as usual.

### Schedules

A schedule pinned to a disabled token starts nothing when it comes due. Its
last fire records the skip **pinned credential is disabled**
(`credential_disabled`). A recurring schedule keeps its cadence and fires
normally again once you enable the token or change the schedule's token. A
one-time schedule is not used up: it stays due and fires once the token is
enabled or the schedule points at another one. A schedule that just uses
your default follows whichever token is the default at the time.

### Enabling it again

**Enable** brings the token back exactly as it was, except that it returns
as an ordinary token rather than the default (unless you had no default
left, in which case the button is **Enable and make default**). Its usage
meter reads "checking usage…" until a fresh reading arrives; a reading from
before you disabled it is never shown as current.

Disabling and enabling are web-only. The CLI shows the state: `uzi token
list` has a `STATE` column (`enabled`, or `disabled since` and the date),
and its `--json` output carries `enabled` and `disabled_at`.

## Deleting a token

Click **Delete** on the token's row. Two rules:

- **Deleting a token unbinds; it never deletes a worker.** Any worker (or the
  judge setting) bound to it falls back to your default token from its next
  claim. The confirmation dialog says so, because a silent fallback is
  acceptable behavior but not acceptable surprise.
- **You cannot delete your default while another enabled token exists.**
  Make another token the default first — the **Delete** button is disabled
  with a hint explaining why. Deleting your *last* token is allowed, and returns you
  to the disconnected state: no token, no runs.

## Vault choice

In **Settings → Protect my credentials with my password (vault)**, choose
whether personal credentials use password protection. The same choice covers
[OpenAI keys and Codex logins](./codex-credentials.md).

- **On (protected)** uses a per-user key wrapped with your login password.
  It makes theft of the database together with the server key insufficient
  to open those credentials, subject to password strength and retained
  master-sealed copies. A compromised running server can still read them
  while unlocked. Password login unlocks the vault; its key stays in server
  memory until **Lock vault** or a server restart. After a restart, an
  eligible foreground browser request can re-unlock with a live browser
  grant; otherwise unlock with your password or vault passphrase. Losing
  both that secret and remaining usable key material makes protected
  contents unrecoverable; the only way back is an
  [admin reset link](#forgotten-password-admin-reset-link), which deletes them.
- **Off (unprotected)** still encrypts credentials at rest, using the server
  key like forge bot tokens. Theft of both the database and server key exposes
  them. There is no vault wrapper, unlock step or lock notice; runs and usage
  polling continue after restarts without unlocking.

To turn On, verify your login password. If you use SSO without a password,
create and confirm a dedicated vault passphrase of **12–1024 UTF-8 bytes**;
this is create-only, with no passphrase change or recovery flow (an
administrator's [reset link](#forgotten-password-admin-reset-link) deletes the
vault so you can create a new passphrase). Linking SSO
to a password account retains its mode and password-based vault semantics.
To turn Off, first unlock your protected vault; your administrator must allow
optional protection. Login, seed startup and ordinary unlock do not turn
protection On for an Off account.

### Re-unlock after a restart

**Re-unlock automatically in this browser** in Settings is on by default.
Despite the label, this is **account-wide permission**: turning it off revokes
every browser's grants. Turning it on alone creates no grant; verify your
password/passphrase through interactive unlock, password login or enrollment.
An SSO callback does not mint a grant.

On HTTPS, the browser receives a Secure, HttpOnly, SameSite=Strict, host-only
cookie scoped to /api. With a valid session and its CSRF header, an eligible
foreground request can restore your vault after restart. Hidden-tab polling,
passive requests and WebSocket connections do not restore it. On HTTP there
is no secret browser cookie; unlock manually after restart.

Runs of a user who keeps the vault still wait after a restart until that user opens or focuses a uzi tab.

The CLI does not get a keyslot here.
This does not provide unattended continuity. You can still use
[`uzi vault unlock`](./cli.md#vault-check-status-and-unlock) manually.

The administrator's browser grant lifetime defaults to **7 days**, adjustable
from **1 to 30 days**. A grant expires at the earlier of that lifetime and the
session expiry at mint time; session refresh does not extend it. Lowering the
setting affects new grants. Expiry does not lock an already unlocked vault.
Up to **32 browser grants** are retained per account; newer grants can displace
the oldest. Browser identity survives session refresh; fresh login gets a new
identity.

**Lock vault** revokes browser grants and locks the vault. Global logout
revokes sessions and grants but leaves an already cached vault key available
to runs. Turning off automatic re-unlock revokes grants without locking an
already unlocked vault. Password changes, turning protection Off, vault
recreation and account deactivation also revoke grants. A usable browser grant
or cached key can preserve access after a forgotten password, but that is not
a recovery feature. See the
[threat model](./vault-threat-model.md#browser-re-unlock) for cookie-theft risks.

### Forgotten password: admin reset link

If you forget your password, an administrator can issue you a one-time reset
link (Admin → Users → **Reset link**; valid for 1 hour). Opening it and choosing
a new password:

- **Deletes** all your Anthropic, OpenAI and Codex credentials, your Codex
  logins and the vault. They cannot be recovered; add them again afterwards.
- Ends all your browser sessions. It does not log you in. CLI tokens and OAuth
  grants are kept.
- Leaves you **protected** with no vault; your next password login creates a
  fresh one, even if you had turned protection Off.
- Does not stop runs that are already executing; they keep the credential their
  worker was issued until they end. Queued runs are not claimed until your new
  vault exists and is unlocked. After that, a Claude or chat run created before
  the reset that can no longer get a model credential does not fail: it pauses
  and shows "waiting: credentials were reset" (`credentials_reset`). It resumes
  on its own once you add a credential, and pauses again if that credential
  disappears before the run is claimed. Resuming it by hand is refused until you
  add one. Judge, job and cross-check runs are unchanged, and runs created after
  the reset fail if there is no credential. A Codex run created before the reset
  fails, because its Codex login was fixed when the run was created and the
  reset deleted it (see [Codex credentials](codex-credentials.md)). Claude runs
  that resolve to an auto-bound worker wait in the credential pool
  (`pool_wait`) until a credential exists.

**If you sign in only through SSO** (your account has no password), the link is
a vault-only reset and asks for no password. Opening it ends your browser
sessions, refuses your approved CLI login requests and deletes the same
credentials, Codex logins and vault as above. It leaves you protected with no
vault and does not log you in. Sign in through SSO; uzi's banner then asks you
to set a new vault passphrase (12–1024 UTF-8 bytes), after which you add your
credentials again. An account linked to both SSO and a password gets the normal
password link instead.

A vault-only link does not prove who holds it: whoever has it can delete your
credentials, Codex logins and vault and end your sessions, but it grants no
access to the account.

For a `password` link on an SSO-only instance (password login disabled) the web
app offers no way to create the fresh vault: it is created at your first
password sign-in once an administrator turns password sign-in on, or through
`POST /api/vault/enable` with the new password from your SSO session. Until
then you can sign in through SSO but cannot store model credentials.

The seed admin cannot be reset with a link, and an admin cannot issue one for
their own account. An admin can take over any other active account that has a
password, other admins included, by issuing a password link and redeeming it
with a password they choose; see the [threat model](./vault-threat-model.md#admin-issued-account-reset).
If the page reports that the reset could not be confirmed, try signing in with
the new password (password link) or through SSO (vault-only link), or ask for a
new link.

### Enrollment and conversion

New users start Off on an optional-policy instance and protected on a
required-policy instance. If your administrator later requires protection,
an existing Off account stays runnable and keeps prompting you to enroll
until you enable it. Changing policy does not convert your credentials.

Enabling or disabling converts saved personal credentials together, including
both live and recovery Codex logins. A resource-limit refusal reports measured
totals and limits and leaves your mode and credentials unchanged: remove
credentials through their existing management UI before retrying. Removing a
saved Codex alias need not remove its underlying account, so it need not free
conversion capacity. If the outcome is **uncertain**, refresh vault status
before retrying and unlock if protection is enabled; the change may have
committed. Credentials previously stored Off may remain in backups after
enabling: rotate them to address that exposure.

## Good to know

- **Encrypted, never returned.** uzi seals each token at rest and never
  echoes it back in any response or log; see
  [ARCHITECTURE.md](../ARCHITECTURE.md#secrets-per-user-credentials-at-rest)
  for the mechanism and [Vault choice](#vault-choice) for what your protection
  setting means. Admins can read [the vault threat model](./vault-threat-model.md).
- **Save does not wait for a verdict.** Saving or replacing a token requests
  a best-effort background usage poll, so a meter or rejection may appear soon
  afterwards; the save succeeds without waiting for that poll. Use **Test** on
  its card for an immediate check. Test tries Anthropic Usage first. If Usage
  returns an HTTP refusal and usage probing is enabled, it may send a small
  Messages request (about one output token); a Messages 401/403 marks the
  value rejected. With usage probing disabled, Test sends no Messages request
  and a Usage refusal is inconclusive. A rejected value is excluded from
  auto-selection, including its last-resort floor. Replace the value and test
  again; see [CLI testing](./cli.md#anthropic-tokens).
- **Meters are per token.** Each stored token gets its own 5-hour and 7-day
  reading — see [Claude rate limits](./rate-limits.md).
- **The CLI can list tokens, and can move them in and out of the pool.**
  `uzi token list` prints names, default flags, pool opt-in, live
  eligibility and whether each token is enabled; `uzi token pool <name>
  --on|--off` is the one write it has. Adding, renaming, re-defaulting,
  disabling, enabling and deleting are web-only. That is a deliberate boundary, not a gap: a CLI
  token is a bearer credential, and if it could mint or replace Anthropic
  credentials, a stolen one could swap out your account's credentials rather
  than merely read their names. See [the CLI guide](./cli.md#anthropic-tokens).
- **Master-key rotation affects server-key-sealed material.** Off tokens,
  legacy master-sealed rows and server-key-sealed Codex recovery copies become
  unreadable when that key is replaced. Protected tokens already sealed under
  a DEK remain decryptable with their password-wrapped key; replacing the
  server key alone does not invalidate them. See [Vault choice](#vault-choice).
- **Which model runs against it?** The **Models** tab, right after Account &
  tokens in Settings, picks or overrides the Claude model your runs use; see
  [Worker model](./worker-model.md).
- **Looking for the theme picker?** It's the **Appearance** tab, the last one
  in Settings; see [Appearance](./appearance.md).
