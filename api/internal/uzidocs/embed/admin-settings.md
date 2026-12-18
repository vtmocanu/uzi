---
title: Admin settings
order: 70
audience: user
---

# Admin settings

uzi keeps a small set of instance-wide settings in the database, editable by
an admin from **Admin → Instance**. Today: two forge labels, a
default theme, credential protection, and the run judge.

## Credential protection

**Admin → Instance → Credential protection** stores the database-only
`vault_policy`: **Optional** or **Required**. There is no environment override.
Missing or invalid policy is treated as Required.

- **Optional** starts new users with protection Off and allows an unlocked
  protected user to disable it.
- **Required** starts new users protected and prevents disabling protection.
  Existing Off users remain runnable and see a persistent enrollment prompt;
  saving the policy does not convert or re-seal anyone's credentials.

A database with no users when the migration runs starts Optional, before
the seed admin is created: that admin and later new users start Off.
A database with any users starts Required and retains every existing user
as protected, including users without a vault wrapper. The migration does
not rewrite ciphertext.

The card reports the number of unprotected users. See the operator
[Vault threat model](./vault-threat-model.md) for security boundaries,
conversion bounds and coordinated upgrade/rollback planning. Users' choice
help is [Vault choice](./anthropic-token.md#vault-choice).

## The two labels

| Setting | Default | Controls |
|---|---|---|
| `uzi` label | `uzi` | A run-eligibility signal: which GitLab label marks an issue as uzi's own work and makes it runnable. Assigning the issue to the uzi-bot account is the other, equivalent signal. It's the label uzi *writes* to mark an issue as its own work (Promote, a judge-filed issue, board issue creation); every board fetches its full history (any state), alongside every other open issue. See [Run eligibility](#run-eligibility). |
| Autopilot label | `autopilot` | Which GitLab label, added to a run-eligible issue (one carrying the `uzi` label **or** assigned to the uzi-bot account), triggers an unattended run for an opted-in user. See [Autopilot](./autopilot.md). |

## Run eligibility

Run-eligibility is one gate, expressed two ways: an issue carrying the
configured `uzi` label **or** assigned to the uzi-bot account is runnable,
full stop. There's no PRD link, no escape-hatch label, and no admin waiver
to reason about — a prior model tangled those together, and it's gone.
`Planned` and `bug` are unaffected **sweep selectors** (see
[Scheduling](./scheduling.md)): they decide which open issues a sweep even
considers, and a sweep only picks the ones that are also eligible —
labelled `uzi` or assigned to the bot.

Assignment grants **eligibility only** — it never starts a run by itself.
An issue merely assigned to the bot sits exactly like a `uzi`-labelled one
until a human clicks **Start run**, or until it also carries the autopilot
label or is picked up by an enabled sweep (the built-in `assigned-sweep`
default sweeps bot-assigned issues directly — see [Default
jobs](./scheduling.md#default-jobs)) — the same two deliberate opt-ins
that gate unattended execution for a label-eligible issue.

A linked `prds/*.md` file is now **optional**. uzi still detects it
automatically — no label or setting controls that — and the agent still
implements or updates it exactly as before when a run has one. The board
card and the runs view show a neutral "PRD" badge whenever an issue links
one, whether or not that run needed it to start. See
[Board](./board.md#which-issues-show-up).

### Validation

- The `uzi` and autopilot labels must be distinct — an equal pair would
  autopilot every runnable issue, conflating "uzi's to run" with "skip the
  plan gate".
- A label value may not be empty, longer than 64 characters, or contain a
  comma (GitLab's own label-list separator).

## Default appearance

The appearance new users, and anyone without a personal choice, see — four
keys, one per field: **Default appearance mode** (System / Lights on /
Lights off), **Default light theme** and **Default dark theme** (each a
dropdown filtered to that polarity's themes — a dark theme can't be picked
for the light slot or vice versa), and **Default typeface** (System / IBM
Plex). A user's own pick, once made under Settings → Appearance, always wins
over the matching key here; each field resolves independently, so a user who
only overrode their typeface still tracks the instance default for mode and
both theme slots. Saving restyles the admin's own session live; every other
un-overridden user picks up the change on their next `me` refresh (in
practice, their next login or reload — there's no push).

**The legacy `default_theme` key still feeds the dark slot** when
`default_dark_theme` is unset, so an instance that only ever set the old
single theme setting is unchanged on upgrade: its dark default keeps
applying, and the compiled mode fallback is `dark` (not `system`), so
nobody's screen changes until an admin or a user opts into `system` mode or
a light theme. See [Theming](./theming.md) for how themes and polarity work
and how to add a theme.

## Instance model defaults

**Admin → Instance → Instance model defaults** (after **Credential protection**,
before **Forge labels**; also reachable as **Model defaults** from the command
menu) sets the instance default model for the [run judge](./judge.md) and for
[run summaries](./run-summaries.md), one per harness, in one grid: rows **Judge
model** and **Summary model**, columns **Claude** and **Codex**. A run reads only
the lane of its own harness. The four keys are `judge_model`,
`codex_judge_model`, `summary_model` and `codex_summary_model`.

- Each column offers only that harness's models, with the same validation as
  the per-user pickers. The Claude lanes (`judge_model`, `summary_model`) take
  an alias or a custom model ID and refuse a Codex id; the Claude summary
  picker lists `opus`, `sonnet`, `haiku` and `fable` plus **Other (custom model
  ID)**, and an invalid ID (interior spaces, control or format characters, or
  too long) or an empty custom ID is blocked before save, with a message
  beneath the picker. An unchanged stored value does not block saving the other
  lanes. A Claude lane (judge or summary) holding a Codex id shows a **Not a
  Claude model** warning; choose **Default** to clear it. Model keys store values trimmed, and
  a whitespace-only value stores empty and reads as source `default`. The Codex judge lane
  (`codex_judge_model`) takes curated Codex ids only. The Codex summary lane
  (`codex_summary_model`) takes the Codex role models, including `gpt-6-luna`,
  with no custom ID.
- **Default · <built-in> (built-in)** resets a lane to the built-in (`opus`,
  `gpt-6.2-sol`, `haiku`, `gpt-6-luna` for the four lanes in order), which the
  lane then follows, including future changes to it. Picking a model pins it.
- A key set from the environment shows read-only as **Set from the
  environment** and is never sent on save.
- One **Save model defaults** button sends only the model keys you changed, in
  one request; the server writes them in one transaction.
- A rejected value (a 400 reading `<key>: <message>`) shows under that field.
  Other validation errors show on the card. A server error or network failure
  warns that the save may or may not have been applied and tells you to reload.
- A user's own choice under **Settings → Models** still wins over these
  defaults; the admin value applies while they haven't chosen.

The judge kill-switch, enforcement, cooldown and daily budget stay on the
[Run judge](#run-judge) card, and the Now-line kill switch stays on the
[Run summaries](#run-summaries) card; each has its own **Save** and neither
sends a model key.

## Run judge

The **Run judge** card holds the global kill-switch for the [run judge](./judge.md),
the enforcement checkbox, and the per-user spend guards below, with its own
**Save**. That Save never sends a model key: the judge models (**Claude judge
model**, `opus` by default, and **Codex judge model**, `gpt-6.2-sol` by default)
are set in the **Instance model defaults** card, see
[Instance model defaults](#instance-model-defaults). The card shows the current
choice as a read-only **Instance default: Claude … · Codex … · users may
override.** line with a link to **Model defaults**. The judge's recommendations
feed self-improvement; pin a cheaper alias like `haiku` or `sonnet` in
**Instance model defaults** to spend less. This switch only arms the feature instance-wide; each user still opts in
under their own Settings, and the judge always spends that user's own credential
for the harness it runs on (each user's [Judge runs on](./judge.md#judge-runs-on)
choice, default the reviewed run's harness), never the admin's and never charged
to the other provider.

As an admin, you can also review every user's judge recommendations at once,
in an attribution-hidden **All users** view on the Judge page, and mark them
done or file an issue from there — see
[Admins: the All users view](./judge.md#admins-the-all-users-view).

**Upgrade note:** an instance that already had the judge enabled, with no
`judge_model` pinned, starts spending `opus` the moment it upgrades to a
version carrying this default — there's no migration that preserves the old
(cheaper) value. Pin **Claude judge model** (in **Instance model defaults**) to
`haiku` or `sonnet` before upgrading if you want to keep spending where it was.

**Upgrade note (per-harness judge model):** if the instance `judge_model`
held a Codex id, Claude judges now skip it with a note and run on the built-in
`opus` instead of the SDK default; a curated Codex id is also copied into
`codex_judge_model`. **Admin → Instance → Instance model defaults** shows the
**Not a Claude model** warning on the Claude judge field while such a value is
stored; choose **Default** there to clear it.

The judge has one model setting per harness; a judge run uses the lane of its
own run's harness (user lane, then instance lane, then built-in):

| Setting | Default | Controls |
|---|---|---|
| `judge_model` | empty (built-in `opus`) | The instance Claude judge model. Claude aliases and ids only; Codex ids are rejected. |
| `codex_judge_model` | empty (built-in `gpt-6.2-sol`) | The instance Codex judge model. Must be one of the curated Codex models (the ones the Codex worker model picker offers); no custom ids. An empty or whitespace-only value resets it to the built-in. Users set their own value under **Settings → Models → Helper runs → Judge model**; a blank personal value inherits this one. |

A value not valid for the run's harness is skipped with a
`harness_model_fallback` note and resolution falls through. A Codex id
previously stored in `judge_model` is copied into `codex_judge_model` on
upgrade; the Claude key is left unchanged. The instance Codex judge
model is set in **Admin → Instance → Instance model defaults** (Judge model
row, Codex column) or through the admin settings API (`codex_judge_model`).

### Judge mode: off, optional, enforced

A second checkbox, **Enforce the judge on every run (no per-user opt-in)**
(`judge_enforce_all`, off by default — greyed out while the kill-switch
above is off), combines with the kill-switch into three effective modes:

| Setting combination | Mode | Who gets judged |
|---|---|---|
| `judge_enabled=false` | **Off** | Nobody — the kill-switch always wins, even with `judge_enforce_all=true`. |
| `judge_enabled=true`, `judge_enforce_all=false` | **Optional** | Only users who've opted in themselves. |
| `judge_enabled=true`, `judge_enforce_all=true` | **Enforced** | Every user who holds a usable credential for the harness their judge runs on (their [Judge runs on](./judge.md#judge-runs-on) choice, default the reviewed run's harness: an Anthropic token for Claude, a usable Codex credential for Codex), whether or not they've opted in; a user without it has the judge skipped for that run, with the reason shown on the run page, since there's nothing to spend. Enforcement never overrides the choice. |

Enforcing the judge never redirects *who pays*: spend always stays on each
run owner's own credential for the harness the judge runs on (the owner's
[Judge runs on](./judge.md#judge-runs-on) choice, default the run's harness) — an admin can
force that judging happens, never send the bill to a different account or to the other provider. It also overrides a per-user
force-disable set on **Admin → Users**: the per-user toggle there is shown
greyed and labelled "Inert: enforced mode judges every run regardless of
this flag" while enforcement is on, since one boolean can't tell "an admin
disabled you" from "you opted out." The only opt-out left to an enforced
user is deleting their own Anthropic token, which also stops their own
runs — see [Judge mode](./judge.md#judge-mode-off-optional-enforced) in the
judge doc.

If your users hold Anthropic **subscription** plans rather than metered
console keys, remember that an enforced `opus` judge spends their
plan/rate-limit **quota**, not dollars — a busy judge can eat into the quota
their real runs need. Pin **Claude judge model** to `haiku`/`sonnet` before
enforcing (in **Instance model defaults**), or leave enforcement off and let users opt in with their own
per-user model choice (**Settings → Models → Helper runs → Judge model**, one value per harness).

### Spend guards

Two more per-user, count-based, best-effort fields bound how often the judge
fires for any one user, in every mode (not just enforced) — a runaway
failure loop is a footgun even for an opted-in user:

| Setting | Default | Controls |
|---|---|---|
| Per-user cooldown (seconds) (`judge_cooldown_seconds`) | `60` | Skip enqueuing a judge for a user who already had one enqueued within the last N seconds. `0` disables the cooldown; otherwise `60`–`86400`. |
| Per-user daily budget (runs) (`judge_daily_budget`) | `0` (unlimited) | Skip enqueuing a judge for a user who already had `N` or more judge runs in the rolling last 24 hours. `0` disables the cap; otherwise a positive count. |

Both are blunt on purpose — a legitimate high-throughput burst can also lose
a few retrospectives — and both fail **open**: a settings-read hiccup lets
the judge through rather than silently going quiet. On trip, the judge is
skipped the same way an ineligible run is: silently, with no notification
and no queued run.

## Run summaries

The **Run summaries** card holds only the **Model-written Now line** kill
switch, with its own **Save** that sends only `now_summary_enabled`. The
instance default summary models (**Claude summary model**, `summary_model`, and
**Codex summary model**, `codex_summary_model`) are set in
[Instance model defaults](#instance-model-defaults). A run reads only the lane
of its own harness.

Each user can override either lane for their own runs from **Settings →
Models → Helper runs → Summary model**, with a Claude and a Codex picker. Their **Default** option names the model and where it
comes from (for example `Default · haiku (built-in)`); the admin value applies
while they haven't chosen. Codex intent and plan summaries run at low effort.
Both lanes spend the run owner's own credential for the run's harness: an
Anthropic token for Claude, or the bound OpenAI API key or Codex subscription
for Codex. There's no kill-switch for the intent and plan summaries; failed,
refused or slow summaries are skipped without changing the run's outcome.

**Model-written Now line** (`now_summary_enabled`, on by default) is the
instance kill switch for the [Now summary](./run-activity.md#now-summary): the
one-sentence "what the run is doing right now" line on the run progress card,
the TUI detail and `uzi run get`. It is a checkbox in the **Run summaries**
card; when the key is set from the environment the checkbox is disabled and
shows **Set from the environment**. Off stops the summary for every user,
whatever their own **Settings → Run defaults → Run summaries** choice; on lets
each user's own setting decide (also on by default). The effective setting
for a run is the admin switch AND the run owner's setting, and reaches a
running run on the worker's next input poll, so turning it off stops further
calls and removes the line from the run page. Each call spends the run
owner's own credential (Claude `haiku`, Codex `gpt-6-luna`) and counts
toward the run's usage; it is not the admin's.

## Self-improvement

Self-improvement is no longer an admin instance setting. It ships as the
`self-improve` default job on the [Schedules](./scheduling.md#default-jobs)
page: any user can enable it on a repo they own, no admin gate, and it
spends that user's own Anthropic token on a standing basis. See
[Scheduling](./scheduling.md#default-jobs).

## Agent source

Whether uzi syncs your [agent templates](./agent-templates.md) from a git
repository at runtime: the source URL + ref, the source folder (the
repo-relative subfolder role files are read from, default `.claude/agents`),
an enable toggle, a sync interval, and (for a private repo) a sealed
credential. Off by default with no URL pre-filled — a fresh install stays
offline until an admin opts in. A **Use uzi skills preset** button fills
the URL, folder, and latest-tag ref for uzi's own shared roster in one
click, but still leaves you to review and Save. A **Check for updates**
button reports whether the source has published something newer than
what's configured, and a **Bump pin** button moves the pinned ref to it
(sync and approval are still required to apply it).
See [Agent source](./agent-source.md) for the full config walkthrough, the
preset's preconditions, the stage-then-approve flow, the update badge, and
the trust model.

## GitHub Projects v2 sync

Whether uzi keeps a GitHub repo's board columns synced with a linked GitHub
Projects v2 board's Status field: the `github_project_sync_enabled` instance
kill switch, off by default. See
[GitHub Projects v2 sync](./github-project-sync.md) for what it does, the
required PAT scope, and how a repo gets linked.

## Decisions memo

| Setting | Default | Controls |
|---|---|---|
| `decisions_memo_enabled` | `false` | Experiment (#2083): lets a Claude run that publishes a PR save a private, owner-scoped decisions memo (up to 8 KiB), and lets a later [MR rework](./mr-review-watcher.md#decisions-memo-experiment) on the same PR receive it as untrusted, advisory context. Text `true` or `false`; set through `PUT /api/admin/settings`, with no Admin → Instance control. Turning it off stops new writes and injection but keeps stored memos. Codex runs are unaffected. |

## Trusted review bots

| Setting | Default | Controls |
|---|---|---|
| `mr_review_trusted_bots` | empty (no bot trusted) | Review bots (CodeRabbit, Greptile, Qodo and similar) whose MR review comments the [MR rework](./mr-review-watcher.md#trusted-review-bots) lane may read although they are not repo collaborators. A comma-separated list of `<base_url>#<forge_user_id>` entries, for example `https://github.com#136622811`: a canonical `https://host[:port]` base (an explicit `:443` is accepted and treated as absent when matching), then the bot's numeric user id, never its login. No duplicates, at most 50 entries; "no duplicates" is literal, so equivalent spellings such as `:443` versus none are both accepted. Allowlisting only lets a bot's comments be ingested; they stay untrusted data, and a bot's summary or walkthrough note never triggers a rework. |

Edit it in the **Trusted review bots** card on this page, or through
`PUT /api/admin/settings` (cookie session only). `uzi admin review-bots` lists
the entries but cannot change them. After an upgrade, bots that aren't
collaborators stop triggering reworks until they are listed here; see the
[upgrade note](./mr-review-watcher.md#trusted-review-bots).

## Hosted worker quota

On a k8s deployment with [hosted workers](./hosted-workers.md) turned on, a
single setting bounds self-service provisioning:

| Setting | Default | Controls |
|---|---|---|
| `hosted_worker_quota` | 2 | Maximum persistent hosted workers each user may provision, from 0 to 20. Every size counts as one. Zero disables self-service provisioning without changing existing workers. Ephemeral workers have a [separate cap](#ephemeral-workers). |
| `hosted_default_size` | `l` | Size the persistent provision form preselects: any existing size, shipped (`s`, `m`, `l`, `l-highmem`) or admin-added; an unknown name is refused. Only the preselection changes: the provision API still requires an explicit size, and existing workers keep theirs. |

Edit them in the **Hosted worker quota** card on **Admin → Workers**. The quota
must be an integer from `0` to `20`; each setting saves independently of the other cards.
Saving an empty default size (**Reset to default**) restores `l`; the quota itself has no reset and needs a number.

The same tab has a **Worker sizes** card that edits what each shipped size provides
(CPU, memory, data and DinD disk), resets it to the shipped values, and adds or
removes sizes; see [Editing sizes](./hosted-workers.md#editing-sizes-admins). The
default-size settings here and under [Ephemeral workers](#ephemeral-workers) may name
any existing size, shipped or admin-added, and a size either one names cannot be
removed. The environment override `UZI_EPHEMERAL_DEFAULT_SIZE` (chart
`workers.ephemeralDefaultSize`) still accepts shipped names only, because it is
validated at boot before the size table exists.

Every size counts the same 1 against this quota; see
[Hosted workers](./hosted-workers.md#type-and-size). This setting exists (and
is editable) on every instance, including compose ones — it's simply inert
there, since hosting itself is off unless an admin turns it on for the
deployment (see [Configuration](./configuration.md#hosted-k8s-workers-prd-58)).

## Ephemeral workers

The **Ephemeral workers** card on **Admin → Workers** holds the instance switch
(`ephemeral_workers_enabled`) and three settings that tune
[ephemeral hosted workers](./hosted-workers.md#ephemeral-worker-lease). All of them need
[hosted workers](./hosted-workers.md) turned on for the deployment.

| Setting | Default | Controls | Env that overrides it |
|---|---|---|---|
| `ephemeral_max_per_user` | 2 | Maximum concurrent ephemeral workers each user may hold, from 0 to 20. `0` stops ephemeral provisioning for everyone. | `UZI_EPHEMERAL_MAX_PER_USER` |
| `ephemeral_default_size` | `m` | Size every new ephemeral worker is provisioned at: any existing size, shipped or admin-added (the environment override accepts shipped names only). | `UZI_EPHEMERAL_DEFAULT_SIZE` (chart `workers.ephemeralDefaultSize`) |
| `ephemeral_lease` | `2h` | How long an idle ephemeral worker stays available to its owner's next run on the same repository and branch after a run completes. A Go duration from `0s` to `2h`; `0` means no lease. | `UZI_EPHEMERAL_LEASE` (chart `workers.ephemeralLease`) |

A write that is out of range (a negative or non-integer cap, an unknown size, a lease
above `2h` or not a duration) is refused with a field error and the stored value is
unchanged. Saving an empty or whitespace-only value resets the setting to its default;
surrounding whitespace is trimmed otherwise.

**Environment wins.** When the environment variable in the last column is set to a
non-blank value, it takes precedence over the saved value: the field shows
**Set by environment** and is disabled, and `PUT /api/admin/settings` for that key is
refused with `409`. The environment value is interpreted as it always was, so an install
that already sets one behaves the same after upgrading:

- The cap is read leniently: a non-numeric value or `0` becomes `2` (a leading number is kept), and a value above
  `20` is honoured. So `UZI_EPHEMERAL_MAX_PER_USER=0` still means `2` and locks the field.
  To stop ephemeral provisioning, unset the variable and save `0` here, or turn the
  ephemeral workers switch off.
- An unknown size falls back to `m`.
- The lease is read strictly, any duration from `0` to `2h`; anything else refuses to
  boot the api.

Unset the variable (on the chart, leave `workers.ephemeralLease` and
`workers.ephemeralDefaultSize` unset) to edit the field again.

**Changes take effect without a restart.** The provisioner reads the cap, size and
lease on every pass, and the reaper and hibernation wake pass read the lease on every pass; run claims, the lease started when a
run completes, worker health and the worker list's lease expiry read the current lease.
Other api replicas see a change within the settings cache TTL.

- **Lease expiry is lease start plus the current lease.** Shortening the lease releases
  leased idle workers whose new expiry has already passed on the next reaper pass;
  lengthening it extends the existing leases; `0` releases every leased idle worker on the
  next pass, except ones under a custody hold.
- **Lowering the cap evicts nothing.** An owner above the new cap keeps the workers they
  have, and gets no new ephemeral worker until theirs are released.
- **Existing workers keep their size.** The default size applies to workers provisioned
  after the change.

**Upgrade note.** The chart's `workers.ephemeralLease` and `workers.ephemeralDefaultSize`
now default to unset and render their environment variable only when set (an explicit
`0` lease still renders). An install that sets either value keeps it, and sees that field
locked until the value is unset; an install that never set them gets editable fields with
the same defaults (`2h` and `m`), so behaviour on upgrade is unchanged. Setting
`UZI_EPHEMERAL_LEASE` in `api.config` or `api.secretEnv` now fails the chart render: set it
through `workers.ephemeralLease` instead, so there is one source. The `UZI_EPHEMERAL_DEFAULT_SIZE`
guard is unchanged.

## Worker hibernation

| Setting | Default | Controls |
|---|---|---|
| `worker_hibernation_enabled` | `false` | Whether admins may [hibernate](./hosted-workers.md#hibernation) idle persistent hosted workers (Deployment scaled to 0, worker row, join-token Secret and volumes kept). Turning it off wakes every hibernated or still-hibernating worker, at most 10 per sweeper pass. Waking is never gated by this setting. |
| `worker_hibernation_auto` | `false` | Whether the api [hibernates idle workers automatically](./hosted-workers.md#automatic-hibernation). Effective only while `worker_hibernation_enabled` is on. Enable it only once the [PRD #4206](../prds/4206-worker-hibernation-cache-cleanup.md) cache cleanup is deployed, including the worker support it needs: a worker image that advertises the `hibernation_cache_prune_v1` capability (see [Cache cleanup before sleep](./hosted-workers.md#cache-cleanup-before-sleep)). |
| `worker_hibernation_idle_after` | `336h` | How long a worker must show no run activity before automatic hibernation considers it. A Go duration from `1h` to `2160h`. |
| `worker_hibernation_surplus` | `false` | Whether the automatic pass also keeps a [warm reserve](./hosted-workers.md#surplus-warm-reserve): among an owner's interchangeable workers, one idle ready worker stays awake and the pool's other idle workers are hibernated after the surplus threshold. With it on, an owner's pooled workers also share an [owner-wide long idle clock](./hosted-workers.md#owner-wide-long-clock), and the api [wakes one hibernated member](./hosted-workers.md#surplus-warm-reserve) when a pool has no warm worker. Effective only while `worker_hibernation_enabled` and `worker_hibernation_auto` are both on. |
| `worker_hibernation_surplus_idle_after` | `2h` | How long a surplus worker must show no run activity before the surplus rule hibernates it. A Go duration from `15m` to `336h`. The pass uses the shorter of this and `worker_hibernation_idle_after`; the settings card shows a hint when this value is longer. |

Edit them in the **Worker hibernation** card on **Admin → Workers**. Hibernate and
Wake are per-worker buttons in **Admin → Health**. Roll back migrations before an
older api if you downgrade; see
[Downgrading](./hosted-workers.md#downgrading).

## Maintenance mode

An admin can switch on **Maintenance mode** from the **Maintenance mode** card
on **Admin → Instance**, with an optional reason, before infrastructure work
such as draining nodes. While it is on, every user sees a banner. New runs are
still created but wait in the queue ("waiting: uzi is in maintenance mode"),
and nothing starts them until an admin turns it off. Work that had already
started keeps running and finishes. Only an admin can change it, and only from
the web. Admins: see [Instance maintenance mode](./instance-maintenance.md).

## Custody hold limit

The recovery custody admission limit, how many [admission
units](./run-recovery.md#reviewing-and-resolving-held-work) one owner may have
before uzi stops admitting their **new** runs, is one setting. A unit is one hold,
except that a run's open holds on the same original worker, from any of its generations, count as one
unit together:

| Setting | Default | Controls |
|---|---|---|
| `custody_hold_limit` | 8 | The per-owner admission limit, a whole number from 1 to 1000. There is no zero or "unlimited" value. One deployment-wide value, applied separately to every owner. |

Edit it in the **Custody hold limit** card on **Admin → Workers**. The
settings API and the form refuse `0`, negatives, non-integers, signs such as `+12`
and anything above 1000.

- **Raising it admits more work; lowering it blocks future claims only.** Lowering
  never cancels a run or releases or discards a hold, and prune, teardown and
  release safeguards still see every open hold. The checker (`cross_check`)
  exemption and the statement-snapshot overshoot are unchanged; how holds are
  counted is described in
  [Run recovery](./run-recovery.md#reviewing-and-resolving-held-work) and
  [ADR-2445](../adr/2445-custody-admission-accounting.md).
- **The limit is also a hard per-run bound.** A queued run whose own open holds
  (counted or not) reach the limit is not started, even when its owner is below the
  limit; only that run waits. The owner's Resume does not bypass it. The owner
  frees the run by discarding or settling that run's own retained holds; nothing is
  released automatically.
- **No restart.** The API replica that saves it applies it on the next read; other
  replicas pick it up within one settings cache TTL (`SETTINGS_CACHE_TTL`, default
  5s) once their refresh succeeds. If a refresh fails while a good value is cached,
  the last good value keeps being used.
- **Every consumer reads the same value:** claim admission, the continuation
  exemption (a previously claimed queued run keeps resuming with 1 to limit-1 of its
  own open holds), the hard per-run bound, the queued-run health reason, the `custody_hold_limit` and
  `blocked_runs` figures in `uzi run recovery`, the `custody.holds`
  [health check](./admin-health.md), and the Slack custody-episode message.
- **Unreadable fails closed.** With no usable value (unreadable right after boot or
  right after a save on that replica, or a hand-edited invalid stored row), uzi never
  substitutes 8 and never disables the limit:
  - new run-lane claims are refused (the dedicated cross-check lane is unaffected,
    but legacy checker children claimed through the ordinary run lane wait that cycle);
  - queued runs show "new runs are paused: the custody hold limit setting could not
    be read; an admin should check Admin → Workers settings" (an older server may still
    show the previous wording, which named Admin → Instance);
  - the held-work listing (`GET /api/recovery/holds`, `uzi run recovery`) returns a
    generic error;
  - the `custody.holds` health check reports `unknown` and names `custody_hold_limit`.

  An admin saving a valid value clears it.

## Research fetch caps

Five limits bound what one official-sources research run may download (see
[Egress profiles](./egress-profiles.md)). The api reads them when it admits
every fetch of a run in the [isolated research lane](./isolated-research-lane.md),
which is a job or run bound to a site list.

| Setting | Default | Controls |
|---|---|---|
| `fetch_max_file_bytes` | 26214400 (25 MiB) | The largest single download, counted after decoding. 1 to 1073741824 (1 GiB). The fetcher's own ceiling (25 MiB unless the chart's `workers.isolatedLane.fetcher.maxFileBytes` sets another value) still applies, and a value above `fetch_max_run_bytes` is capped at it. |
| `fetch_max_run_bytes` | 209715200 (200 MiB) | The total one run may download. 1 to 10737418240 (10 GiB). |
| `fetch_max_run_files` | 100 | How many downloads one run may make. 1 to 10000. |
| `fetch_max_concurrent_per_run` | 4 | How many fetches one run may have in flight at once. 1 to 32. |
| `fetch_max_run_attempts` | 500 | How many fetch requests one run may make, allowed or refused, so a run that has used up its bytes or files can't keep asking. 1 to 100000. |

There is no "unlimited" value: `0` is refused. Edit them on **Admin → Instance
→ Research fetch caps**, which shows the two byte caps in MiB (a fraction such
as `0.5` is allowed and rounded to whole bytes) and checks each range before
saving. No environment variable sets these caps.

## Run health

uzi can flag a run that looks stuck, looping, or close to its timeout — see
[Run health](./run-health.md) for what each flag means. Tune it, or turn a
signal off, from **Admin → Instance → Run health**:

| Setting | Default | Controls |
|---|---|---|
| Enable run-health detection | on | Turns the whole detector on or off. |
| Stalled after | 300s (5m) | Seconds of silence, with no tool call in flight, before a running run is flagged stalled. Also the floor for the silent-delegation threshold, `max(Long tool call after, this)`. |
| Long tool call after | 1200s (20m) | `health_tool_call_seconds` — how long the oldest open tool call of a run's main agent may run, on a run that has also been silent for the **Stalled after** window (or for this threshold, if **Stalled after** is `0`), before it's flagged stalled. This check is skipped while a call to a subagent is open; that case uses the silent-delegation threshold, the larger of this and **Stalled after**, measured as run-wide silence. `0` turns off both signals. See [Long tool calls](./run-health.md#long-tool-calls). |
| Near timeout at (% of wall-clock budget) | 85 | `health_near_timeout_pct` — the share of a run's wall-clock budget (`RUN_TIMEOUT`, or its frozen `budget_wall_seconds` for a milestone-scaled run, PRD #122) it must have used, in **active** running time only (time parked at a gate is excluded), before it's flagged near timeout. It also sets when a running trial of an [eval](./evals.md#the-near-limit-warning) is near its time limit on the eval page, `uzi eval get` and `uzi eval report`, measured against that trial's own limit from its first claim (setup and usage-limit waits included); `0` turns that warning off too. |
| Maximum per extension (seconds) | 57600 (16h) | `run_extension_cap_seconds` — the most extra wall-clock time an owner may grant in one [Extend](./run-health.md#giving-a-run-more-time) request (web chooser, `uzi run extend --by`, the API input, or the [Slack run card](./slack.md#using-it)'s **Extend**, which offers one step of 1 h, or the room left under the run's total-time limit when that is less (this setting is at least 1 h whenever it is on), and reads this setting fresh at each press). It is a per-request limit, not a lifetime total per run: an owner may extend a run again and again, and each extension is an explicit, audited action. Repeated grants therefore permit longer resource use, and nothing extends a run automatically. A run's total extension is bounded only by a [technical limit](./run-health.md#how-much-time-a-run-can-have-in-total). The same per-request limit applies to an [eval's trial time-limit extension](./evals.md#extending-the-time-limit) (`uzi eval extend`, **Extend time limit…** on the eval page). `0` turns extending off instance-wide, including the Slack card's **Extend** and an eval's trial time-limit extension (409 `eval_extend_cap_disabled`). |
| Stuck queued after | 600s (10m) | Seconds a run may sit queued before it's flagged waiting for worker. A Docker worker repo allowlist block is flagged as soon as it is detected instead; `0` still disables it. |
| Awaiting approval after | 3600s (1h) | Seconds a run may sit awaiting approval before it's flagged; skipped for autopilot runs. |
| Slack nudge cooldown | 1800s (30m) | Minimum time between Slack DMs about the same run's flag — see [Slack notifications](./slack.md). |

**A repo-bearing run can also be waiting on the Docker worker repo
allowlist.** If the owner's online workers are all Docker workers and the
run's repo isn't on that allowlist, the run is flagged waiting for worker as
soon as the block is detected, not after "Stuck queued after" (setting that to
`0` still disables it). The reason names the allowlist directly, distinct from
"no worker online" or "all workers busy", and tells a non-admin owner to ask
an admin to add the repo — see
[Run health](./run-health.md#what-the-flags-mean). That allowlist is keyed
by **repo id**, not path, so a repo re-added to uzi (say, after moving it to
a new forge) gets a new id and silently drops off — nothing re-adds it for
you. The Repos page's **Setup** chip surfaces each repo's optional
capabilities (repo skills, repo instructions, tool profile, Docker workers)
as on/off with where to set them, staying neutral while a repo sits on its
safe defaults and escalating to an info tone only once a queued run is
actually blocked this way.

## Completion check

Whether uzi checks, before an interlocked issue run opens a pull/merge
request that closes its issue, that every milestone of the approved plan was
actually declared done: **Completion check** (`completion_interlock_rollout`),
**on by default** for a new, unseeded issue run using either the Claude or
Codex harness. A run started from a seeded plan (`uzi run create --plan-file`)
is exempt because it never sends the plan-bearing report the check hooks into. Turning it off is an
explicit, instance-wide kill-switch — an issue run created while it's off
behaves as it did before this feature existed. A cold settings read without a
valid cache snapshot also leaves that new run unstamped; later runs can be
stamped once the setting is readable. A run created before the switch was
flipped keeps the stamp set at its own creation.

A worker must also advertise the `completion_interlock_v1` protocol
capability to claim a stamped run in the first place. For an interlocked Codex
run, the worker must also advertise `codex_completion_interlock_v1`. If none of the run
owner's online workers has the required protocol capabilities, the run stays
queued. Health can report an earlier placement blocker, such as a missing repo
capability. Once those checks pass, it names a missing shared
`completion_interlock_v1` protocol before a missing
`codex_completion_interlock_v1` protocol; a custom Codex model can have its own
capability gap. Upgrade the owner's workers to this release
to clear it (a worker from v0.83.0 onward can claim an interlocked Claude run,
but an older one than this release may still pause it at finalize; see the
CHANGELOG). Turning Completion check off does **not** release a run
already queued this way: it only stops stamping runs created afterwards, so
the stuck run needs a capable worker, or cancel it and create it again.
See [Completion holds and the structural interlock](./run-completion-hold.md)
for what the check does and what an owner sees when it catches something.

## Guardrail override (per repo)

uzi refuses to enable a repo, or to start or claim a run against it, if its bot
could push or merge to the default branch — see "Least privilege: what uzi
verifies" in the [GitLab](./gitlab-bot-setup.md#least-privilege-what-uzi-verifies),
[Forgejo](./forgejo-bot-setup.md#least-privilege-what-uzi-verifies), and
[GitHub](./github-bot-setup.md#least-privilege-what-uzi-verifies) setup docs
for what triggers the block on each forge.

This is not one of the instance-wide settings above: it is a **per-repo, per-decision**
exception, not a knob. An **instance admin only** can grant it — a member still cannot
self-allow, not even for a repo they own. What a member *can* do is ask: when their own
Enable attempt is refused for a **waivable** reason, a **Request admin approval** action
appears on their own Repos page. It takes a required reason of their own and records the
request; only an instance admin can approve it. Allowing a repo, whether inline or via a
request, requires a written reason, and the write is recorded with the admin's identity
and a timestamp — there's no anonymous or unattributed override.

Admins act on it in two places: **inline on the Repos page**, for any repo they
can already see, with "Allow anyway" (blocked) or "Revoke" (already allowed); and
from a cross-user **Admin → Blocked repos** page. That page is built from the
**last stored privilege sweep**, not a live re-check, so a connection that was
never privilege-checked is invisible there — the page flags when the picture may
be incomplete rather than rendering an empty list as clean. **Revoke** re-arms
the block immediately. An override never auto-expires — silently re-blocking a
repo with nobody present to fix it would be worse than the problem the guardrail
exists to prevent — but the Blocked repos page flags an override as stale once
it's roughly 30 days old, so an old accept-risk decision doesn't quietly outlive
its reason.

The same page also has a **Pending override requests** section: each request shows
who asked, the repo, their reason, and the coded findings that refused their Enable
attempt. An admin **Approve**s or **Reject**s it, either way with an optional note
back to the requester. Approve sets the same per-repo override described above — the
member's own reason, the admin's identity, and a timestamp — it does **not** enable
the repo; the owner still has to retry Enable so the live guard runs again against
the current forge state. The requester gets a one-time Slack DM with the
decision when their Slack account is linked (see [Slack](./slack.md)); either
way, the Repos page row for that repo also shows the decision.

**The override can never waive the case where uzi couldn't read the repo's
protection at all.** A forge read error, timeout, or an unverifiable answer (see
the GitHub classic-branch-protection case in the setup doc above) still refuses
the run even on a repo an admin has allowed — an admin can accept a risk uzi
told them about, never one uzi couldn't see. For the same reason, **Request admin
approval** only ever appears for a waivable refusal: an unverifiable-protection
refusal offers no request action at all, because no override, requested or
admin-granted, could ever clear it.

The `uzi admin guardrail-impact` and `uzi admin blocked-repos` CLI commands give
the same picture from a terminal instead of the web UI — see
[docs/cli.md](./cli.md#commands) for both.

## Validation

- A label value (`uzi` or autopilot) may not be empty, longer than 64
  characters, or contain a comma (GitLab's own label-list separator).
- The `uzi` and autopilot labels must be distinct. An equal pair would
  autopilot every runnable issue, conflating "uzi's to run" with "skip the
  plan gate".
- The near-timeout share is a **percent**, not a duration: `0` disables it,
  or a whole number from 50 to 99; anything else — negative, non-integer,
  below 50, or 100 and above — is rejected. The floor keeps a fat-fingered
  low value from recreating the noise a bare timer used to cause; 100 is
  excluded because the run is stopped at exactly that point, so the flag
  would fire at the same instant.
- The remaining detection thresholds (stalled, stuck queued, awaiting
  approval) and the Slack nudge cooldown each accept `0` or a whole number of
  seconds from 60 to 86400 (one day); anything else — negative, non-integer,
  or 1–59 — is rejected, so a fat-fingered value can't silently misconfigure
  a signal for a day or more. For the three seconds-based detection
  thresholds, `0` **disables that signal**. For the Slack nudge cooldown, `0`
  means something different: no rate limit, so a nudge fires on every
  ok→flagged transition instead of at most once per window.
- The maximum per extension is `0` (extending disabled instance-wide) or a
  whole number of seconds from 3600 to 604800 (1h to 7d); anything else —
  negative, non-integer, or a value in between the two ranges — is rejected.
- An invalid save is rejected before anything is written. The same rules run
  client-side first for immediate feedback, but the server is the source of
  truth.

## Changing a label never touches GitLab

Renaming a label here doesn't create or rename anything on the forge —
create the label in GitLab yourself (or it simply never matches anything).
uzi only reads label names; the label objects themselves stay entirely
GitLab's.

## Resync after a change

Saving a changed `uzi` or autopilot label triggers a full resync of every
enabled repo, not just the next incremental poll, so the effect isn't
instant: boards drop issues that only carried the old label and pick up the
new set once that repo's resync completes. See "Freshness contract" in
[Configuration](./configuration.md) for how sync cadence otherwise works.
This resync fires only on those two — since only they change which issues a
board's any-state fetch keys on — not a default-theme-only save, which is
presentation-only and never affects what a board shows.

## No secrets here

Instance settings are plain values, readable by any admin — never put a
token, password, or PAT in a settings field. Secrets (Anthropic tokens,
forge PATs) have their own encrypted-at-rest storage; see
[ARCHITECTURE.md](../ARCHITECTURE.md#secrets-per-user-credentials-at-rest).
