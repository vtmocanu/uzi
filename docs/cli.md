---
title: uzi CLI
order: 105
audience: user
---

# uzi CLI

`uzi` is the terminal control surface for the factory: it drives the same API
the web UI does, so anything you can do in a browser you can do headless —
list and follow runs, approve/reject/revise a plan gate, read the judge's review,
manage workers and repos, and (read-only) admin state. Built for humans
(tables on a TTY) and agents (`--json`, documented exit codes) alike.

## 1. Install

```sh
brew tap vtmocanu/tap
brew trust --formula vtmocanu/tap/uzi-cli   # one-time: Homebrew 6+ requires trusting third-party formulae
brew install vtmocanu/tap/uzi-cli
uzi version
```

`vtmocanu/tap` resolves to `github.com/vtmocanu/homebrew-tap` on its own (Homebrew maps
a bare `user/repo` tap name to `github.com/user/homebrew-repo`), so no explicit remote
is needed. `brew trust` is a one-time step: Homebrew 6+ refuses to load a third-party
formula until it is trusted, so trust just the `uzi-cli` formula rather than the whole
tap.

The formula builds `uzi` from source: `brew install` downloads the release source
tarball and runs `go build` (Homebrew installs Go as a build dependency). No access to
the product repo is required.

On first run the CLI also drops a Claude Code skill at
`~/.claude/skills/uzi-cli/SKILL.md` (generated from the binary's own command
tree, so it never drifts). No manual step is needed, but you can force a
refresh — e.g. right after upgrading — with `uzi skill install --force`, and
check it with `uzi skill status` (details under **Bundled skill and
session-start hook**, below).

## 2. Point it at your instance

Every command needs a base URL: pass `--url`, set `$UZI_URL`, or run
`uzi login` (below), which saves it for you. Only `https://` URLs are
accepted — plus plain `http://` on `127.0.0.1`/`localhost`, for a local
compose stack — so a credential is never sent in the clear.

## 3. Authenticate

Two paths, one credential.

**Human — `uzi login`.** Browser-brokered, no loopback listener, so it works
over SSH and in containers:

```sh
uzi login
```

It prints a one-time code and a URL, opens your browser to **Approve CLI
login**, and waits. Type the code from your terminal, pick a scope, and
approve — the CLI's token is saved to `~/.config/uzi/credentials.toml`
(0600) the moment you do.

**Agent or CI — a static token.** Mint one in **Settings → Access**, copy it
once (it's shown exactly once), and set it:

```sh
export UZI_URL=https://your-uzi-instance
export UZI_TOKEN=uzc_...
uzi run list --json
```

`UZI_URL`/`UZI_TOKEN` need no `$HOME`, no browser, no cookie — the whole
headless path. **In CI, keep `UZI_TOKEN` in a secret (e.g. a GitHub Actions
secret), never a plain variable.**

**Holding more than one credential?** Both `uzi login` and `uzi auth token`
can target a *named context* instead of overwriting the one you already have —
see [Named contexts](#named-contexts) below.

## Vault: check status and unlock

The CLI does not get a keyslot here.
After an API restart, use explicit `uzi vault unlock` or open/focus an
eligible HTTPS browser tab holding a live grant. Browser restoration does
not provide unattended CLI continuity and CLI unlock does not mint a browser
grant. See [Browser re-unlock](vault-threat-model.md#browser-re-unlock).

After authenticating, run `uzi vault status` to print `locked` or `unlocked`
for the active user. A server supporting optional vaults reports `off` for
unprotected users. `--json` includes `unlocked` and, when the server provides
it, `mode`. Older servers retain locked/unlocked behavior. Status output
remains visible with `--quiet`.

Run `uzi vault unlock` in a terminal to enter your login password or, for
an OIDC-only account, your dedicated vault passphrase. The prompt goes to
stderr and input is hidden. Unlock opens an existing vault; it does not
create one. Set an OIDC vault passphrase in the web app first.

For an owner-controlled script, explicitly pass `--password-stdin` with
non-terminal stdin, for example using a password manager's stdout:

```sh
pass show uzi/vault | uzi vault unlock --password-stdin
```

The command reads one line, strips its trailing LF or CRLF, and preserves
leading and trailing spaces. A final line without a newline is accepted.
Empty input or input over 1 MiB is rejected. Non-terminal stdin without
`--password-stdin`, or a terminal with that flag, is a usage error.
There is no password-valued flag, positional argument, environment setting,
or persisted re-unlock key. Agents must ask the owner to unlock, never
solicit or read the owner's password or passphrase.

A successful explicit unlock or eligible browser restore best-effort queues
that owner's `vault_locked` recovery parks promptly; scheduled retry remains
the fallback and workers start through the normal claim path.

On success, unlock prints `Vault unlocked.` unless `--quiet` is set.
`--json` returns `{"unlocked":true}`, including with `--quiet`; the terminal
prompt still goes to stderr. Unlock submits once and never retries
automatically. Terminal input fails closed if cleanup fails: no password
is submitted.

| Exit | Vault result |
|------|--------------|
| 0 | Success |
| 1 | Generic input/read/cleanup failure or cancellation |
| 2 | Usage error, including invalid flags/arguments, empty or oversized input, or stdin/flag mismatch |
| 3 | Authentication failure; wrong password and no existing vault both report `incorrect password` |
| 6 | Unreachable server, server error, or HTTP 429 rate limit |

A 429 reports a safe retry hint when the server supplies a valid positive
`Retry-After`; wait before making another attempt. Arbitrary unlock error
response bodies are not printed.

## Commands

```
uzi login | logout | auth token [--with-token] | auth status [--all] | whoami
uzi context list | current | use <name> | set <name> --url <url> | rm <name>
uzi vault status
uzi vault unlock [--password-stdin]
uzi run list | get <id> [--field <name> ...] [--reconciliation-before-gate-revision <n>]
uzi run logs <id> [--follow] [--after <seq>]
uzi run plan <run-id> [--version N] [--diff] [--json]
uzi run wait <id> [--until <status,...>] [--interval <dur>] [--timeout <dur>] [--min-plan-seq <n>]
uzi run create --repo <id> --issue <iid> [--plan-file <path>]
                [--agent-source own|repo] [--exclude-agents a,b]
                [--planned-commit <sha>] [--require-base] [--force]
                [--harness claude|codex] [--provider <name|uuid>|none]
                [--model <id>] [--effort low|medium|high|xhigh|max]
uzi run approve <id> [--agent-source own|repo] [--exclude-agents a,b]
                [--override-capabilities]
                [--expected-gate-revision <n>]
                [--reset-milestones --reason <text> --expected-reset-state-digest <digest>
                 --expected-completion-revision <N|null>]
uzi run reject <id> [--message <text>] [--expected-gate-revision <n>]
uzi run revise <id> [--message <text>] [--expected-gate-revision <n>]
uzi run cancel <id> [--discard-pending-outcome]
uzi run stop <id> [--message <text>]
uzi run scope <id> --through <n>
uzi run extend <id> --by <duration>
uzi run pause <id> [--now|--cancel]
uzi run resume <id>
uzi run resume-now <id>
uzi run resume-now <id> --policy-mode <preserve|fresh_from_saved_work|fresh_one_claim> --episode <uuid>
                [--guidance <text> | --guidance-file <path>] [--yes]
uzi run decide <id> (--continue [--guidance <text>] | --partial <ids> --reason <text> | --accept <ids> --reason <text>)
uzi run follow-up <id> [--message <text>]
uzi run answer <id> [--message <text> ...]
uzi run inputs <id> [--json]
uzi run lead-config <id> [--json]
uzi run expedite <id> [--clear]
uzi run rework <id> [-m|--message <text>]
uzi run ci-autofix <id> [--enabled[=false]] [--clear]
uzi run export <id> --output <path> [--capture <id>]
uzi run fetches <id> [--json]
uzi run recovery [<id> | --user <uuid>] [--json]
uzi run discard <id> --hold <hold-id> [--yes]
uzi run held <id> [--json]
uzi run held expire <id> [--yes]
uzi schedule create --repo <id> [--repo <id> ...] (--issue <iid> | --sweep [--label <l> ...] [--create-missing-labels] | --prompt <text>
                    | --ci-watch [--workflow <key|name> ...] [--artifact <name|glob> ...] [--prompt <text>])
                    (--at <rfc3339> | --cron <expr>) [--tz <iana>]
                    [--auto-approve[=false]] [--wait-on-limit[=false]]
                    [--max-issues <n>] [--guidance <text>]
                    [--output mr|issues]
                    [--model <alias|id>] [--apply-model-to-agents[=false]]
                    [--harness claude|codex] [--provider <name|uuid>|none]
uzi schedule list | get <id> [--episodes-cursor <c>] | pause <id> | resume <id> | run-now <id> | delete <id>
uzi schedule pause-all --until <when> | resume-all | pause-status
uzi schedule edit <id> [--cron <expr> | --at <rfc3339>] [--tz <iana>]
                   [--prompt <text> | --label <l> ... [--create-missing-labels]]
                   [--auto-approve[=false]] [--wait-on-limit[=false]]
                   [--guidance <text> | --clear-guidance]
                   [--max-issues <n> | --clear-max-issues]
                   [--output mr|issues|""]
                   [--model <alias|id>] [--apply-model-to-agents[=false]] [--repo <id>]
                   [--harness claude|codex|""] [--provider <name|uuid>|none|""]
                   [--workflow <key|name> ... | --clear-workflows]   # ci_watch only
                   [--artifact <name|glob> ... | --clear-artifacts]  # ci_watch only
uzi schedule catalog list
uzi schedule catalog enable <slug> --repo <id> [--repo <id> ...] [--create-missing-labels]
uzi schedule reset <id>
uzi schedule clone <id> [--repo <id>]
uzi schedule add-repo <id> --repo <id>
uzi review show <id> | backlog [--bucket todo|filed|done|dismissed|all] [--category label,label]
uzi review resolve <id> <rec> | --category <c> --target <t>
uzi review dismiss <id> <rec> | --category <c> --target <t> --reason wont-do|not-an-issue
uzi review undo <id> <rec> | stats [--json]
uzi review file <id> <rec> [--repo <repo-id>]
uzi findings list [--repo <id>] [--bucket to_file|filed|done|dismissed|all] [--run <id>]
uzi findings draft <finding-id> [<finding-id>...] [--json]
uzi findings file <finding-id> [<finding-id>...] [--send-to-uzi]
uzi findings release <operation-id> --confirm-no-issue
uzi findings dismiss <finding-id> --reason wont-do|not-an-issue
uzi findings resolve <finding-id>
uzi findings undo <disposition-id>
uzi findings stats [--repo <id>] [--json]
uzi handoff -m <text> | -f <path> [--base <ref>] [--issue <iid>] [--mr] [--review] [--then-fix] [--interactive] [--repo <id>]
uzi handoff rm <run-id> | review <run-id>
uzi token list
uzi rate-limits [--provider claude|codex]
uzi worker list | rm <id> | set-token <worker-id> <label> | set-token <worker-id> --default
uzi worker cordon <id> [-m <reason>] [--json]
uzi worker uncordon <id> [--json]
uzi repo list | remove <id> [--force]
uzi repo env list <id> [--json]
uzi env list [--json]
uzi project-sync status <repo> | resync <repo>
uzi pr list [--repo <id>] | checks <iid> [--repo <id>] [--watch]
uzi ci list [--repo <id>] [--limit <n>] | jobs <run-id> [--repo <id>] | fix <ref> [--repo <id>]
uzi admin users | workers | rate-limits | cli-tokens | products | guardrail-impact | blocked-repos | review-bots
uzi admin runs [--all [--user <uuid|email>] [--since <rfc3339>] [--status <s[,s]>]] [--json]
uzi admin usage [--window lifetime|last_7_days]
uzi admin health [--all] [--strict]
uzi admin agent-source get | status
uzi admin review backlog [--bucket todo|filed|done|dismissed|all] [--category label,label] | stats [--json]
uzi admin egress-profile list | show <name>
uzi admin provider list | get <id|name>
uzi admin maintenance status [--json]
uzi settings get
uzi settings reserve --threshold <1..100|off> [--pause-running[=true|false]]
uzi settings slack get | set [--outcome ping|card-only] [--progress ping|card-only]
                         [--health ping|card-only] [--automation ping|off|digest-only]
                         [--quiet HH:MM-HH:MM|off] [--decisions-respect-quiet[=false]]
                         [--digest HH:MM|off] [--show-run-details[=false]]
uzi settings codex-mode default|auto
uzi settings harness-overflow on|off
uzi settings set <setting> [--harness claude|codex] <value>
uzi settings reset <setting> [--harness claude|codex]
uzi agent-template list
uzi agent-template show <name|id>
uzi agent-template set <name|id> --harness claude|codex [<model>] [--effort <level>]
uzi agent-template reset <name|id> --harness claude|codex [--effort]
uzi skill status | install [--force] | install-hook | uninstall-hook
uzi docs list [--audience user|operator|design|contributor|all]
uzi docs show <slug>
uzi docs search <query> [--audience user|operator|design|contributor|all]
uzi tui [run-id]
uzi version
```

Global flags: `--json`, `--url <url>`, `--quiet`, `--no-color`,
`--context <name>`/`-c <name>`.

Cost is a recorded **API-equivalent** comparison, not a bill: Claude uses
its SDK figure and Codex uzi's pinned Standard table for either auth mode.
Subscription users may consume purchased credits. `uzi run get` marks
priced cost API-equivalent; legacy `subscription` reads `no estimate`,
unreported reads `cost unavailable`, and neither shows per-run dollars even
when a partial cost is stored. See [run cost](./run-cost.md#metered-subscription-and-unreported-cost).

A few worth knowing:

- **`uzi admin usage --window lifetime|last_7_days` selects the human report's
  window (default `lifetime`).** The factory summary and per-user rows use
  the same window. `RUNS` counts primary work runs (issue, task, prompt, job,
  self_improve) with recorded usage. Finished, failed and the failure rate
  count every terminal run except chat (helper runs included), including runs
  without usage; failure rate is failed runs divided by finished runs. Tokens and API-equivalent cost also
  include helper runs (judge, cross_check, mr_rework, ci_fix); chat is
  excluded. Cost shows `$0.00` for metered zero and discloses runs without a
  cost estimate and unreported runs. Incomplete totals include recorded partial
  costs. Recoverable work may already have been landed.
  The table's `CLAUDE/CODEX` column splits the selected window's same primary
  runs as `RUNS` by harness, so the two numbers sum to it. The column is omitted against an
  older API without the split.
  `--json` returns the complete API response with both windows and additive
  per-user seven-day fields, plus `harness_runs` / `last7_harness_runs` per
  user; the flag selects only the human report. Invalid
  window values are rejected before a request, including with `--json`.
  With an older API missing a user's `last_7_days`, the CLI returns an
  upgrade error before printing a seven-day human report; lifetime and JSON
  remain usable.
  The factory's failure recency and each user's `SINCE` column stay lifetime
  in both windows, showing minutes, hours or days since the last failed run.
  A scope with lifetime finished runs but no failures shows `no failures`;
  one with no lifetime finished runs shows `-`. These are the same definitions
  as Overview: chat, rejected plans and `base_diverged` required-base
  rejections do not count as failures; failed helper runs (judge,
  cross_check, mr_rework, ci_fix) do. Required-base rejections remain in the
  finished-run denominator and have a separate numeric `base_diverged` count
  in usage JSON. See [usage accounting](./run-cost.md#rejected-runs-and-failure-accounting)
  for the partition identity and the web bar's combined **rejected** segment.

- **`--harness` picks the run's execution engine; omit it to let the server
  resolve one.** `run create --harness claude|codex` and `schedule create
  --harness claude|codex` request a specific harness outright; omitting the
  flag leaves the server's own resolution in charge (your effective default,
  or whichever harness you have a usable credential for; with both usable and
  no default, eligible new issue runs (manual, autopilot or schedule; no
  explicit harness or issue harness label, model pin, Anthropic credential
  override or Plan/Code cross-check) are
  [chosen by weekly limits](./rate-limits.md#how-the-automatic-default-picks-a-harness)
  and other runs keep the usual resolution; with an explicit default, [optional overflow](#harness-overflow) for
  eligible new issue runs). `schedule edit
  --harness ""` clears a schedule's pin back to per-fire resolution; leaving
  the flag unset on edit leaves the stored pin unchanged. The resolved
  harness shows as a `HARNESS` row on `uzi run get`; on `uzi run list` it's
  a `HARNESS` column that shows `codex` for a Codex run and is left blank
  for a Claude run (the terse convention the CLI's list view uses
  throughout). A schedule's pin (or `implicit` when unset) shows on `uzi
  schedule get`.
  There's no CLI setter for your own default harness; that's a **Settings →
  Models** web control (see [Worker model](./worker-model.md)).
- **`run get` explains a 7-day park.** For a run parked at `limit_wait` on the
  `seven_day` window, or paused by the weekly usage reserve, `uzi run get`
  adds a `WEEKLY_LIMIT` row (the credential, its reason in plain words and what
  happens if you do nothing) and one `FIX` row per copyable fix command (`FIX_FUTURE_RUNS` for advice that only affects runs you start later).
  Both rows are absent on any other run, including 5-hour and per-model parks,
  and for the owner only. A token label that cannot be copied safely shows a
  hint to rename the token in Settings instead of a command. `--json` carries
  the same block as `weekly_limit`. Reasons, wait statements and fix commands
  are described in [Why the run did not move to another token](./run-limit-wait.md#why-the-run-did-not-move-to-another-token).
- **`version` reports two coordinates, not one.** It always prints the CLI's own
  version (the `v*` release this binary was built from). When a server URL is
  configured it additionally reports that server's build info — version, full
  source commit, build time, commit count, founding date and uptime — because "what am I
  running" and "what is deployed" are different questions and the answers drift.
  The probe is best-effort with a short timeout, so `uzi version` exits 0 with or
  without a reachable server. Under `--json` the CLI's version stays top-level
  and the server's nests under `server`, leaving existing parsers untouched;
  fields the server did not stamp are omitted rather than sent empty, so an
  absent `server.commit` means "unknown", never "empty". When the server's
  release check has read the Homebrew tap, `server.homebrew_formulas`
  (`uzi_cli`, `uzi_cli_rc`) carries each formula's tag; it is omitted when the
  check is off, has not run, or both are unknown.
- **`uzi tui` also surfaces an available update, unprompted.** Where `version`
  only tells you on request, the TUI checks at every startup and shows a modal
  when this binary is behind the latest published release — see [Startup: an
  available update](#startup-an-available-update) below.
- **No `worker create` and no `admin` writes.** Minting a worker join token
  returns a credential that reads decrypted secrets, and every admin write
  stays cookie-only — both are web UI actions by design.
- **`token` is list-only; `worker set-token` writes the worker's credential binding.**
  See [Anthropic tokens](#anthropic-tokens) below for why the split falls
  exactly there.
- **`uzi rate-limits [--provider claude|codex]`** — your own rate-limit
  meters, the terminal twin of the web sidebar meters. `--provider claude`
  (the default) lists your Anthropic tokens as `TOKEN`/`STATUS`/`5H%`/`7D%`;
  `--provider codex` lists your linked Codex accounts, one row per `(account,
  bucket)`, as `ACCOUNT`/`STATUS`/`BUCKET`/`PRIMARY`/`SECONDARY`/`RESET`. A
  window uzi has no reading for renders `—` (not `0`), so partial or unknown
  state is never confused with a genuine zero. `--json` returns the raw
  meters (`[]TokenRateLimitDTO` for claude, the nested
  `[]CodexAccountRateLimitDTO` for codex). Read-only; the cross-user view is
  `uzi admin rate-limits` below. See [Claude rate limits](rate-limits.md) and
  [Codex account limits](rate-limits.md#codex-account-limits) for what the
  numbers mean.
- **`run create --plan-file <path>` seeds the run with a plan you already
  wrote**, skipping the planning turn and the approval gate entirely — the
  worker implements it directly. Pass `-` to read the plan from stdin. See
  [Seeding a plan](./seeded-plans.md) for the full walkthrough, including the
  constraint that matters most: the plan must stand on its own, since a
  seeded run starts with no session and no memory of how it was written.
  `--exclude-agents` (below) and `--planned-commit`/`--require-base` (the
  base-commit staleness guard) are all optional and all require
  `--plan-file`; `--agent-source` sets the seeded run's roster here and also
  works without a plan file (below). An empty or oversized plan is rejected at
  create time. A run created with no `--plan-file` is unchanged.
- **`run create --agent-source own|repo` chooses this run's agents.** Without
  `--plan-file` the choice is frozen onto the run as its agent-source request,
  overriding your [per-repo default](repo-agents.md#set-a-default-for-your-runs-on-a-repo)
  for this run only; `run get` shows it as `AGENTS_REQUESTED ... (this run)`.
  It applies to implementation the same way a default does: an approval with
  no agent choice and an autopilot run implement with it, and an explicit choice
  at the plan gate still wins. A choice of `repo` also applies to planning; see
  [Planning with repo agents](repo-agents.md#planning-with-repo-agents).
  `--exclude-agents` without `--plan-file` is a usage error
  (exit 2); exclude agents at the plan gate instead. Over the API, the same
  choice is `"agent_selection": {"source": "own"|"repo"}` on
  `POST /api/repos/{id}/runs` without `plan_md`; non-empty `exclusions`
  without `plan_md` returns 400 `exclusions require a plan file or an approval`.
- **`run create --model <id>` and `--effort <level>` choose this run's model
  and reasoning effort.** Each is sent only when you pass it, verbatim, and is
  frozen onto the run, beating your Settings default for the run's lead;
  omit them and nothing changes.
  `--model` must be a single token without whitespace, and `--effort` one of
  `low`, `medium`, `high`, `xhigh` or `max`; anything else is a usage error
  (exit 2) before any request. Whether the model fits the run's harness is
  the server's call: an incompatible pair (for example a Claude alias on a
  Codex run) is refused with 422 `model_incompatible_with_harness` and the
  CLI prints the server's message, creating no run. A `--model` also opts the
  run out of the automatic harness choice; `--effort` alone does not. See
  [Worker model](worker-model.md#a-model-chosen-when-starting-a-run) and
  [Reasoning effort](worker-effort.md#a-run-level-effort). Over the API the
  same choice is optional `"model"` and `"effort"` strings on
  `POST /api/repos/{id}/runs`. `run get` shows the choice with the source
  "this run" (`--json`: `model_source` / `effort_source` `run_override`,
  `effort`).
- **`run create --provider <name|uuid>|none` chooses the credential path for
  one issue start.** Omit it for normal account source resolution. A named
  gateway picks its engine and requires your own enabled key. It cannot
  be combined with a vendor token override or a conflicting harness. Use
  `none` to resolve vendor credentials even when an account provider source
  is set. Both choices leave the account sources untouched. Inspect
  `uzi run get <id> --json` for `provider_choice` (`named` or `none` for an
  explicit choice) and the frozen `provider_id`, if bound. See
  [Model providers](./providers.md#choose-a-provider-for-one-issue-run).

  ```sh
  uzi run create --repo "$REPO_ID" --issue 42 --provider code-gw
  uzi run create --repo "$REPO_ID" --issue 43 --harness codex --provider none
  ```
- **`run create --force` re-runs an issue that already has an open MR.** By
  default, creating a run for an issue whose last completed run still owns an
  open MR is refused (a 409, exit 5) — re-running would spend budget building
  onto a branch you have not merged yet. `--force` overrides that one refusal
  so the new run is created anyway; it bypasses only the open-MR guard, and a
  run already in progress for the issue is never bypassed.
- **`run get` names the repository.** The `REPO` row shows its full path;
  `--json` and `--field repo_path` expose the same value. A repo-less run or an
  unavailable repository has an empty `repo_path` and no `REPO` row.
- **`run get` lists created proposal issues.** A scheduled prompt run adds one
  `CREATED_ISSUE` row per returned output: `Created issue #<iid>`, its sanitized
  title and a safe HTTPS URL when available; otherwise the coordinate stays
  plain text. `uzi run get <id> --json` retains the optional `created_issues`
  array of `{iid, title, web_url}`; an unsafe stored repository URL leaves
  `web_url` blank. Missing or empty results add no rows. This best-effort,
  detail-only lookup can be omitted on failure and excludes pending or unstamped
  proposals. Historical stamped results remain discoverable without rerunning,
  even after schedule deletion or output-mode changes. Source-issue fields keep
  their originating meaning, independent of created outputs or an MR. See
  [proposal output](./scheduling.md#proposal-output-mr-or-issues) for record scope
  and ordering; run lists and summaries do not carry this field.
- **`run approve` picks the subagent roster explicitly.** By default a run
  uses its own default roster: the run's frozen
  [per-repo default](repo-agents.md#set-a-default-for-your-runs-on-a-repo) when
  one was set, else the repo roster when one is detected and your templates
  otherwise. `--agent-source own|repo` overrides it
  (`own` = your template roster, `repo` = the agents the worker detected in
  the clone's `.claude/agents/` or `.codex/agents/`), and `--exclude-agents a,b`
  drops individual subagents from that source. `--exclude-agents` requires
  `--agent-source`. Detection reads one folder, never merges rosters, and prefers
  the run harness's native folder; a present preferred folder is final even if
  empty or invalid. See [Repo agents](repo-agents.md#which-folder-is-read).
  `run create` takes the same two flags (see `run create --agent-source`
  above).
- **`run get` shows the requested, planning and implemented agents.** A run that
  carries a frozen agent-source request shows `AGENTS_REQUESTED` (for example
  `repo agents (repo default)`, or `(this run)` for a source chosen at create or
  a seeded plan's source) and `PLANNED_WITH`, the agents its plan turn used (with
  the request's basis when they match it, or `—` when no plan turn was recorded,
  as on a seeded run). Once a selection is recorded `IMPLEMENTED_WITH` shows the
  roster used, with `(as requested)` or `(changed at approval)` when a request
  exists. `--json` carries `agent_source_requested`, `agent_source_requested_basis` and
  `plan_agent_source`.
- **`repo list` shows each repo's default agents.** The `DEFAULT_AGENTS` column
  reads `own`, `repo` or `unset`; `--json` carries `agent_source_default`
  (`"own"`, `"repo"` or `null`). The setting is changed on the Repos page; the
  CLI only reads it.
- **`run approve <id> --override-capabilities`** clears this run's required
  capabilities and approves even when its assigned worker cannot satisfy them.
  Use it only when the plan can proceed without those capabilities. It does not
  change the repo's capability hints or grant the worker new capabilities;
  runtime guardrails still apply. Without the flag, capability checks stay active.
- **`run revise <id> -m "<feedback>"`** steers a plan at the approval gate
  without stopping the run: the agent re-plans from your feedback and returns
  to `awaiting_approval` for another decision, where `run reject` instead ends
  the run. Use it on a run parked at the gate; it needs a non-empty message
  (`-m`/`--message`, or piped on stdin). Revisions are capped by the run's
  revision limit, and an exhausted limit — or a run that has already finished —
  is a 409 (exit 5).
  Both workers suspend the local run wall for owner revisions. See
  [Wall time for owner plan revisions](./run-health.md#wall-time-for-owner-plan-revisions)
  for server accounting and Codex deadlines.
- **When plan-revision provider retries expire**, the original plan stays at
  the gate and feedback remains pending. Use ordinary `run revise` bound with
  `--expected-gate-revision` for a new revision if the cap permits. It uses
  one revision from the cap. At the cap, use `run cancel` or source-bound
  `run reject`, then dispatch a new run for further changes. Approval and
  follow-up cannot resume the expired wait. See [plan-revision recovery](./run-recovery.md#when-plan-revision-retries-expire)
  for retry and reclaim limits.
- **`run approve|reject|revise` bind to a plan-gate revision.** Every plan
  presented at the gate has a revision number, exposed as `gate_revision`
  (readable with `uzi run get <id> --field gate_revision`). Pass
  `--expected-gate-revision <n>` to make a verdict conditional on that exact
  revision still being current — the way to say "this is the plan I read."
  For an ordinary verdict without the flag, the CLI reads the run once,
  right before sending the verdict, and sends whatever revision it finds while the run is
  `awaiting_approval`; that only proves the verdict targets the gate current
  *at that moment*, not a plan you read earlier in a separate `run get` or in
  the web UI. A mismatch — the run has since shown a newer plan, or is no
  longer at the gate — is a 409 (exit 5) that names the current revision, and
  nothing is applied. `run approve --token <label>` switches the run's
  Anthropic token before approving; if the expected-revision check then
  refuses the approve, the token switch is NOT rolled back, and the error
  says so, so you know a bare re-run of `run approve` (no `--token`) is what's
  left to do.
- **`run approve <id> --reset-milestones`** approves a changed milestone
  plan with explicit owner consent to replace the frozen milestones. Unchanged
  milestone approval preserves progress and scope. Review `uzi run get <id>`
  first: it shows frozen and candidate IDs/titles (including an explicit empty
  replacement), completed and in-progress milestones, agent attribution,
  scope/stop decisions, accepted/deferred criteria, and reset bindings.
  Use `--json` for details omitted or shortened in the human display.

  Copy the reviewed `gate_revision`, `reset_state_digest` (SHA-256 hex),
  and `completion_revision` into the required flags below. `N` is a positive
  completion revision; use literal lowercase `null` when the reviewed value
  is null. Supply a nonblank reason:

  ```sh
  uzi run get <id> --json
  uzi run approve <id> --reset-milestones --reason "Replace the milestone scope" \
    --expected-gate-revision <reviewed-gate-revision> \
    --expected-reset-state-digest <reviewed-reset-state-digest> \
    --expected-completion-revision <N|null>
  ```

  Reset does not fetch or refresh bindings for you, and cannot be combined
  with `--token`. It clears completed/in-progress milestones and agent
  attribution, scope ceiling and stop decisions, and the authority of prior
  accepted/deferred completion decisions; prior completion permits are
  invalidated. Reused milestone IDs retain no completion credit. History
  remains available, including before/after reset snapshots and the reason.

  In the web plan gate, approval of changed milestones opens a separate
  **Reset progress and approve plan** confirmation with the effects, a reason
  and an acknowledgement. Changes to the displayed snapshot invalidate the
  confirmation. Reset approval does not write a token selection. A stale
  consent refusal (409, CLI exit 5) requires reviewing the refreshed run and
  making a new explicit decision; refresh does not grant consent or retry approval.

  A `milestone_reconciliation_not_ready` refusal means request a plan revision
  so the worker can attempt a fresh published checkpoint. If revisions are
  exhausted, cancel and start a new run; retrying approval cannot create the
  missing witness. An ordinary `awaiting_input` question is not a
  completion-decision state; see `run answer` and `run decide` below.

  Deploy the API and migration `00340` before upgraded workers. The API
  advertises `milestone_reconciliation_v1`; upgraded workers attempt the gate
  checkpoint when that feature is advertised and the milestone list changes.
  An older worker cannot supply the required witness. After reset, claiming
  requires the worker protocol capability `milestone_reconciliation_claim_v1`
  for generation-stamped checkpoint, input and memory requests, and checkpoint
  restoration when reset starts a fresh transcript. This worker
  capability is distinct from the API feature above; older workers advertising
  only `credential_switch_v1` cannot claim reset runs, even with capability
  scheduling disabled or an owner capability override; a completion contract also requires
  `completion_interlock_v1`.

  `run get` returns a bounded reset-history page. Follow the
  `RECONCILIATIONS_NEXT` hint with
  `uzi run get <id> --reconciliation-before-gate-revision <n>` for entries
  strictly older than that positive revision. JSON exposes the records as
  `milestone_reconciliations` and the next cursor as
  `milestone_reconciliations_next_before_gate_revision`; omitted cursor means
  no further page. Server-shortened reasons or omitted oversized snapshots
  are marked `reason_truncated` / `details_omitted`.
  Before and after snapshots carry a fixed set of reconciliation fields
  (milestones, contract, gate and claim state), not the whole run, so plan and
  issue text do not count against the size limit; oversized milestone or
  contract values can still be omitted.
- **`run stop <id>`** gracefully winds down a run. On an **interactive**
  task run (one created with `uzi handoff --interactive`; see [Interactive
  mode](./handoff.md#interactive-mode)) the current turn
  finishes, the branch is pushed, an MR opens iff `--mr` was set at handoff,
  and (via the server's `completed` transition) `--review` fires iff it was
  requested, then the run lands `completed` with a distinct stop disposition.
  Unlike `run cancel`, which aborts mid-turn, `stop` never discards in-flight
  work. If a run finished on its worker but its outcome never reached uzi (an
  api outage held it on the worker), `run cancel` refuses with a confirmation
  error unless you pass `--discard-pending-outcome`, which cancels the run and
  throws that finished result away. On a **milestone-structured issue run** (PRD #634), `stop` instead
  sets an operator scope ceiling at the already-completed milestone count:
  the run attempts to finalize the committed slice and starts no further
  milestone. On an interlocked issue run, closing commit messages hold
  before push, including messages from earlier flights. Stop resumes into
  finalization without another lead turn; cancel and manually deliver the
  preserved work if its history needs correction. Stop does not waive gates. Use `run scope --through N`
  below instead to let the run complete through a later milestone before
  finalizing. An optional `-m`/`--message` (or piped stdin) rides along with
  the stop. A foreign or unknown run id is exit 4; a run that has already
  finished is exit 5.
- **`run scope <id> --through N`** (PRD #634) sets an operator **scope
  ceiling** on an in-flight milestone-structured issue run: the run
  completes through milestone `N` (1-based, over the approved, frozen
  milestone list), then finalizes the committed slice (pushes the branch,
  opens the MR when requested) and starts no further milestone. `N` is
  clamped to `[already-completed, total]` — an out-of-range value is
  clamped and reported, never rejected. A later `run scope` or `run stop`
  **supersedes** an earlier one: both write the same underlying ceiling, so
  `scope --through 4` then `scope --through 5` finalizes at 5, not 4. The
  applied (clamped) value and its disposition surface via `run inputs`
  below, not in `scope`'s own output, since a read-back there would race
  the worker settling it. Owner-only; valid only on a milestone-structured
  issue run (409 otherwise).
- **`run extend <id> --by <duration>`** (PRD #1189) grants a non-terminal,
  time-limited run more wall-clock time on top of its frozen budget — see
  [Giving a run more time](./run-health.md#giving-a-run-more-time). `--by`
  is required and takes a duration in Go's `time.ParseDuration` syntax
  (`2h`, `90m`, `1h30m`) plus a `d` unit (`1d` = 24h); it must resolve to at
  least 60 seconds (the server's minimum), so `0`, anything under a minute, a
  negative value, or an unparseable one is a usage error (exit 2). Valid on any non-terminal run
  of a kind the sweep can time out (issue, task, prompt, self-improve,
  mr-rework, ci-fix), including a queued or parked one. A chat or judge
  run, or an interactive task's session, has no server wall deadline, so
  extending one is a 409 (exit 5), with one exception: the worker bounds each
  follow-up of an interactive task with its wall budget and parks a follow-up
  that uses it up (`paused`, `hold_reason: budget_exhausted`), and extend adds
  the time to such a parked task and resumes it. No server deadline is
  reported for an interactive run, so none is printed.
  After a confirmed Claude planning wall park, extending an unapproved run
  starts a fresh conversation on the next claim. See
  [Claude planning at the time limit](./run-health.md#claude-planning-at-the-time-limit).
  `--by` is limited per request by the admin's maximum per extension
  (default 16h), not per run: you may extend the same run repeatedly, and
  each extension is an audited action. A request above that maximum, a
  request past the run's technical total limit (see [How much time a run
  can have in total](./run-health.md#how-much-time-a-run-can-have-in-total)),
  or an extend while an admin has turned extending off entirely, is a 409
  (exit 5) with the server's message printed verbatim (for example `+20h is
  more than the 16h maximum per extension`). On success it prints the new
  deadline and the run's total extension, e.g. `Extended <id> by 2h. 3h05m
  left, times out 17:20. Extensions on this run: 18h total (up to 16h per
  extension).` Owner-only.
- **`run pause <id> [--now|--cancel]`** (PRD #1190) parks a running run on a
  pushed checkpoint until you resume it — see [Pausing and resuming a
  run](./run-pause.md) for the full picture. The default finishes the
  milestone (or turn) already in flight, pushes a checkpoint, then parks;
  `--now` interrupts the turn and attempts to checkpoint current work before
  parking; preservation can fail or publish an older checkpoint (see the
  activity feed). `--cancel` withdraws a pending request
  and leaves the run running. `--now` and `--cancel` are mutually exclusive.
  None of the three is synchronous — the park lands on the worker's next
  report, so watch `uzi run get <id>`. Owner-only, and valid only on a
  running issue, non-interactive task, prompt or self-improve run: a chat
  run already parks between turns, an interactive task parks after every
  turn, judge/mr-rework/ci-fix runs finish on their own, and a run already
  at a gate or an involuntary park is refused too — all as a 409 (exit 5)
  naming the reason. This existing command is also the compatibility path
  when dependency parking requires an API or worker upgrade. A pending pause
  that the [weekly usage reserve](./run-pause.md#paused-by-the-weekly-usage-reserve)
  filed cannot be withdrawn with `--cancel`: that is a 409 (exit 5) pointing
  at the threshold and `run resume`. While a `PAUSE_REQUESTED` row is
  pending, a reserve request reads
  `after M<n> (weekly usage reserve)` (or `after the current step (weekly
  usage reserve)` with no frozen milestones).
- **`run resume <id>`** resumes an ordinary pause requested by the owner or
  the run's lead: it moves the run
  from `paused` back to `queued`, keeps the worker pin, and preserves the
  remaining budget (the clock stopped while paused, so resuming does not
  reset it). The claim then continues the same SDK session if that worker
  is still alive, or recovers the branch from the checkpoint and re-plans
  the remaining milestones if it's gone. If a Claude planning wall park is
  confirmed and the run has time left and no approved plan, `run resume`
  starts a fresh conversation on the next claim. See
  [Claude planning at the time limit](./run-health.md#claude-planning-at-the-time-limit).
  It also resumes an owner-held
  `recovery_wait` / `forge_unreachable` run whose retry is explicitly NULL:
  `uzi run resume <id>` queues one bounded ordinary attempt, preserving the
  saturated lifetime forge count, custody, cooldown, unrelated grants and
  remaining wall. Another exhausted clone/fetch group reholds; an exhausted
  wall may require extension first. Queued does not promise execution past
  cooldown, cordon, custody limits or capacity. Timed forge parks retry on
  their schedule; compatible APIs prevent token changes/`set-token` from
  releasing NULL holds. An old API rollback may queue one extra attempt with
  legacy terminal-cap behavior; an older worker's “retry after backoff” is
  not proof of a timer. See
  [Forge unreachable at clone](./run-recovery-wait.md#forge-unreachable-at-clone).
  Other unsupported states return 409 (exit 5).
  It posts to the same endpoint as `run resume-now` below, which
  also resumes an ordinary paused run in addition to a pool-held one.
  A `completion_blocked` hold refuses plain resume; use `run decide` or an
  eligible `run set-token` switch. Resuming a run the
  [weekly usage reserve](./run-pause.md#paused-by-the-weekly-usage-reserve)
  paused (`hold_reason: weekly_reserve`) is an explicit override: human output
  prints `Resumed <id>: queued (overrides the weekly usage reserve until the
  next weekly reset).` The line appears only when this resume lifted a reserve
  hold and the server recorded the override (`reserve_exempt_until` in
  `--json`); an ordinary resume prints `Resumed <id>: queued.`
- **`run decide <id>`** (PRD #1226/#1227) records the owner's decision on a
  run the [structural completion interlock](./run-completion-hold.md) has
  blocked — either a live completion question or a run already parked in the
  completion hold. It is **owner-scoped**: a foreign run (including from a
  read-only admin token) is hidden as a 404 (exit 4). Exactly one decision is
  required (its absence, or more than one, is a usage error, exit 2):
  - `--continue [--guidance <text>]` resumes the run past the check; the
    optional `--guidance <text>` steers it. Answered live, the run resumes in
    place with no new claim; answered after it has parked, it resumes through
    `queued` like `run resume`.
  - `--partial <ids> --reason <text>` reduces scope to the comma-separated
    milestone ids to **keep**; the rest are deferred with the required reason.
    The non-closing request lists each deferred ID, frozen title and reason
    unchecked, marked not delivered or not verified before owner closure.
    Checking a box grants no authority; refresh restores it unchecked.
  - `--accept <ids> --reason <text>` accepts the exact criterion ids as-is;
    they remain unmet in the publication warning with your required reason.
    It does not claim pending acceptance passed and is refused when all
    milestones are already done.

  `--guidance` is valid only with `--continue`, and `--reason` only with
  `--partial`/`--accept`. A partial or accept first reads the run's **current**
  contract revision and sends it, which the server fences: a stale revision
  (someone has already decided) is a 409 (exit 5), as is a run that is not
  completion-blocked. Partial and accept irreversibly change this frozen
  contract and cannot fix a commit-history publication hold. A separately
  approved milestone reconciliation reset can replace the contract and
  clear ceilings/decisions, but preserves stored non-closing intent.
  Without Stop, use continue with SHA-specific guidance for the lead to
  reword its own commits only when no offending commit (including any the
  feed only counts beyond its listed SHAs) is reachable from the run branch
  on the forge or a published checkpoint ref. Otherwise, or with Stop,
  continue cannot clear the hold: finalize restores published commits as
  ancestors. Cancel and manually deliver
  [preserved work](run-recovery.md#completion-publication-holds).
  Ordinary answers, non-closing declarations and auto-approval waive no work.
  `--json` emits the resumed run object.
- **`run answer <id>`** answers the clarifying question a run is parked on
  (`awaiting_input`) — see [Answering a
  question](./run-activity.md#answering-a-question). It reads the open
  question from the run's own feed rather than a dedicated field (no DTO
  field exists), so `run get` first to see what's actually being asked. Pass
  `-m`/`--message` once per question when the agent asked several (matched
  in order), or pipe a single answer on stdin. The answer names the question
  it answers, so one written against a question the agent has already moved
  past is rejected rather than applied to the current one, and calling it
  against a run that isn't currently parked fails outright instead of
  queuing. Answers sent in one call may total at most 40,000 characters; a
  larger set is rejected with an error and the question stays open.
  During approved, non-interactive issue implementation, use
  `uzi run answer <id> --message /park` to request a dependency pause.
  After validation and consumption, trimmed non-empty answers must each be
  exactly `/park`; a mixed batch is ordinary guidance to the lead.
  With API and worker support, prose lets the lead continue actionable work
  or call its lead-only `park_run` tool when no actionable work remains.
  Planning, subagents, interactive runs and other run kinds are excluded.
  Success is an ordinary owner-resumed pause: wall stopped, run slot freed.
  A failed publication instead asks a worker question in `awaiting_input`
  (wall wait banked, slot held), with no provider turn or park retry until
  an explicit answer and no fresh window for the shared `QUESTION_TIMEOUT_SECONDS` parked-time budget.
  An unattended run needing that decision stops with a trusted refusal.
  See [Dependency waits](./run-pause.md#waiting-on-a-dependency-during-implementation)
  for compatibility, checkpoint and retention limits.
  **The CLI's derivation is narrower than the web's**: it always answers the
  *newest* question message in the feed, where the web additionally checks
  whether a newer `answer` has already closed it. That gap is real for one
  short window — between you answering (on any surface) and the run
  reporting its next state — where the web has already hidden its composer
  but a `run answer` invoked in that window still finds a question to
  target, submits, and gets back a 409: the question it read was already
  answered. Re-run `run get` if that happens; it isn't a sign anything went
  wrong with your first answer.
- **`schedule` runs work on a clock.** A schedule starts run(s) at future
  time(s) through the *same* shared seam a manual `run create` uses, so the
  `uzi`-label gate, the forge issue fetch, active-run dedup and the usage-limit park all
  behave identically — a schedule can do nothing a manual start can't. `schedule
  create` takes exactly one **target** (`--issue <iid>` a pinned issue; `--sweep`
  every candidate issue matching the repeatable `--label` selector, defaulting to
  the `uzi` label; or `--prompt <text>` an issue-less repo→MR run) and exactly one
  **timing** (`--at <rfc3339>` fires once, or `--cron <expr>` recurring in
  `--tz`); either constraint violated is a usage error before any request.
  Repeat `--repo` to create the same schedule on **several repos at once**: a
  **client-side fan-out** of one independent create per `--repo` (each repo prints
  its own `created schedule …` line, and `--json` returns them all as an array; a
  single `--repo` is unchanged, dumping the one schedule object), and a mid-loop
  failure still reports the schedules that already landed before it exits non-zero.
  Creating on **N>1 repos** stamps the rows with one shared **display-only** group id
  (the web lists each as its own row); the rows stay fully independent
  (editing/pausing/removing one never touches a sibling), and a single-`--repo` create
  is standalone (no group). An **`--issue` target cannot span repos** (the issue
  number is repo-relative), so `--repo A --repo B ... --issue N` is a usage error
  (exit 2) before any create; `--sweep` and `--prompt` targets group freely.
  **`--provider <name|uuid>|none`** is available for `--issue` and `--sweep`.
  Omit it on create to inherit your account sources, or on edit to keep the
  saved choice. On edit, `--provider ""` restores account inheritance, while
  `--provider none` saves vendor-only mode. `schedule get` shows the saved
  choice on its `PROVIDER` row. See
  [Choosing a provider for a schedule](./scheduling.md#choosing-a-provider-for-a-schedule).

  ```sh
  uzi schedule create --repo "$REPO_ID" --sweep --label uzi --cron '0 2 * * *' --provider code-gw
  uzi schedule edit "$SCHEDULE_ID" --provider none
  uzi schedule edit "$SCHEDULE_ID" --provider ""
  ```

  **`--ci-watch`** is a fourth target, default-branch CI repair: it watches the repo's
  workflows (repeat `--workflow <key|name>` to select some; none watches every
  workflow in the listed window, the newest 100 executions, 50 on Forgejo) and `--prompt`
  optionally overrides the instruction (default: the `ci-repair` catalog body, also
  available as `schedule catalog enable ci-repair`). `--auto-approve` stays **off**
  unless passed, since CI logs can contain text from dependencies, tests or outside
  contributors. `--workflow` is rejected on other targets, and `--issue`, `--sweep`,
  `--label`, `--max-issues`, `--output` and `--guidance` are rejected with `--ci-watch`
  (exit 2). `schedule edit` takes `--workflow` (replace) or `--clear-workflows` (back to
  all), mutually exclusive; omitting both keeps the stored selector.
  Repeat `--artifact <name|glob>` to select up to 20 artifact names/globs;
  no artifact selector fetches **none**, unlike no workflow selector (watch all).
  GitHub fetches bounded UTF-8 text; GitLab and Forgejo stay logs-only (M2
  deferred). `schedule edit --artifact` replaces the artifact selectors;
  `--clear-artifacts` clears them without changing workflows. Those flags
  are mutually exclusive and valid only for `ci_watch`, on default and
  user-created schedules alike; omitting both preserves artifacts.
  API edits likewise preserve an omitted `ci_artifacts`; `null` or `[]`
  clears it. `schedule get` shows `Artifacts: none` or the saved selectors.
  See [Artifact repair evidence](./scheduling.md#artifact-repair-evidence) for
  selector validation, exact-execution provenance, limits, logs-only fallbacks,
  retention and pending M1 acceptance.
  `schedule get` shows the watched workflows, each workflow's episode state
  (state or halted reason, attempts, run ids), the auto-approve note, and `next cursor: <c>` when more
  pages exist; `schedule get <id> --episodes-cursor <c>` prints the next page
  (`--json` prints it with `next_cursor`).
  For issue, sweep and ordinary prompt targets, `--auto-approve` defaults
  **on** (an off-hours run should proceed past the plan gate); pass `--auto-approve=false` to keep the gate. **To start an
  auto-approved run on one issue now**, use a disabled one-shot schedule:
  `run create` has no auto-approve flag, since auto-approval is reserved for
  unattended paths. Run `schedule create --repo <id> --issue <iid> --at <any
  future time> --enabled=false`, then `schedule run-now <schedule-id>`, then
  `schedule delete <schedule-id>`. `run-now` fires a disabled schedule and
  never consumes a one-shot; an enabled one-shot remains scheduled at `--at`
  and may start another run. The run takes the same auto-approve path as a
  sweep, Plan cross-check included. `--wait-on-limit` also
  defaults **on** for a new schedule — a fired run parks until the Anthropic
  usage window reopens instead of failing — and this now takes effect even on
  the common auto-approve path (a schedule's own setting used to be silently
  ignored there); pass `--wait-on-limit=false` to fail on limit instead. A
  `--sweep` target defaults `--max-issues 10`, the cap on issues started per
  fire, oldest issue first (must be positive; `0` or negative is rejected);
  raise it with `--max-issues <n>`, or drop the cap entirely with
  `schedule edit <schedule-id> --clear-max-issues` (same pattern for
  `--clear-guidance`) — both are nullable fields, and clearing one from the
  CLI no longer requires the web modal; `create` itself still defaults
  `--max-issues 10`. For a `--sweep` target, `create` first checks each target
  repo's forge for the explicitly-named `--label` selectors and prints a
  `WARNING` (to stderr) for any that is missing — the schedule is still created,
  but the sweep will not match until the label exists; pass
  `--create-missing-labels` to create them on the forge first (an empty
  `--label`, which defaults server-side to the `uzi` label, is not checked). The
  guardrail is **purely advisory and never blocks the create — not even on its own
  forge errors**: a failed label check or a failed label create (with
  `--create-missing-labels`) prints a `WARNING` and proceeds, so a transient forge
  outage (expired token, rate limit, forge unreachable) cannot abort a create.
  `--guidance <text>` attaches
  optional owner steering ("always add a failing test first") to an `--issue`
  or `--sweep` target only (a `--prompt` target rejects it, since a prompt
  already carries its own text), injected into the run instruction as a
  section separate from the issue body; it does not change which issues are
  eligible to run, is capped at 8 KiB, and is truncated — never dropped — if a
  large issue body plus guidance would otherwise push the composed instruction
  over its size limit. `--output mr|issues` sets a **prompt-target** schedule's
  proposal output mode and is valid only with `--prompt` (an `--issue`/`--sweep`
  target rejects it, exit 2): `mr` writes an idea file and opens an
  MR, `issues` files the proposal as a `proposal::<slug>`-labelled forge issue
  server-side (never sweep-eligible until a human promotes it). It is three-way,
  like `--model`: omit it to inherit the job/catalog default, `--output issues`
  (or `mr`) to set it, and `--output ""` on `edit` to clear it back to inherit.
  Without catalog output, the fallback is `mr`; feature bingo and refactor
  scout ship with `issues`. Stored `mr`/`issues` modes remain in effect; an
  existing NULL mode inherits the new catalog value on its next fire, without
  migrating the row. Reset adopts the current catalog baseline (`issues` for
  those two jobs). Use `--output mr` for their idea-file and MR delivery.
  `--model <alias|id>` (valid on every target) pins the
  model a fired run uses; add `--apply-model-to-agents` (default off) to also
  apply that model to every subagent, overriding each agent's own model pin.
  Both `--max-issues` and `--wait-on-limit`'s new default
  apply at create time only — existing schedules keep their stored values.
  `schedule list`/`get` read them, `edit <schedule-id>` changes a schedule's
  mutable config in place — retime with `--cron`/`--at`, adjust `--tz`, or,
  scoped to the existing target, `--prompt`/`--label`/`--guidance`
  (`--clear-guidance`)/`--max-issues` (`--clear-max-issues`)/`--auto-approve`/
  `--wait-on-limit`/`--apply-model-to-agents` (toggle the subagent model
  override) — without churning the id or
  run history the way delete-and-recreate would; `edit` now accepts
  `--model <alias|id>` to change the run model in place, valid on every
  target and origin (an empty string clears it back to your worker model for
  the schedule's harness), and it preserves the stored `--model` and `--apply-model-to-agents`
  across a partial edit that does not pass those flags — a plain retime no
  longer wipes the stored model. On a **default-origin** schedule only
  the catalog-editable fields (`--cron`, `--tz`, `--auto-approve`,
  `--wait-on-limit`, `--max-issues`, `--clear-max-issues`, `--model`,
  `--apply-model-to-agents`) may be edited — no clone needed — plus
  `--guidance`/`--clear-guidance` on a **prompt-target or sweep-target default**
  (owner steering is editable there — a partial edit restates the stored guidance
  so it is not wiped; on a sweep default the guidance is an **overlay** composed
  onto the read-only baked catalog guidance at fire time); a **Reset** restores
  `--apply-model-to-agents` to its catalog baseline of `false` alongside the
  other catalog fields. The catalog-owned fields (`--prompt`, `--label`,
  `--repo`, `--at`, and `--guidance` on an issue default) still require
  `uzi schedule clone` first — the subagent-model toggle is not among them.
  Changing a sweep schedule's `--label`
  selector runs the same advisory sweep-label guardrail as `create`/`catalog
  enable`: it `WARNING`s (to stderr) on any newly-set label missing on the
  schedule's repo, or creates it first with `--create-missing-labels`, and never
  blocks the edit (an edit that does not touch `--label` runs no guardrail). Any field you omit keeps its
  stored value. A provider-only edit preserves the schedule's status and pending
  fire time. Other edits can revive a terminal schedule. A recurring schedule
  resumes at its next fire, and a fired one-shot needs a future `--at`. A paused
  schedule stays paused after editing. The `pause` and `resume` commands change
  whether it fires without
  deleting, `run-now` fires one immediately without disturbing its cadence,
  and `delete` removes it (run history is preserved). Once a schedule has fired,
  `schedule get` also prints a **Last fire** block below the config: a summary
  line (`fired <time> · matched N · started M · skipped K`), one line per started
  run (`#<iid> → run <run-id>  <title>`, or a `prompt` marker for a prompt
  schedule), one line per skipped candidate with a human reason label
  (`not eligible`, `already running`, `description too large`, `fetch
  failed` — the raw wire reason for anything newer), and, when a capped fire
  reached nobody, a hint that newer eligible issues weren't reached because the candidates
  ahead of them were skipped (it no longer suggests raising `--max-issues`:
  the fix is to clear those skips, and a higher cap also raises how many runs
  one fire can start). A label sweep also prints how many open issues
  match its selector but aren't eligible (`ineligible_matched`), when known.
  After it, a **Recent fires** block lists the schedule's
  last 10 scheduled fires that started or skipped something, newest first
  (nothing is printed when there are none): each entry is a summary line
  (`<RFC 3339 UTC stamp> · started N · skipped M`), then one line per started
  issue (`#<iid> → run <run-id>  <title>`, or a `prompt` marker for a prompt
  schedule), then one line per skipped issue with its human reason label and
  title.
  A never-fired schedule reads `Last fire: never fired`, and `--json` carries
  the same detail under `.last_fire` and the list under `.recent_fires` (including `.last_fire.ineligible_matched`
  when present — absent means unknown, not zero). `run-now` prints the
  matching per-candidate breakdown inline — a `Started N run(s)` header with
  the created run id(s), a line per started run, then an `Examined N
  candidate(s), skipped K:` tally with a reason label per skip (`add the
  configured uzi label or assign the issue to uzi` for `not eligible`, with no
  `--max-issues` hint), and the same `ineligible_matched` line when a label
  sweep reports it — or `no run started from <id>: no eligible candidates`
  when the selector matched only ineligible issues, or the plain `no run
  started from <id> (a matching run may already be active)` when a benign
  dedup fired none; `--json` dumps the raw response (`created`, `run_ids`,
  `matched`, `capped`, `started`, `skips`, and `ineligible_matched` when
  known).
- **`schedule pause-all` / `resume-all` / `pause-status`** work on **every
  schedule you own, on every repo** — a user-level kill switch, distinct
  from the per-schedule `pause <id>`/`resume <id>` above, which toggles one
  row. `pause-all` requires `--until <when>`, so a bare `pause-all` is a
  usage error (exit 2) rather than silently meaning forever; `--until`
  accepts an RFC3339 timestamp, a Go duration (`24h`), `tomorrow[ HH:MM]`
  (bare `tomorrow` defaults to `09:00`), a weekday name (`monday`, `Mon`)
  `[ HH:MM]` defaulting to `09:00` and resolving to its next occurrence, or
  `never` for an indefinite pause — every relative form is resolved
  **client-side, in your local timezone**, and sent to the server as a
  plain RFC3339 stamp (or `null` for `never`). While paused, no schedule you
  own fires unattended on any repo: a recurring schedule due in the meantime
  records a benign `schedules_paused` skip and its cadence still advances,
  a one-time schedule waits and fires once the pause lifts, `run-now` still
  bypasses the switch, and no per-schedule `pause <id>`/`resume <id>` state
  is ever touched — `resume-all` (or an auto-resume `--until`) restores the
  exact set of schedules that were on before. `pause-status` prints the
  current state (paused, and until when, or not paused); `schedule list`'s
  `NEXT` column reads `paused (all)` (with the resume stamp, if any) for
  every row that would otherwise fire while a pause-all is active; a row
  whose own switch is off keeps `—`. `--json` works on all three,
  returning the same `{paused, until}` shape. See [Pausing everything at
  once](./scheduling.md#pausing-everything-at-once) for the full behaviour.
- **Default scheduled jobs (`schedule catalog`).** uzi ships a small catalog of
  builtin default schedules (docs hygiene, bug triage, a planned-work sweep, and
  so on). `schedule catalog list` shows them as a table (`SLUG`, `TARGET`, `CRON`,
  `ENABLED`, `NAME`) where `ENABLED` counts how many of your repos already run each
  default; `--json` adds the full per-repo enablement state. `schedule catalog
  enable <slug> --repo <id>` enables a default (by its `SLUG`) on a repo; repeat
  `--repo` to enable it on **several repos at once**. Multi-repo enablement is a
  **client-side fan-out** — the CLI issues one idempotent per-repo enable call per
  `--repo`, so a partial retry is safe and a repo already running the default is
  reported as `already enabled` rather than duplicated. Each repo prints its
  created/`already enabled` result with the backing schedule id; `--json` returns
  the per-repo results. For a **sweep** default (one that selects issues by a
  label), the enable first checks each target repo's forge for the selector label
  and prints a `WARNING` (to stderr) naming any that is missing — the schedule is
  still created, but the sweep will not match until the label exists. Pass
  `--create-missing-labels` to create the missing labels on each repo's forge
  first, then enable. The guardrail is **purely advisory and never blocks the
  enable either way — not even on its own forge errors**: a failed label check or
  create prints a `WARNING` and proceeds, so a transient forge outage cannot abort
  an enable (which otherwise reads nothing from the forge, computing the next fire
  from the catalog cron).
- **`schedule list`** prints `ID`, `TARGET`, `SOURCE`, `REPO`, `WHEN`, `NEXT`,
  `ON` and `HARNESS`. `SOURCE` is the catalog slug for a default schedule and
  `custom` for one you authored; `--json` carries the same facts as `origin`
  and `catalog_slug`.
- **`schedule reset <id>`** restores a **default** schedule's edited fields —
  cron, timezone, model, auto-approve, wait-on-limit, max issues and output
  mode — to the builtin catalog values, sets `apply-model-to-agents` back to
  `false`, and clears MR rework, guidance, the harness pin and the credential
  override back to inherit. It clears the customized flag and re-activates the
  schedule on its catalog cadence (a parked schedule fires again; a paused one
  stays paused). The catalog-owned prompt and labels are untouched. Only a
  default-origin schedule can be reset; a user-origin one is a `409`.
- **`schedule clone <id> [--repo <id>]`** copies a schedule into a new, fully
  editable schedule you own. Cloning a **default** schedule lifts its catalog
  prompt lock — the baked prompt (or a sweep's labels and guidance) is copied into
  the new row, which becomes an ordinary user schedule you can edit. Pass `--repo`
  to clone into a **different** repo you own (the replication path); omit it to
  clone into the source schedule's own repo.
- **`schedule add-repo <id> --repo <id>`** replicates an existing schedule you own
  onto **another** repo you own as a new **grouped sibling** — the new row is an
  independent, fully-editable copy of the source's current config, and both the source
  and the new row carry one shared **display-only** group id (the web Schedules tab
  renders siblings as independent rows —
  the CLI twin of the web "Add to another repo" action). `--repo` is
  required (the target repo id from `uzi repo list`). Only a **user** schedule can be
  added onto; a foreign source or target repo is a `404`. An **issue-target schedule
  cannot be added onto** (the issue number is repo-relative); that is a `422`, so use a
  fresh create against the other repo's own issue instead. If the schedule already has a
  sibling on that repo this is a clean **no-op** (exit 0). `--json` dumps the new
  sibling object.
- **`review show <id>`** (formerly `run review <id>`, still around as a
  hidden, deprecated alias) prints the judge's verdict, summary,
  recommendations, and triage tally for a run — see
  [Run judge](./judge.md#reading-a-review-from-the-cli) for the full `--json`
  contract. A run whose judge was skipped for a credential reason prints
  `Judge skipped <date>: <reason>` (for example `Judge skipped 2026-11-12:
  Codex had no usable credential.`) instead of "not judged", and `--json`
  keeps the `skip` object. The rest of the `review` group (`backlog`/`resolve`/`dismiss`/
  `undo`/`stats`, plus `file` to turn a recommendation into a forge issue)
  triages recommendations, per run or across all of them — see
  [Reviewing and triaging from the CLI](#reviewing-and-triaging-from-the-cli)
  below. There's still no `rejudge` verb: re-running the judge spends the
  owner's Anthropic budget and stays a web action.
- **`run inputs <id>`** lists the steer queue — a table of `kind` / `body` /
  `state` / `age`, newest first — same states as the web pane, see [Run
  activity pane](./run-activity.md#steer-queue). `--json` prints the raw DTO
  instead. The `KIND` column distinguishes a follow-up from an operator
  **scope directive** (PRD #634, `uzi run stop`/`run scope` on a
  milestone-structured issue run): a follow-up's `STATE` is a receipt state
  (`queued`, `received`, `routed`, `included in a prompt`, or `not delivered` /
  `not confirmed (run finished)` once the run ends); a scope directive's `STATE` is its
  **disposition** instead — `active (scope ceiling set)` while pending,
  `applied (finalized at the ceiling)`, `declined (not acted on)`, or
  `superseded (a later directive replaced it)` — because a scope row is
  never consumed; its state *is* the disposition. **Chat caveat**: a chat
  run seeds every turn as a follow-up row, so `run inputs` against a chat
  run lists the whole conversation, not just steering messages; an issue or
  CI-fix run's queue starts empty and only ever holds what you actually sent
  mid-run. Owner-only; another user's run is a 404 unless
  [admin run debug](#admin-run-debug-reading-other-users-runs) applies (a foreign chat run still 404s).
- **`run fetches <id>`** prints a research run's source log
  ([PRD #1906](../prds/done/1906-official-sources-web-research.md)): one row per web
  fetch the run attempted, oldest first, with `STARTED`, `VERDICT` (`allowed` or
  `refused`), `REASON`, `HTTP` status, `BYTES`, `CONTENT TYPE`, `URL` and
  `FINAL URL` (after redirects). The command follows every page of the log; a read taken while the run is still fetching can miss a row that commits late.
  Owner-only: another user's run reads as not found (exit 4) unless
  [admin run debug](#admin-run-debug-reading-other-users-runs) applies, and a run that
  never fetched, which is every run not bound to a site list, shows
  no rows. URLs are cut in the table; `--json` prints them whole with each file's
  sha256. The text cells are site- or agent-controlled and are printed with
  control characters stripped. See [Isolated research
  lane](isolated-research-lane.md#reading-the-source-log).
- **`run expedite <id>`** bumps a **queued** run to the front of the claim
  queue, so a worker picks it up ahead of the rest. It only matters before a
  run is claimed — ordering is fixed once a worker takes it — so a non-queued
  run is a conflict (exit 5) and a foreign/unknown run is not found (exit 4).
  `--clear` undoes the bump: it removes the manual override and returns the run
  to its kind default priority (it does **not** demote it below normal). It
  prints the updated run; `--json` emits the run object, whose `priority` reads
  `expedited` after a bump.
  Expedite also orders new ephemeral worker provisioning by priority within
  each eligible trigger class. Class precedence stays **isolated lane → capability
  gap → saturation**, regardless of priority. Saturation debounce, placement
  eligibility and per-user caps still apply; expedite does not guarantee global
  priority precedence or immediate provisioning.
- **`run rework <id>`** starts ONE on-demand MR-rework cycle on a **completed**
  run whose MR is open, past the automatic cap — the way to rework an MR after the
  automatic watcher has stopped. It skips the cap, the quiet-period debounce, the
  head-SHA staleness check and the green-pipeline gate, but keeps the branch guard,
  the one-active-rework guard, the admin kill-switch, the owner token and the open-MR
  requirement; the cycle does **not** count against the automatic cap. A
  foreign/unknown run is not found (exit 4) and a refusal (disabled, not reworkable,
  already running, or nothing new to rework) is a conflict (exit 5). `-m`/`--message`
  carries optional guidance (or pipe it on stdin); an empty guidance is a valid
  trigger as long as there is a new review comment. It prints the created `mr_rework`
  run; `--json` emits the `{"run": ...}` envelope, like `run create`.
- **`run ci-autofix <id>`** sets the per-run override for **automatic** CI fixes
  on the run's branch. It is tri-state: `--enabled` (the default for a bare
  call) turns them on, `--enabled=false` turns them off, and `--clear` returns
  the run to inherit (your account default). `--clear` with `--enabled` is a
  usage error (exit 2) and sends nothing; a foreign or unknown run is not found
  (exit 4). It is editable on a completed run. The override that counts is the
  one on the branch's **selected run**: the newest non-cancelled issue,
  `ci_fix`, prompt or self-improve run that has an MR. A `ci_fix` repair run
  that ends (completed or failed) with a branch and MR becomes the selected
  run, as the newest qualifying run, and carries the value it inherited, so
  re-enabling after a repair means editing that repair run; the command prints
  the governing run when it is another of your runs. A new issue run taking over the
  same `agent/issue-N` branch starts from its own default, and `mr_rework`
  runs, and prompt or self-improve runs on their own run-ID branches, do not
  displace the selection. CI fixes already in flight keep the value they copied
  at creation: the command lists your own in-flight fixes so you can cancel
  them or set the value on them too. The admin gate always wins, and manual
  Fix CI (`uzi ci fix`) is never blocked by this setting. The override does not
  expire, so re-enable it when you are done. It prints the updated run
  (`uzi run get` shows the same state in its `CI_AUTOFIX` row) followed by the
  governing-run and in-flight notes when they apply; `--json` emits the full
  `{"run": ..., "ci_autofix_governing_run_id": ..., "ci_autofix_inflight_fix_run_ids": [...]}`
  envelope. See [Automatic CI fixes](./ci-autofix.md#per-run-override).
- **`run plan <run-id>` prints the latest plan Markdown verbatim.** Use
  `uzi run plan <run-id> [--version N] [--diff] [--json]` regardless of run
  status, including after approval or once the run has finished. For reading
  the saved full text in the web run page, see
  [Reading the full plan after the gate](./run-activity.md#reading-the-full-plan-after-the-gate).
  It appends no newline and does no terminal rendering or sanitation, even on a
  TTY. `--version N` selects the Nth `plan` message in ascending `seq`
  order, starting at 1. An integer outside `1..K` is a usage error
  (`ExitUsage`, exit 2): `run has K plan version(s)`. A run with no plan
  is not found (`ExitNotFound`, exit 4): `run has no plan`.
  These version numbers count feed plans; they are not the approval
  `gate_revision`. This read-only command changes no gate decisions; use
  `--expected-gate-revision` on a verdict as described above.

  **`--diff` compares a feedback revision with its immediate predecessor.**
  For selected plan P, only the immediately preceding plan Q can be the
  base, and at least one `plan_feedback` F must satisfy
  `Q.seq < F.seq < P.seq`. Human and automatic feedback both qualify.
  There is no backtracking to an older plan: a re-presentation without
  intervening feedback has no base. Pending feedback after P creates no
  new base and does not change an existing one. After two feedback rounds,
  v3 compares with v2, not v1; selecting an earlier version uses only that
  version's adjacent feedback interval.

  The unified text diff has `--- vB` / `+++ vN` headers and
  `@@ -start,count +start,count @@` hunks with up to three context lines
  on each side. Comparison normalizes only trailing CR/LF characters;
  meaningful spaces and interior text (including interior CR) are preserved.

  - No base: stdout is the original plan, stderr says
    `no revision base (no feedback preceded this version)`, exit 0.
  - Identical after stripping trailing CR/LF: stdout is an empty diff,
    stderr says
    `This revision is identical to v{B}. Your requested changes were not applied.`,
    exit 0.
  - Either original side exceeds `200 * 1024` UTF-8 bytes: `--diff`
    returns `ExitUsage` (exit 2), with empty stdout and
    `plan too large to compare (limit 200 KiB)` through the standard CLI
    error report on stderr. This cap also applies without a base;
    without `--diff`, oversized plans print normally.

  **`--json` emits one object** with `version`, `base_version` (number
  or `null`), `plan_md`, `diff` (string or `null`) and
  `identical_after_feedback` (boolean). `plan_md` preserves the original
  Markdown string. Base and identical status are derived even without
  `--diff`; `diff` is `null` unless `--diff` has a base, and `""`
  for an identical comparison. With `--json --diff` and no base, stdout
  contains only the object with `diff: null`; the no-base note remains
  on stderr. Comparison notes and warnings never enter JSON stdout.

  For a run `r` whose v1 is `alpha\nold\nomega\n`, followed by feedback
  and v2 `alpha\nnew\nomega\n`:

  ```sh
  uzi run plan r                 # latest (v2)
  uzi run plan r --version 1     # original (v1)
  ```

  Latest stdout (the stored string ends with a newline):

  ```text
  alpha
  new
  omega
  ```

  `uzi run plan r --version 2 --diff` prints:

  ```diff
  --- v1
  +++ v2
  @@ -1,3 +1,3 @@
   alpha
  -old
  +new
   omega
  ```

  `uzi run plan r --version 2 --diff --json` prints:

  ```json
  {"version":2,"base_version":1,"plan_md":"alpha\nnew\nomega\n","diff":"--- v1\n+++ v2\n@@ -1,3 +1,3 @@\n alpha\n-old\n+new\n omega\n","identical_after_feedback":false}
  ```

  In the web plan panel, **Show changes since vB** starts collapsed and
  reveals line changes with added/removed counts. It uses the same feedback
  base rule, but comparison is offered only when the newest feed plan text
  exactly matches the displayed `run.plan_md`. Either side over 200 KiB
  shows **Plan too large to compare**; an identical revision shows the
  warning even while changes are collapsed.
- **A message's content is under `payload`, not `body` or `content`.** Each
  `--json` line carries the text under `payload` (raw per-kind JSON); there is no
  `body`/`content` field, so reading either returns empty — indistinguishable from
  a message that genuinely has no content. Read `payload`.
- **`run logs <id>` names the invocation, not just the role.** The actor
  column reads `role[/<short id>][ · <task label>]`, so two `coder`
  subagents running in parallel are distinguishable instead of being two
  identical `coder` rows:

  ```
  #12   tool_use         coder/3v6ptu · API wiring          {"name":"Edit"}
  #13   tool_use         coder/2k9xqf · web gate UX         {"name":"Write"}
  #14   text             lead                               {"text":"delegating"}
  ```

  The short id is the **last** 6 characters of the invocation id, not the
  first — these ids share a constant prefix, so a leading slice would render
  every instance identically. A message with no invocation (the lead's own
  turns, infra frames, and anything from before this shipped) prints the bare
  role, with no `/id` and no `· label` — note the actor column itself is
  wider than it used to be, so the payload column of *every* line has moved.
  The cell is capped and the label truncated so the payload column stays
  aligned (single-width characters — a CJK label still occupies two terminal
  columns per rune, which this tool does not model).

  `--json` carries the stored invocation id and label in full, with no
  CLI-side truncation — but note the **server caps the label at 80 runes on
  write, and appends no ellipsis**, so a longer label was already shortened
  before the CLI ever saw it, with nothing in the value marking the cut. Both
  fields are always present in `--json`, `null` when absent:

  ```jsonc
  {"seq":12,"kind":"tool_use","agent":"coder",
   "agent_instance":"toolu_01AAAAAAAAAAAAAAAA3v6ptu","agent_label":"API wiring", ...}
  ```

  These two keys are the same per-invocation attribution the web pane draws
  its lanes from — see
  [Run activity pane](./run-activity.md#lanes-one-per-actor-not-one-per-turn).
- **`run logs` pages a large history transparently, and is all-or-nothing.**
  The server gzips the messages response and the CLI fetches it internally in
  bounded pages, reassembling them before printing anything — you never see a
  page boundary and never need to discover a run is large and resume manually
  with `--after` (that flag still works; it just sets the *starting* sequence,
  not a page). If any page fetch fails, a one-shot `run logs` prints
  **nothing** and exits non-zero rather than emitting a partial log (this
  whole-or-nothing guarantee is per fetch; under `--follow`, batches already
  streamed by earlier polls stay printed, but a failed poll still exits the
  session non-zero). Either way, **empty stdout only means "no messages" when
  the exit code is 0**; a non-zero exit means the fetch failed and stdout is
  not a reliable (or complete) transcript. A `--json` consumer should gate on
  the exit code before parsing NDJSON, not infer "empty run" from empty output
  alone.
- **`run logs --tail N` prints only the newest N messages** (in ascending
  sequence order), fetched in one request rather than the full-history walk.
  Combine it with `--follow` to tail-then-follow: the newest N are printed and
  then polling continues from the highest sequence just printed. `--tail` is
  mutually exclusive with `--after` (one selects a window, the other a starting
  point) — combining them is a usage error (exit 2).
- **`admin` needs an admin-scoped token.** A default (`uzc_`) token gets
  exit 3 with an actionable message; mint an `admin_ro` (`uza_`) token in
  Settings → Access to use it. `uzi whoami` over a `uzc_` token reports
  `is_admin: false` even for an admin — that's the credential's own
  authority, not your résumé.
- **`admin rate-limits` also takes `--provider claude|codex`** (default
  `claude`, so an existing invocation is byte-for-byte unchanged):
  `claude` is the existing per-user Anthropic view
  (`EMAIL`/`VAULT`/`TOKEN`/`STATUS`/`5H%`/`7D%`); `codex` is the per-user
  Codex view grouped by user, one row per `(account, bucket)`
  (`EMAIL`/`VAULT`/`ACCOUNT`/`STATUS`/`BUCKET`/`PRIMARY`/`SECONDARY`/`RESET`),
  with a no-reading window shown as `—`. Both providers show `VAULT` as `off`
  for unprotected users, otherwise `locked` or `unlocked`; a missing mode from an
  older server retains the existing lock-state display. `--json` returns the raw
  `[]CodexAdminRateLimitRowDTO` for codex, unchanged for claude.
- **`admin cli-tokens` is the factory-wide standing-credential inventory** —
  every CLI token, whoever owns it, with `OWNER`, `PREFIX`, `NAME`, `SCOPE`,
  `STATE`, `USED` (last-use, capped to once a minute) and `EXPIRES` (blank
  means never — the webui-minted `uzc_` the agent/CI path depends on). It
  never prints a token value or its hash: the value isn't stored anywhere
  after mint, and the hash is excluded by the query's own column projection,
  so it's absent from the Go type this reads, not merely dropped at render
  time. It **does** carry the same `last_used_ip` a user sees for their own
  tokens — factory-wide, so an `admin_ro` holder can see every user's source
  IPs. That's the deliberate point of `admin_ro` being a factory-wide read,
  not an oversight, but worth knowing before you mint or hand out one of
  these tokens. Read-only: there's no admin revoke here, the same write/read
  split as every other `admin` verb.
- **`admin products` lists the external products registered for product
  tokens** (PRD #1907), soft-deleted ones included, with `NAME`, `ID`,
  `STATE` (`enabled`, `disabled` or `deleted`), `ACTIVE_TOKENS`, `CONNECTIONS`,
  `JOB_TYPES`, `CLIENT`, `SCOPES`, `CREATED` and `DESCRIPTION`.
  `ID` is the product's OAuth `client_id`. `ACTIVE_TOKENS` counts manual product
  tokens neither revoked nor expired; the access tokens of OAuth connections
  are not counted. `CONNECTIONS` counts live OAuth connections.
  A disabled or deleted product's tokens and connections are refused on `/api/v1`, and a deleted product can never be
  re-enabled. Read-only: registering, editing, deleting a product and
  revoking one of its tokens are browser-only admin actions.
  `admin products skills <product>` (a product's name or id) shows one
  product's skill set read-only (PRD #1909): the source config (repo URL, ref,
  whether a clone token is set, never its value, and whether the instance has
  product skills enabled), the applied set (commit sha, when, skill names) and
  any staged snapshot waiting for approval with its diff and the skills the
  sync dropped and why. It works with a `uza_` token, like the rest of
  `uzi admin`; setting the source, syncing and approving stay browser-only. See
  [Product skills](./skills.md#product-skills).
  `admin products egress-profiles <product>` lists, read-only, the [site
  lists](egress-profiles.md) an admin has allowed that product's tokens to name
  on job create (PRD #1976): `NAME`, `ALLOWED` (when) and `DESCRIPTION`. It
  works with a `uza_` token; allowing and removing a list are browser-only
  admin actions on **Admin → Products**. See [Product
  tokens](product-tokens.md#site-lists-for-jobs).
  `admin products connections <product>` lists, read-only, the users who have
  connected that product through OAuth (PRD #1910): `USER`, `SCOPES`,
  `CONNECTED`, `LAST USED` and the connection `ID`. A connection is listed while
  it is live, whatever the state of its access tokens. `--json` prints
  `{"connections": [...], "truncated": bool}`; `truncated` is true when the
  server cut the list at its 1000-row cap. It works with a `uza_` token;
  revoking a connection is a browser-only admin action on **Admin → Products**.
  See [Connect a product](connect-a-product.md).
- **`admin guardrail-impact` is a live pre-flight count** (PRD #66) — how many
  enabled repos, factory-wide, the push/merge guardrail would refuse right now
  (the bot can push or merge to the default branch). It **persists nothing**: it
  re-checks the forge on each call rather than reading the stored privilege
  report, so it reflects the forge as it is now, not as of the last sweep. The
  table has `PATH`, `BLOCKED`, `UNEVALUABLE`, and a summary line
  `enabled=… blocked=… unevaluable=…`. `UNEVALUABLE` is counted apart from
  `BLOCKED` and is **not** safe: a forge error or a repo with no default branch
  means uzi could not tell — read it as unknown, never as zero affected.
- **`admin blocked-repos` is the cross-user allow/deny list** (PRD #66 D8) — every
  user's repos the guardrail refuses right now, plus any an admin has explicitly
  allowed. Unlike `guardrail-impact` it reads the **stored** privilege report
  (cheap, no forge call), so a repo whose connection was never checked
  (`UZI_PRIVILEGE_CHECK_INTERVAL=0`) is **invisible** here: a `note:` line then
  warns and the JSON `checks_unknown` is true, so an empty list means "unknown",
  not "none blocked". The table has `OWNER`, `PATH`, `BLOCKED`, `ALLOWED BY`
  (the admin who allowed it, or `—`). Allowing/revoking is done from the web UI.
- **`admin review-bots` lists the trusted review-bot allowlist** (#2347) — the
  `mr_review_trusted_bots` instance setting: bots (a forge base URL plus the
  bot's numeric forge user id) whose MR review comments the
  [MR rework](./mr-review-watcher.md#trusted-review-bots) lane may ingest although
  they are not repo collaborators. It is **read-only by design**: edit the list
  from **Admin → Instance → Trusted review bots** in the web UI or through the cookie-only
  `PUT /api/admin/settings`. The table has `BASE URL`, `FORGE USER ID` and
  `STATUS` (`ok`, or `malformed` when the entry is not parseable as
  `<url>#<id>`; the CLI is lenient, so an entry the server skips can still show
  `ok`); an empty list prints a line saying third-party bots' comments are
  withheld. `--json` returns `{source, entries[]}`, each entry with
  `base_url`, `forge_user_id` (a string), `raw` and `malformed`. Fields other
  than `malformed` are omitted when empty: `ok` entries omit `raw`, malformed
  entries omit `base_url` and `forge_user_id`, and `source` may be absent.
- **`admin health` is the instance health document** (PRD #1484) — a closed registry
  of checks over what uzi knows about itself (worker rolls, queue and capacity, the
  controller report, background loops, the database, integrations, housekeeping), with an
  overall verdict and a per-severity tally. By default it prints only the checks needing
  attention (everything that is not `ok` and not `na`) as
  `SEVERITY CHECK SINCE SUMMARY`, then overall status,
  `blocking: true/false (instance-wide)` and the tally. The server's blocking flag
  means an instance-scoped check is danger; owner-only danger remains visible and still exits 8.
  `--all` lists every check. `--json` emits the endpoint's document unchanged.
  See [admin health](admin-health.md#severity) for scope and banner/episode routing.
  **Its exit code is a probe
  contract:** 0 unless the overall status is `danger`, then **8**; `--strict` also exits
  8 on `warn` or `unknown`. Exit 8 is a **success-path** exit — the HTTP call returned
  200 carrying an unhealthy verdict — so the full report prints first, and a transport or
  auth failure keeps its own code (3 for a 401, 6 for a 5xx or unreachable server). That
  lets a cron probe (`uzi admin health --strict` with a `uza_` token) tell "unhealthy"
  (8) from "could not ask" (3/6). `admin workers` gained the matching roll health per
  worker (`VERSION`, `UPGRADE`, `BLOCKING`), cross-user, so an admin sees which owner's
  fleet is stuck rolling and why. Read-only, `uza_`-token, same ceiling as every other
  `admin` verb — the banner snooze stays cookie-only in the web UI.
- **`admin agent-source get | status`** (PRD #602, update fields PRD #702
  M4) reads the [agent source](agent-source.md) config and sync status:
  `get` shows the repo URL, ref, folder (the repo-relative subfolder role
  files are read from, default `.claude/agents`), enabled flag, interval,
  and whether a credential is set (never its value); `status` shows the
  last sync/apply time and commit, the staged snapshot's counts, whether a
  snapshot is pending review, and the derived update signal —
  `update_available`, plus `latest_ref` and `update_checked_at` once a
  check has run. Those three are computed server-side from the last automatic
  or manual discovery result and the live config; the CLI itself does no egress
  to produce them. Read-only, same as every other `admin` verb here —
  setting up the source, and triggering **Sync now**, **Check for
  updates**, **Bump pin**, and **Approve & apply** stay web-only.
- **`admin review backlog` and `admin review stats` are the admin "All users"
  judge aggregate** (PRD #1184) — every user's judge recommendations deduped by
  `(category, target)` across the whole factory, with **attribution hidden**.
  `backlog` prints one line per group as `K users · M runs · N open` (how many
  distinct users hit the pattern, how many runs it recurs in, how many are still
  open) plus the rationale preview, and **no per-run or occurrence line**: no
  owner, run id or run title is shown, so a group tells you how widespread a
  recommendation is without saying whose it is. It takes `--bucket` and
  `--category` — forwarded verbatim and server-validated exactly like
  [`uzi review backlog`](#reviewing-and-triaging-from-the-cli), so an unknown
  value is a usage error (exit 2), not a silent empty list — but has **no
  `--run`** anchor, because an anchor names a run. `stats` is the all-users
  triage tally, the cross-user twin of `uzi review stats`. Both are read-only and
  need an `admin_ro` (`uza_`) token, same ceiling as every other `admin` verb;
  the cross-user Mark done and Undo stay cookie-only in the web UI.
- **`admin provider list` and `admin provider get <id|name>` read the
  [admin-shared providers](providers.md#admin-shared-providers)** (PRD #4324),
  model provider definitions an admin shares with every user. `list` prints `NAME`,
  `ENGINE`, `MODE` (`per_user_key` or `operator_key`), `URL`, `AUTH`, `RETIRED`, `REVISION`,
  `SELECTED` (users who selected it), `KEYS` (users with a key attached) and `ORG KEY`
  (the [organization key](providers.md#organization-key) of an `operator_key`
  definition: `none`, `enabled` or `disabled`; `-` for a per-user-key one). `get` takes the id,
  or the name matched without regard to case, and prints the fields (including
  `credential_mode`, `org_key` as above, and `org_key_test`: `-` for a per-user-key definition,
  `not tested` when no Test result is current, otherwise `<auth>/<tools> at <time>`) plus the
  model map, plus the `operator_all_users` and `named_grant_count` rows: whether access for all
  users is on and the number of named grants (always `false` and `0` on a `per_user_key`
  definition; the same fields in `--json`). Key material is never shown. Who holds a named grant is the paged admin API
  `GET /api/admin/providers/{id}/grants`, readable with the same `admin_ro` token; granting and
  revoking recipients are cookie-and-CSRF writes in the web app only. An unknown
  id or name exits 4 (a personal provider is never shown). `--json` carries the
  same fields, as `credential_mode` and `operator_key` (`{present, enabled, set_at, probe}`). Read-only and need an `admin_ro` (`uza_`) token; there is no write
  verb, because creating, editing, retiring and deleting a shared definition, and
  setting, enabling, disabling, deleting or testing its organization key, are
  cookie-only admin writes in the web app (Admin → Shared providers).
- **`admin egress-profile list` and `admin egress-profile show <name>` read the
  [egress profiles](egress-profiles.md)** (PRD #1906), the named site lists for
  official-sources research. `list` prints `NAME`, `HOSTS` (entry count),
  `OVERRIDES` (multi-publisher entries admitted by an explicit override),
  `UPDATED` and `DESCRIPTION`. `show` prints the profile's fields, then one
  `HOST`/`OVERRIDE` row per entry, then a `warning:` line for each overridden
  multi-publisher host, for each stored multi-publisher entry that has no
  override (the built-in list grew; it matches nothing), and for each stored
  entry the current rules no longer accept (it matches nothing). An entry is an exact host or `*.base`, which
  matches proper subdomains of base but not base itself. An unknown name exits
  4; a name that is not a profile name (lowercase letters, digits and hyphens)
  exits 2 without a request. Names, descriptions and hosts go through the same
  sanitizing cell path as every other untrusted field; `show` prints a host or
  description whole, up to its 253- or 500-character maximum. Read-only, `uza_`-token, same ceiling as every other `admin`
  verb: creating, editing and deleting a profile are cookie-only admin writes.
- **`admin maintenance status` reads [instance maintenance
  mode](instance-maintenance.md)** (PRD #3454): whether it is on, since when and
  why, then the counts and a `CLEAR: …` or `NOT CLEAR: …` line with its `as_of`
  time. It lists `active`, `held` and `custody` items (owner and age; only held
  and custody items carry a `progressing` or `needs_owner` tag, active items
  carry none). The informational queued runs and idle bound ephemeral workers
  are counts only here; the web card lists them. "Clear" means no blockers visible in that snapshot; refresh it
  right before evicting nodes. The reason and owner labels go through the same
  sanitizing path as every other untrusted field. Read-only, `uza_`-token (or
  session), same ceiling as every other `admin` verb: turning maintenance on or
  off is a cookie-only web action (**Admin → Instance → Maintenance mode**), so
  the CLI has no on/off.
- **While maintenance is on, creating a run still succeeds and prints a warning
  on stderr** (the server's `notice`; `uzi run create`, `uzi run rework`,
  `uzi ci fix` and the other create paths), and `uzi run get` shows a `QUEUE_REASON`
  row for a queued run that maintenance is holding back. `--json` stdout is
  unchanged apart from the additive `queue_reason` and `notice` fields.
- **Queued Codex subscription runs can show a temporary account admission wait.**
  `uzi run get` prints `CODEX_ADMISSION`; run-list status cells and the TUI
  detail rail show the same owner-only eligibility explanation. JSON exposes
  `codex_admission_class` (`rate_limit` or `overload`) and
  `codex_admission_eligible_at`, including recovery spread, while the wait is
  active. Foreign shared/admin summaries omit these fields. The time is
  eligibility, not a promised start; expired provider copy clears on a fresh
  read. Maintenance and account-unavailability explanations retain precedence,
  with admission shown independently. Cancel works; there is no admission
  override. See [Temporary account admission waits](rate-limits.md#temporary-account-admission-waits)
  for the shared-account policy and exact waiting messages.
- **Claimed Codex subscription work can wait in place for account cooldown.**
  In `claimed`, `running` or `awaiting_approval`, `uzi run get`, list status
  cells and the TUI detail rail show `waiting for account cooldown` with the
  class and absolute earliest eligibility. The TUI uses `~` / `account cooldown`.
  JSON carries health `waiting_account_cooldown`, `account_cooldown_class`
  (`rate_limit` or `overload`) and `account_cooldown_eligible_at`; these active
  fields are separate from the queued `codex_admission_*` fields above.
  Eligibility includes recovery spread and is not promised dispatch. Fresh
  ownership/generation/binding/source evidence and a 45-second accepted snapshot
  lease are required; omission/expiry or source/status changes clear the copy
  on a fresh accepted read. Foreign shared/admin summaries omit class and time.
  Missing optional snapshots mean visibility is unknown, not disabled enforcement.
  Independent faults/freshness and wall warnings retain precedence. Existing
  controls remain effective; Resume does not bypass admission.
- **`uzi repo remove <id>` deletes a single stale repo** — the surgical
  counterpart to deleting a whole forge connection. It only works on a
  **disabled** repo, so disable it first (`enabled` shows in `uzi repo list`);
  the server refuses an enabled repo, or one with a run still in flight, with a
  conflict. Removing a repo deletes its board and run history (the row and its
  cascade), so it is destructive: it prompts `[y/N]` on stdin unless you pass
  `--force`/`-f`. Note it is **not permanent for a repo the bot can still see** —
  the next projects refresh re-adds it as a disabled row, because the projects
  list reflects live membership. To keep a still-visible repo out for good,
  remove the bot's access on the forge first; `remove` is meant for a repo the
  bot no longer sees (a deleted/recreated project, the stale-duplicate case).
- **`uzi project-sync status <repo>` and `uzi project-sync resync <repo>`** are the
  CLI's read-and-fix-loop window onto a repo's GitHub Projects v2 sync. `<repo>` is a
  path-with-namespace (`org/repo`, matched against `uzi repo list`) or a raw repo id.
  `status` prints whether the repo is linked and, if so, the project number, whether the
  board is uzi-owned, the last sync time, the last error (health), the synced item count,
  any board columns with no matching Status option, and whether the synced field has no
  `Done` option to project a closed issue onto (see [Closed issues and the Done
  status](./github-project-sync.md#closed-issues-and-the-done-status)); a repo that is
  **not linked** is reported as normal output (`--json` returns `{"linked": false}`), not
  an error.
  `resync` re-seeds an already-linked board, picking up newly-added Status columns — the
  same operation the web panel's Resync button drives. Linking a repo to a project in the
  first place (**Adopt**) and creating a fresh uzi-owned board (**Provision**) stay
  **web-only** (D4): the CLI observes and re-seeds, it never mints a link or a project.
- **`uzi logout` is local-only.** It removes **the active context's** stored
  credential (its stored URL is left intact, so a later re-login needs no
  re-typed URL); it does **not** revoke it server-side (see
  [Managing tokens](#managing-tokens) below).

## uzi job: repo-less jobs

`uzi job` creates and inspects [jobs](./jobs.md), runs with no repository, over the stable `/api/v1/jobs` API with your CLI token (`uzc_`; a `uzp_` product token is refused). The only job type is `research`.

```
uzi job create --type research --prompt-file prompt.md --input notes.md=@notes.md
uzi job get <job-id>
uzi job result <job-id>
uzi job cancel <job-id>
uzi job list [--limit N] [--cursor C]
uzi job files <job-id>
uzi job file get <file-id> [-o path]
```

- **`create`** needs `--type` and exactly one of `--prompt <text>` or `--prompt-file <path>` (`-` reads stdin). `--input name=@file` attaches a named text input and repeats (at most 20, 1 MiB in total, UTF-8 regular files only). `--file <path>` attaches a file (PDF, PNG, JPEG, DOCX, XLSX or UTF-8 text; repeatable): each one is uploaded first, then attached to the job by id, so a rejected file stops the create before any job exists. `--title` overrides the title derived from the prompt; `--budget-seconds` sets the wall-clock limit (the server caps it at `RUN_WALL_CEILING`, 24 hours by default; without it the job gets 12 hours by default). It prints the queued job.
- **`get`** shows the job's status; `REQUESTED_BY` is marked as reported by the product, not a verified identity.
- **`result`** prints the job status, then findings, then the report indented under its label. A job that has not reported prints `no result yet`; a finished one that never reported prints `no result`.
- **`cancel`** cancels a queued, running or waiting job; a running job may still read `running` for a moment. A finished job exits with a conflict error.
- **`list`** is newest first, 50 per page by default, and prints the `--cursor` for the next page.
- **`--json`** prints the raw API objects. Text from the server is sanitized for the terminal.
- **`files`** lists a job's input and output files (id, name, direction, size, short sha256, state, expiry and, for an output whose hash matches an allowed fetch in that job, its source URL), then any outputs that were refused and why. See [Job files](./jobs.md#job-files).
- **`file get`** downloads one file by its id (from `files`) to disk. It never prints the bytes and **never overwrites**: with no `-o` it writes to the file's content-derived storage name (`<sha256>.<ext>`) in the current directory, and it refuses if that path, or the `-o` path, already exists. The file appears at the target name only once the download is complete and verified, so a failed or interrupted download leaves no partial file there (at most a hidden `.uzi-download-*.tmp` file next to it). Placing the file uses a hard link, so the target directory must be on a filesystem that supports them (not FAT or exFAT). `-o` always names a path: `-o -` is refused rather than treated as standard output (use `-o ./-` for a file named `-`). An expired file is reported as expired (the server answers 410).

`uzi job` needs a `uzc_` user token: a `uzp_` product token is refused by the CLI and a `uza_` admin token is refused by `/api/v1`. Refusals print the server's error message (not the machine `reason` token): for example a 422 about no model credential (add an Anthropic credential in uzi) or a 429 when you reach the active-job cap (10 per user by default). A `job_type_not_allowed` 403 applies only to product tokens, so `uzi job` does not hit it.

## Verify eval publication cleanup

```sh
uzi eval publication verify-cleanup <publication-id>
```

A repository removal `409 Conflict` lists the complete set of blocking publication
IDs and exact source refs. A forge connection removal `409 Conflict` lists up to
50 owner-scoped publication ID and exact source ref pairs in the JSON `error`
message, oldest first with publication ID breaking ties. The response includes
`total_blocking_count` for the full owner-scoped count and `truncated` to indicate
whether any holds were omitted.

Run the command above as the publication owner for each listed ID. The command
reads GitHub and works after eval deletion or repository disablement. Each API
process admits one cleanup verification at a time across owners. If verification
returns a temporary HTTP 429 (CLI exit 6), wait briefly and retry the same command.
Follow the retry hint if one is shown. If verification reports that the publication
changed during verification, retry the command.

Verification can clear a hold after a lost draft acknowledgement when GitHub
confirms one matching closed, unmerged draft and the source ref is absent from
the same repository. Verification uses the repository’s current visibility.

Once the listed holds are cleared, retry the same delete request to see any
remaining holds. If removal returns a temporary HTTP 503, wait briefly and
retry. If verification leaves a hold in place, retain the connection
and give the publication ID and exact source ref to your forge administrator or
support.
See [Verify draft cleanup](./evals.md#verify-draft-cleanup).

## Recovering unpublished work: `uzi run export`

When a run commits useful work but then fails to publish its head (a workflow or
secret preflight, a rejected push, exhausted base alignment), uzi captures the run's
original committed history into a durable, owner-only recovery archive — a real Git
bundle retained independently of the worker and its disk. Thin bundles also need
the declared prerequisite history in the destination clone; download verification
alone does not establish importability. Follow the [confirmed-pin restore steps](run-recovery.md#restoring-with-a-confirmed-pin).
`uzi run export` downloads that archive to a local file:

```
uzi run export <run-id> --output ./recovered.bundle
```

- **Owner-only.** You can export only your own runs; an admin viewing someone else's
  run is refused. The download reaches the API directly — no contact with the worker,
  which may no longer exist.
- **Explicit capture selection.** A run can retain more than one capture. When more
  than one is *available*, export refuses to guess: it prints a capture table (id, state,
  source, size, created) to stderr — even under `--quiet` — exits 2, and you re-run with
  `--capture <id>`. It never silently picks a different attempt. When exactly one is
  available it is used automatically. When captures exist but none is `available` (still
  preparing/uploading, `needs_action`, `expired` or discarded), the same table is printed
  and it exits 5; with no captures at all it exits 4. With `--capture <id>` naming a
  capture that isn't `available`, export refuses with its honest state rather than
  downloading.
- **Verified, atomic, no-clobber writes.** The download is streamed into a private
  `0600` temp file, its byte count and checksum are verified against the server manifest,
  and only then is the destination created — by an atomic link that **refuses to overwrite
  an existing file or symlink** at `--output`. The final file only ever appears
  fully-formed and verified.
- **Nonzero exit, no partial file, on failure.** An interrupted, corrupt or expired
  download exits nonzero and leaves **no file** at the destination, so a truncated
  bundle is never mistaken for a complete one.
- **Review before you publish.** The archive is the run's *original* committed history
  and may contain secrets. Review it before publishing anywhere; a real credential must
  be revoked/rotated and removed from the affected history. No raw bytes are ever printed
  to stdout — on success, `--json` prints the metadata result only (`capture_id`, `output`,
  `byte_size`, `checksum`, `source_sha`, `verified`). On the capture-choice refusal above,
  `--json` instead prints the listed captures (archive DTOs, each with a `hold_id`) as a
  JSON array on stdout, still exiting 2 or 5.

The human `uzi run get` view also shows a metadata-only recovery summary for a terminal run that has
captures: the archive count, per-state tally, and every retained capture's id, state,
source, size, expiry and prerequisite-pin observations. Only `available` captures
can be exported; the other states remain visible for inspection. These are recorded
metadata, not a fresh forge probe or proof of Git importability.

The optional owner `prerequisite_closure` is a persisted pin snapshot, with
`state`, optional bounded `reason`, `pin_ref`, optional `pin_tip`,
`absence_unconfirmed`, `cleanup_exhausted` and `updated_at`. It is not a
fresh forge probe; `updated_at` is a record update, not last verification.

- `pending`, `invoked` and `create_unknown`: protection not established;
  uncertainty can persist indefinitely.
- `pinned`: recorded protection conditional on external refs surviving;
  `absence_unconfirmed` leaves availability uncertain.
- `refused`, `foreign`, `lost` and `deleted`: respectively creation refused,
  foreign content, lost pin and historical deletion; no protection by this pin.
- `cleanup_exhausted` is independent, including alongside unconfirmed absence:
  automatic deletes stopped; it grants no manual deletion permission.
- No projection: older API or no matching row. Thin prerequisite availability is
  unknown; a self-contained manifest reports no prerequisites and needs no pin.

Capture details and export-choice refusals in `--json` preserve these facts.
The human export-choice table shows only id, state, source, size and creation time;
use `uzi run get` or `uzi run recovery <run-id>` for pin details. An available
capture can be exported regardless of pin state, subject to a bound byte manifest
and a successful download. Successful `export --json`
still reports verified bytes/checksum only, with the existing result fields;
it does not certify prerequisite availability or importability. Owner history
is complete, with a constant two SQL queries for the summary, not bounded rows
or response bytes. Pin metadata says nothing about latest local coverage,
custody release, physical retirement or publication success. See the
[restore procedure](run-recovery.md#restoring-with-a-confirmed-pin) for the
explicit capture export, UUID-derived ref fetch and full recorded-tip comparison
before native bundle verification/import.

### Reviewing and resolving held work: `uzi run recovery` / `uzi run discard`

A run's custody hold protects its committed-but-unpublished work per claim generation.
The owner admission limit is the admin setting `custody_hold_limit` (default 8
admission units; see [Admin settings](./admin-settings.md#custody-hold-limit)). `open_holds` is total open custody;
`admission_counted_holds` counts admission units: it first excludes at most one hold per run backing a healthy, valid live
current-generation claim without an owner decision. That requires exact owner/run/live-run
and worker identity, an unreleased claim, a fresh non-null heartbeat (inclusive cutoff
from the configured `WorkerHeartbeatStale`), and status `claimed`, `running`,
`awaiting_approval`, `awaiting_input` or `awaiting_followup`. Missing, mismatched, stale,
released, terminal and old/future-generation claims remain counted, as do decision holds;
`active` attention alone does not establish eligibility. The discount releases nothing
and does not permit pruning or teardown of held source. Of the remaining open holds, a run's
open holds on the same original worker, from any of its generations, count as one unit together (whatever the
worker's heartbeat); every other hold counts as one unit alone.

New code runs wait at the admission limit. A previously claimed queued run with 1 to limit-1
of its own total open holds can still resume. A queued run whose own open holds (counted or not)
reach the limit is not started even when its owner is below the limit, and an owner Resume does not
bypass it; discard or settle that run's own holds to free it. Concurrent
claims and later heartbeat staleness can exceed the limit: it is a statement-snapshot
admission gate, not a strict ceiling. To find what held work you have, start here before
choosing a run to export or an exact hold to discard:

```
uzi run recovery [--json]
```

- The human view shows only open holds across your runs, oldest first by `created_at`.
  Its columns are `RUN ID`, `HOLD ID`, `GEN`, `DISPOSITION`, `ADMISSION`, `ARCHIVE` (whether an
  available capture exists), `WORKER`, and `AGE`. `ADMISSION` is the server's per-hold
  custody admission membership: `counted (<reason>)`, `not counted (<reason>)` (for example
  `not counted (same_run_group)`: one of a run's open holds on the same original worker (any generation),
  covered by that group's counted representative), or `-` when the
  server did not report it (a non-open hold or an older server), which is unknown, never
  `not counted`. Run and hold ids are shown in full.
  Below the table it prints the owner-wide `open_holds`, `admission_units (admission_counted_holds): N`,
  `custody_hold_limit`, `decision_needed`, and `blocked_runs` aggregate. Read
  `admission_counted_holds` (admission units) against the limit for capacity, and `open_holds` for total
  custody. `blocked_runs` excludes continuations eligible for the exemption, and also counts queued runs
  stopped by the hard per-run bound (their own open holds at the limit), even when the owner is below it. If the
  server cannot read a valid `custody_hold_limit`, the listing returns an error instead of
  guessing a limit; an admin saves a valid value in Admin → Workers. For each
  `source_only` hold it reports retained source and archive availability independently.
  An available archive can be exported but may omit latest worker-local work; a latest
  preparing/uploading capture is reported as progress, without promising download or
  coverage. With no archive or in-flight capture it prints
  `run <run-id> hold <hold-id>: no recovery archive; custody of worker <name>'s local source
  is retained (export unavailable; it may be the only copy)`. Then it prints hints: a
  `uzi run export` hint when an open hold has an available archive, regardless of attention,
  and a `uzi run discard` hint when a hold awaits a decision (`source_only` or
  `needs_action`). With no open holds it says so and
  still prints the aggregate.
- Without a run id, `--json` returns the endpoint's `aggregate` and `holds` object,
  including settled holds. The current server emits `admission_counted_holds` even
  when zero; when an older API omits it, the CLI falls back to `open_holds`, preserving
  an explicitly supplied zero. These hold rows have no `captures` array. Use the run id
  from this list for the detailed view and capture ids:

```
uzi run recovery <run-id> [--json]
```

- The per-run view lists `HOLD ID`, `GEN`, `DISPOSITION`, `ADMISSION` (same values as above), `STATE`,
  `CAPTURE` and `WORKER` columns. It shows each hold's exact id, claim generation, and its attention state — active
  protection, a capture in flight, or a ready archive. Legacy holds can release
  automatically on archive readiness; guarded holds await final inventory acknowledgment.
  The narrow recovery-hold exception is an OPEN hold for `recovery_wait` /
  `worker_requeue_exhausted`, `worker_memory_pressure`,
  `retained_recovery_exhausted` (timed or held),
  `retained_recovery_adoption_failed`, or `retained_continuation_unwitnessed`: it remains `source_only`, or `needs_action` after a failed
  latest capture, even with an available archive or capture in flight. Retained
  exhaustion with a finite retry can retry automatically; its NULL retry requires
  owner Resume/Cancel. Adoption failure always requires an owner decision (Resume/Cancel; Cancel only for
`secret_remediation_active`, where Resume is refused); so does
  the same cause when the worker refused an unsupported predecessor of an independent restore
  (no adoption was attempted).
  An open hold at `recovery_wait` / `anthropic_spend_limit` (no retry time) is owner-held
  like a NULL-retry `data_volume_full` hold: a worker's final proof does not release it.
  Archive readiness does not implicitly release this custody.
  The latest capture state and available archive are independent: an older download may
  omit latest work while a newer capture prepares/uploads. The same source, coverage,
  export and discard guidance as above follows. `--json` prints
  the rows for scripting, each hold with a `captures` array carrying id, state,
  source_sha, byte_size, created_at and, when present, checksum,
  prerequisite_shas (in recorded order), expires_at, attempted_head_sha and
  prerequisite_closure. Its ids are accepted by
  `uzi run export --capture`; it's always `[]`
  rather than null, including when the run itself was deleted (a released hold outlives
  its run) or the server predates capture-hold linking. A capture whose hold is not among the
  listed holds is attached nowhere in your own run's output. Owner-only, except under
  [admin run debug](#admin-run-debug-reading-other-users-runs), whose read of another user's run
  can also end with one `unattached` element (described there); your own run never shows it.
- While the server retains the run's last published checkpoint on origin (PRD #1810), the
  human-readable output adds a line per hold naming where it lives: `hold <id> checkpoint:
  <ref> @ <12-char tip> (<state>)`, where `<ref>` is `refs/uzi-checkpoints/<checkpoint-key>` or, once
  a newer run using that key superseded it, `refs/uzi-recovery/<run-id>`. `--json` carries
  the same information as `checkpoint_ref`, `checkpoint_tip`, and `checkpoint_state` on each
  hold. A hold with no retained checkpoint ref omits the line (and the `--json` fields are
  absent). The key keeps the exact legacy issue/self-improvement spelling, a prompt
  run uses `uzi/prompt-<run-id>`, and an enrolled
  task uses `uzi/task/<its-own-run-id>`, even when its work branch belongs to a root
  task. See [task checkpoint recovery](./run-recovery.md#task-checkpoint-recovery).

- A hold with `terminal_record_rejection: "mac_failure"` also shows the fixed diagnostic:
  “terminal record rejected after restart (MAC failure); completion is unverified; see run recovery for source custody”.
  JSON preserves that field and adds the fixed text as `terminal_rejection`, alongside the
  exact hold and generation. The diagnostic supplies no completion or replay authority and
  does not change attention or export availability. Export still requires an independently
  verified available capture. See [terminal record authentication failures](run-recovery.md#when-a-terminal-record-fails-authentication-after-restart)
  for negotiated reporting, retained source, and positive custody cleanup after settlement.

- For your own run held at `retained_recovery_adoption_failed` with detail
  `secret_remediation_active` or `remediation_proof_unknown`, both views also print, under the
  hold table, `run <run-id> remediation reason: <reason> · <sentence>` and, for a finding,
  `run <run-id> remediation finding: <line>` (never a path or a value; the text is the
  `REMEDIATION_REASON` and `REMEDIATION_FINDING` text of
  [Retained recovery adoption failed](#retained-recovery-adoption-failed)). With the evidence not
  yet stored the reason line is the fixed fallback sentence. `--json` adds `recovery_wait_reason`
  and `recovery_wait_finding` to that run's hold rows, exactly as the API sent them (omitted when
  it sent none). The admin run debug views (`--user`, another user's run) never show this
  owner-only evidence.

When a capture-less hold is genuinely not worth keeping, discard that one exact held
source:

```
uzi run discard <run-id> --hold <hold-id> --yes
```

- **Source with no open hold.** When no hold is listed but a worker still retains the
  source, `run discard` has nothing to target; use the worker-local inspect and discard
  described in [retained sources with no open hold](run-recovery.md#retained-sources-with-no-open-hold-worker-local-inspect-and-discard).
- **Names one exact hold.** `--hold` is required; the discard settles only that hold and
  its non-ready captures. It never touches an *available* archive (delete that separately
  from the run view) and never a sibling hold or another generation.
- **Confirmation required, and it may be the only copy.** Without `--yes` it prompts
  interactively and refuses outright when stdin is not a TTY (so a script cannot discard
  unprompted); a declined prompt makes no change. Discarding a capture-less hold can
  destroy the last copy of that work — export anything you might need first.
- **Discarding a run's last open hold also deletes its retained checkpoint ref on the
  forge.** Once no hold of the run is left open, the server settles (CAS-deletes) whatever
  ref still carries the run's tip (`refs/uzi-checkpoints/<checkpoint-key>`, or `refs/uzi-recovery/<run-id>`
  once a newer run superseded it) — see the `run recovery` checkpoint line above. Both the
  `run discard` help and its confirmation prompt name this; fetch the ref first if you
  might still need it.
- **Terminal and owner-scoped.** A discarded hold cannot be revived, and you can discard
  only your own runs' holds.

Prerequisite pins (`refs/uzi-prereq/<capture-id>`, #3591) are a separate
API lifecycle. `run get` and `run recovery <run-id>` show recorded pin state
with capture details; `run held` lists terminal held refs, not prerequisite pins.
There is no dedicated prerequisite-pin listing or expiry command. On a server
that enables it for GitHub.com, a pinned thin archive can release custody through the archive FINAL
(#3727); otherwise it cannot authorize archive FINAL or local-source cleanup.
Pinning alone never authorizes local cleanup: an ACK and the existing independent
source, writer and shared-consumer guards still apply.
See [prerequisite pin restore and backlog handling](run-recovery.md#prerequisite-pins-lifecycle-and-custody-release)
for native Git restore, the release conditions and the frozen-binding/cleanup
limits.

### Fetching and expiring terminal held refs: `uzi run held`

Eligible failed and cancelled runs try to publish held work to your forge as
`refs/uzi-held/<run-id>/<generation>` before archive fallback. With mutually
negotiated V2, a completed run without an applicable receipt stays archive-first;
only a prerequisite-bearing thin archive or structured oversize/quota refusal
permits the held alternative on the same frozen record. Exact earlier-generation
holds may qualify on their original custodian even when the run's current worker
differs. V1 remains failed-current-generation only. See
[Publishing terminal held work](./run-recovery.md#publishing-terminal-held-work)
for eligibility, deadlines and accepted late-writer risk. Both commands are
owner-only (a run that is not yours reads as not found) and work with a `uzc_` token.
The one exception is the read: `uzi run held <run-id>` on another user's run is served as an
admin run debug read when the server flag is on and you use a `uza_` token (see
[Admin run debug](#admin-run-debug-reading-other-users-runs)); `uzi run held expire` stays
owner-only.

```
uzi run held <run-id> [--json]
```

- **One row per publication, newest generation first.** Columns are `GEN`, `STATE`, `REF`,
  `TIP` (short) and `EXPIRES` (UTC, RFC 3339; `-` when none is set). The states are
  `prepared`, `invoked`, `created`, `create_unknown`, `refused`, `acknowledged`,
  `delete_unknown`, `deleted` and `abandoned`. Below the table, a publication's `LastError`
  prints as `gen <n>: <text>` and its refusal as `gen <n>: reason <code>`. When a ref may
  still be on the forge (`acknowledged`, `created` or `delete_unknown`), it also prints
  ``fetch a held ref with `git fetch origin <ref>`; end the retention early with `uzi run held expire <run-id>` ``.
- **No publication.** Prints `run <run-id> has no held publications` (nothing under
  `--quiet`). A parked run, an excluded failure origin or work handled by the archive
  can have no publication; cancellation alone no longer implies that result under V2. A refused
  create, an unconfirmed create (`create_unknown`) or a created row later deleted still lists a row.
- **Another user's run (admin run debug read).** The read prints
  `note: admin run debug read of another user's run (read-only; held expiry is owner-only)` on
  stderr, omits the owner-only `uzi run held expire` hint and keeps the `git fetch` advice. A
  refusal prints the [prerequisites hint](#admin-run-debug-reading-other-users-runs). The
  response carries `admin_debug_read: true`, but `--json` prints the bare array with no marker.
- **`--json`** prints the array of publication objects (`id`, `run_id`, `generation`, `ref`,
  `tip`, `state`, `created_at`, and when set `ref_created_at`, `acknowledged_at`,
  `expires_at`, `owner_expired_at`, `deleted_at`, `last_error`, `refusal_reason`). An empty
  result is `[]`, never `null`.
- **Fetch it before it expires.** A ref is kept for `UZI_RECOVERY_READY_RETENTION` after its
  release is acknowledged. Name a local branch so the commit stays reachable once the ref
  is deleted:

```
git fetch origin refs/uzi-held/<run-id>/<generation>:refs/heads/recovered/<run-id>
```

`uzi run recovery <run-id>` also prints `hold <hold-id> held: <ref> @ <12-char tip>` for a
hold that was released against a held publication (`held_ref` on the hold with `--json`).
The run page shows the same refs in its **Held work** panel.

```
uzi run held expire <run-id> [--yes]
```

- **Ends the retention early.** It makes every **acknowledged** publication of the run due
  for deletion now; the server's cleanup deletes each ref shortly after. The command deletes
  nothing itself, and a publication that is not acknowledged is never touched.
- **Destructive, so it confirms.** Once the ref is deleted, the work survives only in a
  clone you fetched it into. Without `--yes` it prompts `[y/N]` on stderr (a bare Enter
  aborts, printing `aborted` unless `--quiet`); with stdin not a terminal and no `--yes` it
  refuses with exit 2 and changes nothing.
- **Result.** `N held publication(s) of run <run-id> are due for deletion; the server deletes
  each ref shortly`, or `run <run-id> has no acknowledged held publication to expire` when
  there was nothing to do. `--json` prints the endpoint's object (`expired`, and the
  affected `publications`).

Held-ref cleanup does not depend on `UZI_HELD_PUBLICATION`: with the feature switched off,
refs already published are still deleted at their expiry, and `uzi run held expire` still
works. The switch also keeps exact-hold reconciliation and immutable FINAL replay
available; observing a receipt alone is not the ACK required for cleanup. Reuse or
replay does not renew the persisted expiry. Ref visibility follows the repository;
copies fetched from a public repository cannot be revoked by deleting its ref.

While a held ref may still exist, removing its repo or its forge connection is refused with a
409. The error text (`connection` in place of `repo` for a connection removal) reads:

```
this repo has N held-work publication(s) of failed runs still on the forge (<ref> (<state>); ...);
acknowledged refs clear at their retention expiry (or sooner with `uzi run held expire <run-id>`);
refs in any other state (being created, reconciled or deleted) settle against the forge first; a
ref that is then acknowledged follows the retention rule. Remove the repo after the block lifts
```

The body also carries `held_refs` (**at most 5** refs, each named with its state in the error
text; any further ones are only counted, as `and N more`) and `held_count` (the true total).
Retry the removal once the refs are deleted or settled.

### Admin run debug: reading other users' runs

Two kinds of read reach another user's run. From the CLI both need a `uza_` (`admin_ro`) token,
because a `uzc_` token masks admin-ness. Browser admin access is unchanged (the flag-gated reads below
are CLI-only).

**Owner-or-admin reads, regardless of the flag.** A live admin can read these on any run:
`run get`, `run logs`, `run plan`, `run lead-config` and `review show`.

**Flag-gated, audited debug reads.** Off by default. A deployment turns it on with
`UZI_ADMIN_RUN_DEBUG` (chart value `api.adminRunDebug.enabled`; see
[configuration](./configuration.md#admin-run-debug-issue-4198)). When it is on, a live admin using an
`admin_ro` (`uza_`) CLI token can read, never change, another user's run data through `run inputs`,
`run fetches`, `run recovery`, `run held`, `admin runs --all` and `admin run-writers`. A browser cookie or a `uzc_` token
never qualifies, and demoting the admin takes effect on the next request. Each newly authorized
cross-user read writes one audit log line.

- **`uzi run inputs <id>` and `uzi run fetches <id>`** work on a foreign run. A foreign chat run still
  reads as not found. A debug-served inputs or archives response carries `admin_debug_read: true`.
- **`uzi run recovery --user <uuid>`** lists that user's open custody holds, owner-wide; with `--json` it
  prints the whole holds DTO (aggregate plus every hold, settled ones included), as the no-argument
  `--json` does. `--user` takes the full user UUID, no run id. Without `--json` it also prints a
  one-line read-only notice on stderr. Neither this form nor the run-id form below shows the
  owner-only [remediation reason and finding](#retained-recovery-adoption-failed) of a held run.
- **`uzi run recovery <run-id>`** on a foreign run lists that run's holds and capture metadata. The
  holds are shown only when the run's capture metadata read succeeds as an admin debug read
  (`admin_debug_read: true`); if that read fails the result is empty, as for a run you cannot read.
  Only on such a debug read, and never for your own run, captures whose hold is not among the
  listed holds arrive with `--json` as ONE final element after the hold elements, carrying no
  `generation`, `id` or `state` keys, so scripts that read holds should skip elements with
  `unattached: true`:

```json
{"run_id": "<run-id>", "unattached": true, "captures": [ ... ]}
```

  Each entry in `captures` has the same shape as a hold's `captures` entries above. The human view
  prints a `captures (no listed hold)` table instead.
- **`uzi run held <id>`** on a foreign run lists its held-work publications (see
  [`uzi run held`](#fetching-and-expiring-terminal-held-refs-uzi-run-held)). It prints a read-only
  notice on stderr, drops the owner-only expire hint and keeps the `git fetch` advice. `--json` prints
  the bare publications array, without the `admin_debug_read` marker.
- **`uzi admin runs --all [--user <uuid|email>] [--since <rfc3339>] [--status s[,s]]`** lists runs of every
  status, newest first (`created_at`, then `id`), capped at 500 rows, with the same run-kind exclusions
  as the active listing (chat, judge and cross-check runs). `--user` limits it to one owner: a user UUID,
  or an email matched case-insensitively against `admin users` (no match exits 4; several matches exit 1
  and list the user IDs). `--since` limits it to runs created at or after an RFC3339 time. `--status`
  takes a comma-separated list of run statuses (for example `failed,cancelled`) and is applied before
  the 500-row cap; an invalid status exits 2. `--user`, `--since` and `--status` without `--all` exit 2.
  An older server that ignores `--status` is refused with `this uzi server does not support --status;
  upgrade the server`. When the cap is hit the CLI prints
  `note: showing the newest 500 runs; narrow with --user, --since or --status` on stderr. `--json`
  prints a `{runs, truncated}` envelope of summary rows instead of the table, plus `status_filter` when
  `--status` was given.
- **`uzi admin run-writers --repo <uuid> --branch <ref> [--mr <iid>]`** lists the active `ci_fix` and
  `mr_rework` runs, across all owners, that may push to a branch. Same prerequisites as the rest of this
  section (`UZI_ADMIN_RUN_DEBUG` and an `admin_ro` token; an older server answers 404). `--repo` and
  `--branch` are required; `--mr` must be positive. Each read is audited.
  - **Matching.** `ci_fix` runs match by exact branch; `mr_rework` runs match only by `--mr`, never by
    branch alone. Equivalent connections across owners count as the same repo: the match is by forge
    type, the canonical base URL (`:443` folded; `api.github.com` folded to `github.com` for GitHub) and
    the project id. A writer's REPO column is its own repo id, which may differ from `--repo` because
    equivalent connections of other owners match.
  - **Completeness.** `complete=false` means more than 500 matched and the answer is unknown: the CLI
    prints `incomplete: more than 500 matching writers; absence is unknown` on stderr and exits 1,
    unlike `admin runs --all`, which only prints a note and exits 0. An empty, complete result proves
    no matching writer at that database snapshot only: a writer may start after the read.
  - **Output.** A table (RUN, KIND, STATUS, OWNER, REPO, BRANCH, MR), or with `--json` the
    decoded `{writers, complete}` document.
  - **Landing scripts.** The uzi-lander scripts use this lookup and, when it answers 401, 403 or 404 or
    the CLI predates the verb, fall back to the owner-scoped `uzi run list` check and print
    `VISIBILITY=owner_only`.
- **Still owner-only on a foreign run, flag or not:** every steer or other write, archive download, and
  `uzi run export` (it exits 4 with a message that export is refused, since debug reads are
  metadata-only). `run discard` and `uzi run held expire` stay owner-only too. The TUI shows no steer controls on a foreign run.
- **Hints.** When a read that admin run debug could serve is refused or not found (a 404, 401 or 403
  from `run inputs`, `run fetches`, `run held`, `run recovery --user` or `admin runs --all`), the CLI prints
  `hint: reading another user's run needs the server flag UZI_ADMIN_RUN_DEBUG (chart
  api.adminRunDebug.enabled) and an admin_ro (uza_) token` on stderr, at most once per command.
  `uzi run recovery <run-id>` prints it only when you hold nothing on the run and one of its per-run
  reads (the run's holds or its capture metadata) returns 404, the answer a refused foreign read
  gets. Other per-run read failures (401, 403, server errors) stay silent with exit 0. A failed
  scoped-holds read can still show captures from a successful archives read that the server marked
  as an admin debug read; the result is empty only when neither read supplies admissible data.
  A cancelled or expired command context fails the command. A read that hits the 30-second HTTP
  client timeout while the context is still active follows the other per-run failures: it stays
  silent with exit 0. The CLI cannot tell
  a refusal from a missing run or an expired token, so the hint is advisory. It never changes the
  exit code: commands that fail on the error still fail with it. When one of your own holds lists
  the run, `run recovery <run-id>` prints no hint (a hold can outlive its run), and with `--json` a
  capture read failing with anything other than a 404 exits with that error.

### A failed run's salvage copy: `refs/uzi-salvage/<run-id>`

Salvage is **off by default**. An operator turns it on per forge with
`UZI_SALVAGE_FORGES` (a comma list of `github`, `gitlab`, `forgejo`). When it is on,
uzi copies a failed run's last **published** checkpoint to a run-scoped ref,
`refs/uzi-salvage/<run-id>`, and removes that copy after `UZI_RECOVERY_READY_RETENTION`
(if the removal keeps failing, uzi stops trying and `SALVAGE_ERROR` names the ref that may
remain).
The copy is only what the run had checkpointed to the forge, so it may be behind the
run's final local work. Salvage never moves or deletes the run's checkpoint ref.

`uzi run get` on a failed run with a salvage record prints a `SALVAGE` block: the state
with a one-line explanation, then `SALVAGE_REF`, `SALVAGE_TIP` (short), `SALVAGE_EXPIRES`
and `SALVAGE_ERROR` when set. A promoted copy also prints the fetch command:

```
SALVAGE          promoted: checkpointed commits saved (last published checkpoint; may be behind the run's final local work)
SALVAGE_REF      refs/uzi-salvage/<run-id>
SALVAGE_TIP      89abcdef0123
SALVAGE_EXPIRES  2026-09-29T12:00:00Z
SALVAGE_FETCH    git fetch origin refs/uzi-salvage/<run-id>
```

The other states read `pending` (the copy is being made), `unavailable` (not saved: the
published checkpoint was no longer at its recorded tip on the forge, either gone or moved),
`refused` (the salvage ref already pointed at a different commit), `failed` (salvage stopped after
repeated attempts; the last error names any ref that may remain), `skipped_secret` (not saved: the run failed on a secret-scan block),
`expired` (the copy was removed, unless removal kept failing; the last error names any ref that may remain) and `disabled` (not saved: salvage was turned off for
that forge before a copy was made). `SALVAGE_REF` and `SALVAGE_FETCH` print only for a
ref of the exact form `refs/uzi-salvage/<run-id>` naming this run. The same values are the run's `salvage_state`,
`salvage_ref`, `salvage_tip`, `salvage_expires_at` and `salvage_last_error` fields
(`--json`, or `uzi run get <run-id> --field salvage_state`); all are null without a
salvage record.

While a failed run has a live salvage copy (made, or still being made), removing its repo
or forge connection is refused with a 409. The body names **at most 5** live rows total,
split between `salvage_refs` (each created `refs/uzi-salvage/<run-id>`) and
`salvage_pending_runs` (each run whose copy is still `pending`, by run id; a pending copy
may already have its ref); a run beyond that first 5 is only counted, in `salvage_count`
(the true total) and in the error text's trailing "and N more run(s)". The error text
otherwise names the same refs and runs as the body. The block lifts when the
copies expire, or when a pending copy settles (into `promoted`, which then holds until it
expires, or into a state that saved nothing); retry the removal after that.

## uzi handoff: ephemeral branch-scoped task runs

```sh
uzi handoff -m "<context>" [--file <path>] [--base <ref>] [--issue <iid>] [--mr]
            [--review] [--then-fix] [--repo <repo-id>]
uzi handoff rm <run-id>
uzi handoff review <run-id>
```

`uzi handoff` (alias `uzi task`) hands a throwaway task to a worker without a
forge issue by default and without a PRD: no plan gate, no issue to file, no MR to
review, unless you ask for one. Think of it as renting a remote worktree —
you push it some work, watch it, pull the result, and throw the branch away.
See [Handoff: renting a remote worktree](./handoff.md) for the full mental
model; this section is the flag reference.

Run from inside a checkout with an `origin` remote:

```sh
uzi handoff -m "add input validation to the signup form"
```

This does three things, in order, and stops before the third if either of the
first two fails:

1. **Create** — a new `task` run, on the repo matched from your `origin`
   remote (`--repo <id>` only picks among the repos your origin matches, see
   `uzi repo list`; see [Origin matching](#origin-matching) below).
   The server names the branch: `uzi/task/<run-id>`.
2. **Push** — your local HEAD (or `--base <ref>`, if given) to that branch,
   with **your own** git credentials — the same push you'd type by hand.
   `--base` seeds the branch from a named ref instead of local HEAD.
3. **Dispatch** — only now can a worker claim the run. If the push in step 2
   fails, the run is left created but never dispatched — it has no seed
   content, so nothing will claim it — and the error tells you to cancel it
   with `uzi run cancel <id>`. If the dispatch itself fails, the outcome is
   ambiguous (the run may or may not have become claimable), so the error
   tells you to check with `uzi run get <id>` and either let the server
   expire it or cancel it once you've confirmed it's still undispatched. The
   server now automatically expires an undispatched task run past its setup
   deadline, so a stranded run no longer lingers forever.

The worker clones `uzi/task/<id>`, works your inline context (from `-m`, or
`-f <file>`/`-f -` for stdin, or piped bare stdin), commits, and pushes back
to the same branch. No forge issue is created, and there's no MR by default — pull the
result yourself:

```sh
git fetch origin uzi/task/<run-id> && git switch uzi/task/<run-id>
```

Continuation is the same `uzi run follow-up <id>` you'd use on any other run;
watch it with `uzi run get`/`uzi run logs --follow`, or drop into
[`uzi tui`](#watching-runs-live-uzi-tui).

### Origin matching

Because the push goes to `origin`, the connected repo must be the one `origin`
pushes to: its owner/repo path **and** its host must match. The check reads
the push destination (`git remote get-url --push --all origin`), which applies
`pushurl`, `pushInsteadOf` rewrites and multiple `remote.origin.url` values.
Handoff requires exactly one push destination and refuses otherwise. For SSH
origins it also refuses a set `remote.origin.receivepack`, which changes the
remote command the host check evaluates. `--repo` never bypasses this check; it
only picks among repos that already match.

The check covers creating a handoff only:

- **Pulling the result:** `git fetch origin` (the command above and the CLI's
  hint) reads origin's *fetch* URL. If that differs from the push destination,
  add a separate remote for the repository handoff pushed to. Confirm
  `git remote get-url <remote>` names that repository, then run
  `git fetch <remote> uzi/task/<run-id>`. Don't paste the output of
  `git remote get-url --push` back into git, because `insteadOf` rules can
  rewrite it a second time.
- **`uzi handoff rm`:** it deletes the branch with `git push origin --delete`,
  which runs no check and goes to every push destination. Confirm
  `git remote get-url --push --all origin` before removing.

- **https / http origin:** the host must equal the host of the forge's web URL.
- **SSH origin (scp-like `git@host:owner/repo` or `ssh://`):** the host your SSH
  config resolves to must be the forge's web host (or `ssh.github.com` for a
  GitHub repo on `github.com`). The CLI finds it with `ssh -G`, passing the
  remote's user, port and the `git-receive-pack` command the push runs, so
  `Match command` rules resolve as they will for the push. `ssh -G` does not connect, but it does evaluate your
  SSH config, including any `Match exec` blocks, which can run local commands.
- **Transport overrides are refused**, even when empty: `GIT_SSH`,
  `GIT_SSH_COMMAND` and `core.sshCommand` can send the push somewhere `ssh -G`
  cannot see. `GIT_CONFIG` is refused too: it hides from `git config` the
  settings the push reads. Use an https remote instead.
- **Anything else is refused:** `git://`, `file://`, `git+ssh://`, local paths
  and other schemes, an `ssh://` origin containing `%` or a password, and any
  origin whose host, user or port holds whitespace or control characters.

No flag bypasses the check.

A few things worth knowing before you rely on this:

- **The push is non-forced, deliberately.** After your seed push, the worker
  is the sole writer to the branch. If you push more local commits to a
  *live* task branch mid-run, they're rejected non-fast-forward rather than
  clobbering the worker's history — a mid-run user push is out of scope for
  v1; use `uzi run follow-up <id>` to send the worker more context instead.
- **The seeded branch is already published, so ask for a merge, not a
  rebase.** Your seed push publishes `uzi/task/<id>` before the worker ever
  starts, so a task prompt should say "merge main into this branch," never
  "rebase onto main" — uzi can't force-push a rewrite of a branch it already
  published, so a rebase there gets bridged (or, if that's impossible, fails
  the run) at finalize instead of landing as asked.
- **An unlinked, no-MR handoff has no forge record.** Without `--issue` or `--mr`,
  there's nothing durable on the forge — the run transcript and your inline
  context are still persisted in uzi (`uzi run get`/`uzi run logs`), but if
  you want a forge-visible artifact, pass `--mr` or escalate later by opening
  one yourself from the pulled branch.
- **`--issue <iid>`** links an existing issue for recovery or continuation. It
  requires a positive signed 64-bit integer; zero, negative and overflowing
  values are usage errors (exit 2). The server verifies a real forge issue
  (not a pull request) in a repo you own; open and closed issues are allowed,
  with no eligibility-label or PRD requirement. Without this flag, ordinary
  task behavior is unchanged.

  The run stays `kind: task`: `continued_issue_iid` carries the link,
  `issue_iid` stays null, and there is no board association or branch change.
  Run get/list JSON includes `continued_issue_iid` as null or the linked IID.
  Passing the flag generates neither an MR reference nor a closing keyword.
  Task MRs retain their existing non-closing behavior.

  A nonterminal run for the issue, including `pool_wait`, blocks creation
  (HTTP 409, CLI exit 5). Terminal tasks release this active guard. Review
  and `--then-fix` runs inherit the link, but their creation is best effort:
  there is a gap after a parent goes terminal, with no continuous reservation
  when the chain is entirely terminal. A completed linked task whose MR is
  still open or has unknown state blocks a fresh **issue run**, unless you
  use `uzi run create --force`; that flag cannot bypass the active guard.
  Handoff creation checks active runs, not completed open MRs, and has no
  `--force` flag.
- **`--mr`** has the worker open an MR for the branch once it finishes, the
  escalation path for a throwaway task that turns out to be keeper work. An
  MR-opened branch is exempt from `uzi handoff rm` — delete it via the MR
  instead.
- **`--review`** runs a diff-review once the task completes: a fresh review of
  `uzi/task/<id>` against its base, producing structured findings (file,
  symbol, line, severity, summary, rationale). Fetch them with:

  ```sh
  uzi handoff review <run-id>          # human table: [severity] file:line — summary
  uzi handoff review <run-id> --json   # the review DTO
  ```

  The findings are never committed to the branch — they're metadata you read,
  not a diff the worker writes. If the task hasn't finished yet, or wasn't
  launched with `--review`, this prints a hint instead of an error.
- **`--then-fix`** implies `--review`: once the review's findings land, a
  follow-on fix run auto-applies fixes for them and pushes to the same
  `uzi/task/<id>` branch. Use it when you want the whole loop — task, review,
  fix — without a manual step in between.
- **`--interactive`** keeps the task alive after `signal_done` instead of
  finalizing it: the run parks in `awaiting_followup` (session, clone and
  branch held open) until `uzi run follow-up <id>` wakes it for another turn
  or `uzi run stop <id>` winds it down. A forgotten park still finalizes on
  its own after `WORKER_TASK_IDLE_TIMEOUT` (30 minutes by default).
  `--review`/`--mr` compose at wind-down rather than at each park, and
  `--interactive --then-fix` is a usage error (exit 2) — see [Interactive
  mode](./handoff.md#interactive-mode) for the full loop.

Cleaning up:

```sh
uzi handoff rm <run-id>
```

Deletes the remote `uzi/task/<id>` branch with your own git credentials
(`git push origin --delete`). It only ever deletes inside the `uzi/task/*`
namespace, and refuses a run that opened an MR (delete it via the MR
instead) or one that isn't a `task` run at all. There's no server-side
auto-prune of stale task branches yet — `rm` is the v1 cleanup story; run it
once you've pulled what you need.

## Forge views from the CLI: `uzi pr` and `uzi ci`

`uzi` reads a repo's open PRs/MRs and its CI runs straight through the API,
which already holds the forge PAT — so you never install or authenticate `gh`,
and you never leave the terminal to check whether a PR's checks went green.

```sh
uzi pr list                       # open PRs/MRs on your enabled repo
uzi pr checks 1254                # one PR's checks, reviews, merge state
uzi pr checks 1254 --watch        # re-poll until no check is pending, then exit 0
uzi ci list --limit 20            # recent CI runs, newest first
uzi ci jobs 34677104577           # one run's jobs and steps
uzi ci fix agent/issue-1246       # queue a CI-fix run for a failed ref
```

Every command takes `--repo <id>`. Omit it and `uzi` defaults to your single
**enabled** repo; if several are enabled it exits `2` and names the choices, so
you always know which repo you're looking at. Get repo ids from `uzi repo list`.

- **`uzi pr list`** shows each open PR's iid, review decision, conflicts,
  branch, title, and the `↳ run` id when a uzi run opened it. It deliberately
  carries no per-PR check counts — checks are a drill-in, so use `pr checks`
  for those.
- **`uzi pr checks <iid>`** shows one PR's checks (name, state, description,
  elapsed), a reviews summary, and the merge blocked-reason. `--watch` re-fetches
  and re-prints on a fixed cadence and **exits 0 the moment no check is still
  pending** — the scriptable "wait for CI to settle" primitive. A transient
  rate-limit (`429`) or server blip during a watch prints one line to stderr,
  backs off (honouring the server's `Retry-After`), and keeps watching. Caveat:
  a PR with **no checks reported** counts as settled, so `--watch` exits 0
  immediately on a just-opened PR whose CI has not registered its first check
  yet; wait for that first check to appear before a script trusts the result.
- **`uzi ci list`** shows the repo's recent workflow/pipeline runs
  (`<name> #<number>`, event, branch, status, elapsed, title), newest first;
  `--limit <n>` bounds the page (server default 30, capped at 100). On a forge
  version that has no CI-runs endpoint it prints a one-line notice and exits 0.
- **`uzi ci jobs <run-id>`** shows one run's jobs, with GitHub Actions steps
  indented beneath each job.
- **`uzi ci fix <ref>`** queues a `ci_fix` run for a ref whose latest cached
  pipeline is failed. The server re-checks that precondition, so a ref that is
  not failed (or has no cached pipeline) is refused with a `409` (exit 5) and a
  reason; on success it prints the created run id.

All five support `--json` (a top-level array for the lists, one object for a
detail), for agents. The human table's PR/MR noun follows the repo's forge
(GitLab says MR).

## Issue trackers from the CLI: `uzi issue-tracker` and `uzi repo issue-tracker-states`

Two read-only verbs show how a repo is wired to an issue tracker (see
[Issue trackers](./issue-trackers.md)). Connecting and linking are web-only.

```sh
uzi issue-tracker list                     # your issue tracker connections
uzi repo issue-tracker-states group/proj   # a linked repo's State mapping
```

- **`uzi issue-tracker list`** shows each connection's kind, base URL, account,
  created and last verified time.
- **`uzi repo issue-tracker-states <repo>`** takes the repo by path or id. A path
  resolves only for a repo `uzi repo list` shows; a repo is linked before it is
  first enabled, so a repo not yet enabled needs its id, shown in the Map States panel on the web Repos page.
  It shows the open and closed States, each mapped board column's State, and the
  project's States with whether each can close or open an issue. It ends a
  mapping with "Columns not listed are unmapped: a move into one is refused
  until it is mapped."; map them with "Map States" in the web.

Both support `--json`. On a repo linked to an issue tracker, the CLI and TUI show
an issue's key (`ABC-12`) instead of `#number` in run, schedule, finding and
created-issue output; `uzi schedule` fire output and continued issues still show `#number`.

## Watching runs live: `uzi tui`

```sh
uzi tui            # board — a live view of your own runs
uzi tui <run-id>   # jump straight into one run's lanes
```

A full-screen, keyboard-driven view of the factory: a board that updates
itself, a drill-in showing what each subagent is doing right now, and
in-place steering — all without leaving the keyboard. It needs an
interactive terminal; run it against a pipe or in CI and it exits with a
usage error pointing at `run list --json` and `run logs --follow` instead of
drawing escape codes into your log.

**This doesn't replace `run logs --follow`.** The TUI is for a human at a
keyboard; `--follow` (with `--json` for NDJSON, `--after <seq>` to resume,
and stop-on-terminal-status) stays the scriptable, single-run surface and is
also the TUI's own fallback when the live channel is unreachable (below).

### Startup: an available update

At startup, `uzi tui` checks for a newer release in the running CLI's channel
and, when an upgrade is still needed, shows a modal on top of the board. If the
formula-owned installed CLI already meets the offered release, it shows a restart
hint instead. A stable `uzi-cli` install checks stable releases; an `uzi-cli-rc`
install checks the newer of the latest stable and latest release candidate, while
staying on its opt-in formula. A Homebrew install is offered the "Update now"
action only once its own formula carries the release (see the first bullet below);
until then the modal shows release notes only. A stable install whose formula
carries the release looks like this:

```
▲ Update available
uzi 0.83.0  →  0.85.0

A newer release is available.

▸ Update now  (brew upgrade vtmocanu/tap/uzi-cli)
  Not now
  Don't remind me for 0.85.0
```

- **A Homebrew install** gets the "Update now" action for the formula that owns
  the running binary: `brew upgrade vtmocanu/tap/uzi-cli` for stable or
  `brew upgrade vtmocanu/tap/uzi-cli-rc` for the RC channel, even when it currently
  runs a stable version. These tap-qualified targets select uzi's stable and opt-in
  RC formulae. The action appears only once that **owning** formula installs the
  offered version or newer, as last read by the server's release check (every
  `UZI_RELEASE_CHECK_INTERVAL`, default `6h`; see [Update checks](updates.md)). An
  RC-owned install offered a newer stable is gated on `uzi-cli-rc`, not `uzi-cli`.
  When the formula is behind, unreadable or unknown, or the server is older and does
  not report formula versions, the prompt shows release notes only (Not now / Don't
  remind me, plus `Release notes: <url>`). The tap can lag the GitHub release, so
  this avoids offering an upgrade Homebrew cannot yet perform. Two consequences:
  "Not now" on a notes-only prompt is not reopened later in that session when the
  formula catches up, and "Don't remind me for `<version>`" also suppresses a later
  Update now for that version. A ready offer is not a promise: `brew upgrade` uses
  your local tap clone and your Homebrew auto-update settings, so it can still end
  in the not-reached message below. Choosing it exits the TUI and runs Homebrew in the foreground, so
  the source-build output and any failure stay visible. It does not force a tap
  refresh: Homebrew inherits `HOMEBREW_AUTO_UPDATE_SECS` and
  `HOMEBREW_NO_AUTO_UPDATE` from your environment. A zero exit from Homebrew is
  not yet success: uzi verifies that the formula-owned installed CLI is at least
  the offered version. If it is older, the command exits nonzero with
  `Installed CLI is vY; requested vX was not reached. Try again later.`
  (`vY` is installed; `vX` was offered). Verification errors also exit nonzero.
  On verified success it restarts the TUI on the new version, running the
  verified formula-owned binary with your original arguments (`--context` and
  the rest). If that restart fails, the command exits nonzero saying the update
  succeeded; run `uzi tui` yourself.
  For an eligible **stamped** binary whose formula ownership cannot be
  proven, including a manually built binary, the prompt shows release notes
  without an upgrade action. It uses the binary's stamped `-rc.N` suffix to
  choose the information channel.
- **A security release** renders as the filled amber andon band and is
  worded as a security update; a routine release stays quiet.
- **Gating mirrors** [the CLI-vs-server skew warning](#when-your-cli-is-older-than-the-server):
  shown only for a stamped release build (a `go build`/`dev` binary never
  prompts), and it honours the same off-switches — `UZI_VERSION_CHECK=0` and
  `--quiet`. A stable install never offers a prerelease (`-rc.N`); an RC-channel
  install offers whichever valid stable or RC release is newest, when newer than
  the running binary. An unknown owner running an RC build uses the same selection
  but only gets release notes, never a Homebrew action.
- **"Don't remind me for `<version>`"** is remembered per release version (a
  later release re-prompts anyway); **"Not now"** (or `esc`) just closes the
  modal for this session, with nothing persisted, and it shows at most once
  per `uzi tui` invocation either way.
- **An update installed outside the TUI** is detected after ownership is resolved,
  on each successful five-minute build-info poll while a newer release is offered.
  The local check runs even with the modal open, after "Not now", or for a dismissed
  version; the existing modal gates still apply. If the formula-owned installed CLI
  already meets or exceeds the offer, the modal closes and the footer shows the
  actual version: `v<installed> installed, restart uzi to use it` (a narrow terminal
  may shorten the hint). The running process keeps its old version until you restart
  uzi yourself. Unknown ownership remains notes-only and runs no installed-CLI subprocess;
  `UZI_VERSION_CHECK=0` and `--quiet` suppress these checks too.
- **This is a third axis**, distinct from `version`'s own `update … available`
  row and from the CLI-vs-server skew banner above: it compares this CLI
  binary against the latest *published* release, not the CLI against the
  *server's* running version. The CLI makes no network call of its own for
  it — it reads the release facts already riding the same `/api/version`
  response the TUI fetches for the footer skew readout.

### Three views

- **Board** (the default). Your own runs, refreshed on a poll — a live list
  doesn't need a socket per row, so this is the one screen that doesn't use
  the live channel. `[a]` toggles the factory-wide admin board (needs a
  `uza_` token; a `uzc_` token gets refused inline and stays on your own
  runs, never a crash). **The admin board isn't your own-runs list widened —
  it's a different shape**: active runs only (nothing completed), capped at
  500, no judge-verdict or usage columns (cost included), titled
  `▚▚ uzi · active runs` on screen so it never promises a row it can't show.
  A milestone-structured run (one planned from a gated issue run — `uzi run
  create` with no `--plan-file`) shows a compact `▰▱` milestone micro-bar
  between AGE and TITLE (one `▰` per
  reported-complete milestone, `▱` for the rest, or `–/N` text when nothing
  has been reported complete yet); the micro-bar is hidden on a narrow
  terminal, and the full breakdown is on the run detail view. **The
  in-progress milestone's cell blinks** `▰`/`▱` in the tungsten colour (the
  same warm accent as the done fill) on a half-second tick — a static `▱`
  frame renders instead when the terminal isn't interactive (a piped or
  offline render) or with `UZI_TUI_NO_BLINK=1` or `[tui] blink = false` set (a reduced-motion opt-out,
  read once at startup). The **selected row**
  additionally gains a second line naming the active lane's role, task
  label and age — the run's current activity, the same information [the run
  activity docs](./run-activity.md#milestones-and-the-now-line) describe for
  web and CLI. On your own board only, a right-aligned **COST** cell follows the micro-bar: `$N` in
  whole dollars (no cents, to keep the column width stable), `<$1` for a
  real sub-dollar cost, `$0` for metered zero, `n/a` for a legacy
  `subscription` or unreported run, and a blank cell for no recorded usage;
  it too is hidden on
  a narrow terminal, dropping right after the micro-bar does so the title is
  never squeezed. On your own board, a DONE row also shows its **run length**
  right after the AGE (which, on a DONE row, is how long ago it finished): wall
  time from the run's first start to its finish, so approval waits, limit parks
  and pauses count too. It is blank for a run that never started or has no
  finish stamp, and blank on active rows (the cell is reserved so columns line
  up). It is the lowest-priority column: it appears only from 111 columns (123
  with the account column, wider still when judge badges are shown) and is the
  first to go on a narrowing terminal. The DONE heading labels the two
  numbers `ended` and `took`, and the `?` legend explains them.
  `[h]` hides finished runs (completed/failed/cancelled),
  leaving the active and needs-you runs. The rows are grouped into three
  triage bands (NEEDS YOU, then ON THE FLOOR, then DONE) rather than one
  flat table. Failed and `needs landing` DONE rows use one dimmed red for
  their state tokens and issue links. On every DONE row, an `issues` judge
  badge uses that same dimmed red. Human-stopped state tokens and all DONE
  titles stay faint. When failures are present, the DONE heading adds a
  full-red `K failed` count over the filtered rows. Each row reads left to right as a
  `▌` andon strip and
  status glyph, the run id, the status WORD in its own colour (a stalled run
  reads `▲ stalled`, because health folds into the status token rather than
  a separate column), the AGE, the DONE run length, the milestone micro-bar, the COST cell, and
  the TITLE. There is no separate header row or full-width rule: each band
  heading carries faint lowercase column names over its columns (`age`, or
  `ended` and `took` on DONE, then `miles`, `acct`, `cost`, `title`, `judge`,
  `worker`; `judge` only on a band where some run has a verdict), shown only
  for visible columns and dropped where one would
  collide with the heading text; the run id, status and admin owner sit under
  the heading itself. The status cell fits the longest status word on
  screen and, where possible, leaves room for the heading's age label, capped
  at 14 columns; the remaining space goes to the title. The list windows to the terminal height so the wordmark and key
  legend stay on screen however many runs there are, with the visible run
  span (`lo–hi`) and a seven-day cost shown in the top-right summary
  cluster (`⚑ N · ✎ N · ➤ N · ⚿ N · ▲ N · $N 7d · T runs`). On your own
  board, `$N 7d` is the rounded `Last7Days.CostUSD` from the server's
  `GET /api/usage` response, covering the last seven days even when runs
  are outside the visible list window. A `+` after the dollar amount means
  the total is incomplete: legacy runs have no estimate, and unreported
  runs may contribute recorded partial costs;
  `$0+ 7d` can therefore appear. The cost segment is hidden while the
  initial fetch is pending, after a failed fetch, or when a fully metered
  total rounds to zero. It never appears on the admin/factory board. Each
  count segment is dropped when its count is zero, so a healthy factory
  reads simply `N runs`: `⚑` is the plan gate, `✎` a clarifying question,
  `➤` an interactive task waiting on your next follow-up, `⚿` a Codex run
  needing you to log in again (see [Codex account
  unavailable](run-recovery-wait.md#codex-account-unavailable)), and `▲` a
  stalled/looping/near-timeout run. The two-second board poll refreshes
  rows and their per-run COST cells, along with status, health, milestones,
  age and the judge verdict. The header's `7d` cost fetches separately on
  the 60-second side-fetch, manual refresh and board toggle. **A locked
  protected vault gets its own line** beside
  the per-token rate-limit strip under the wordmark — the strip is never
  hidden — matching the web SPA's "waiting for vault unlock": a quiet, faint
  `🔒 vault locked` hint (`[locked] vault locked` under NO_COLOR or a
  non-color terminal). When one or more of **your own** runs are actually
  parked on the lock, the hint escalates to a steady amber needs-you band
  instead: `▌ VAULT LOCKED · N runs parked — uzi vault unlock or the web app to resume`.
  On the admin/factory board the count is scoped to your own
  runs only — it never counts or names another user's locked vault. Either
  form is steady, never blinking, and clears on its own within about a
  minute of the vault unlocking; there's no dismiss. Off users have no lock
  indicator. If an older server omits mode or unlocked metadata, the existing
  fallback behavior is preserved. Protection toggles remain web-only; see
  [Vault choice](./anthropic-token.md#vault-choice). Unlocking itself is done
  outside the TUI, with `uzi vault unlock` or in the web app.
- **Run detail** (`[enter]` from the board, or `uzi tui <run-id>` directly).
  A left rail of agent lanes — the lead plus each live subagent, one lane per
  invocation, each with a status dot — beside the selected lane's transcript,
  rendered as markdown. Loaded plan messages show their full Markdown under
  a neutral **plan** header, without the 200-character compact fallback;
  normal transcript scrolling reaches the final line. The header does not
  imply approval. Paging and controls are unchanged, so this does not mean
  a complete plan history is automatically loaded. For version selection
  and diffs, use `uzi run plan` as described under [Commands](#commands).
  Lanes are built from the same per-invocation
  `agent`/`agent_instance`/`agent_label` attribution `run logs` prints; see
  [Run activity pane](./run-activity.md#lanes-one-per-actor-not-one-per-turn)
  for what a lane's dot means. The header's status tag folds in the run's
  cost beside the elapsed time — e.g. `● running · 41m · $9.55` (with cents,
  since a single run's precision matters); metered zero reads `$0.00`,
  legacy `subscription` and unreported runs read `n/a`, and nothing is shown
  for a run with no recorded usage.
  For a milestone-structured run the rail also shows a
  `MILESTONES {done}/{total}` block below the lanes, one row per approved
  milestone in order, marked `✓` reported complete, `○` not started, or —
  for a milestone in progress — a `◕` that blinks `◕`/`○` in the faint grey
  colour (the same colour as a not-started `○`; the row is told apart by the
  `◕` shape, its motion and a brighter title, never by colour), a static `◕`
  under `UZI_TUI_NO_BLINK=1`, `[tui] blink = false` or a non-tty render. The rail's eyebrow also
  carries a compact `▰`/`▱` micro-bar that blinks one cell per milestone in
  progress in tungsten, the twin of the board's, and names the in-progress
  milestone(s) after the count (e.g. `· m1, m2`, capped at two then `+N`).
  The count reads "reported complete", not verified: uzi shows
  what the run reported and does not itself check the work. The
  in-progress row also carries a **now line** beneath it — `↳ <role> ·
  <age>` plus its task label — the crew rail's own current-activity read.
  When the lead has attributed agents to one or more in-progress
  milestones, every attributed row instead carries its own `↳ <role>` line
  (its task label beneath), with the live `· <age>` shown only on the lane
  that uniquely matches the run's current activity; an in-progress row the
  lead did not attribute keeps its plain mark with no now line; see
  [Milestones and the now line](./run-activity.md#milestones-and-the-now-line)
  for the full rule. Directly above
  the ACCOUNTS block, a **SPEND** block shows the run's total cost (same
  cents formatting) over a token breakdown — `in` (input plus
  cache-creation tokens), `out` (output tokens), and a `cache` line with the
  cached-read token count and its share of the total input (`in` + `cache`)
  as a percentage; it's
  omitted for a run with no recorded usage. The rail itself doesn't scroll —
  it's clamped to the transcript's height — so when the expanded roster plus
  MILESTONES, SPEND, and the run's own account meters wouldn't all fit, the
  rail folds the crew list by itself down to a count caret (`N ▸`, N being the
  lane count) plus the selected lane, keeping those blocks on screen; a
  roster that fits stays expanded (`▾`). Pressing `c` overrides the automatic
  call for that run — folding an expanded rail or unfolding a folded one —
  and the override sticks until the run is reopened, which returns it to the
  automatic behaviour.
- **Review overlay** (`[v]` from run detail). The judge's verdict, summary,
  and recommendations, with the same resolve/dismiss/undo triage described
  under [Reviewing and triaging from the CLI](#reviewing-and-triaging-from-the-cli).

### Workers and the floor fleet summary

Press `2` for the workers list. Rows put danger first, then warnings,
information, and workers with no attention item; names break ties. Selection
stays on the same worker when a refresh changes the order. `/` filters names
case-insensitively. Blank lines separate the column header and selected-worker
readout; at 120 columns the readout uses one clamped line, with separate items below
120. Press `?` for the disk and state legend.

At 80 columns the list shows name, state, kind, run occupancy, and attention.
At 120 columns, including in split view, it adds CPU, memory (used/total when
a limit is reported),
worst disk reading (label, usage bar and percentage), version, and heartbeat
age. Factory scope adds owner: `you` for your workers, otherwise the email
local part. Versions expand to the longest filtered value, capped at 18 cells
including an upgrade marker (`↑` outdated, `✕` failed). Offline resource
readings are faint and marked `~` as stale.

Floor and workers share a fleet summary on the title line's right edge:
worker count, online count, slots in use, unknown capacities, holds, drains,
cordons, and workers needing attention. It drops optional segments as space
shrinks; when its shortest form cannot fit beside the title, it uses a separate
line. Factory scope labels it `factory workers`. Occupancy is not spare
capacity: holding, draining, and cordoned workers may not take new work.
A `?` cap means unknown advertised slots. Only danger and warning items count
as needing attention; a lease or lone chat is information. Disk percentages
are visual cues; DinD and inode readings are display-only.

Press `enter` or `→` on a worker to open its full-screen detail. Below the tab
strip, `worker ›` introduces its name, state, and kind; faint uptime and
heartbeat share that line when they fit, otherwise appear below. Unknown
uptime and heartbeat values are omitted; offline workers with a heartbeat
show its age.
The lowercase sections are `attention`, `reported runs`, `resources`, and
`configuration`. Attention explains upgrade failures, unpublished-work holds,
outbox queues, and pending outcomes. Reported runs show issue/title and engine
when cached, otherwise a short run ID, followed by worker phase, cached run
stage, and claim generation. `enter` or `→` opens the selected reported run
even when it is not cached; an invisible run shows `run not visible`.

Resources show `?` for missing readings or a null limit; process samples cover
only the worker process. Data, nix, and DinD use usage bars and percentages;
reported inode percentages sit alongside them. Healthy readings use normal
ink, 75–89% uses warning colour, and 90% or more uses alarm colour. Offline
readings remain faint. DinD and inode readings are display-only. The largest
reported HOME appears on one line with its sample age and `≥` for a truncated
measurement (a lower bound). Configuration shows version and upgrade target,
capabilities (`none` when empty), declared template and any reported drift,
effective token mode,
kind, and ephemeral lease. Reported runs do not establish an ephemeral
worker's binding.

In run detail, uppercase `W` opens the run's worker; lowercase `w` keeps its
existing rework action. A run without a worker shows `no worker yet`.
`esc` from a reported run returns to its worker, and `esc` or `←` from the worker
returns to the original list or run. Cross-links retain one original return
target, including its originating pane, rather than a navigation history.
Returning to a run starts a fresh session: it fetches the current run and
newest transcript tail, opens a new stream, then fills older history in the
background. It does not restore loaded transcript state. The reported-run
preflight fetch supplies the initial run DTO without a second initial fetch.
Opening a PR from a run and returning also starts a fresh run session.

At 120 columns floor rows include a faint worker cell; below 120 it is omitted.
A missing name reads `no worker yet` on a non-terminal run and `—` on a
completed, failed, or cancelled run. The floor run summary (cost, count, and
visible row range) sits right-aligned with the account meters, or on its own
line when space is insufficient.

The floor state word distinguishes `checking`, `reworking`, `compl blocked`,
`xchecking`, and plan-gate cross-check outcomes (`xchk revise`, `xchk blocked`,
`xchk n/a`). Each has a one-cell glyph and a word, so the meaning survives
`NO_COLOR`. A run's detail names its completion phase and any live plan or
advisory code cross-check on separate lines; `uzi run get` prints a
`CROSS_CHECK` row while either check is live. The detail read refreshes this
presence from the server rather than keeping a board snapshot. A held
completion-blocked run appears under NEEDS YOU and has its own `‖ N` count in
the floor summary, since it needs an owner decision.

The floor summary, workers list and worker detail share one request chain,
polling every 5s while any is visible, including an unfocused top pane.
Failures back off to at most 60s and keep the last snapshot. Polling pauses
in run, PR and CI run detail and help; returning fetches immediately.
`r` refreshes immediately.
On the floor or workers list, `a` toggles their shared own/factory scope.
Factory scope needs a `uza_` admin token and adds owners and server-reported
disk pressure; a denied request returns both views to your own scope.

### The forge screens: `pulls` and `ci`

The tab strip reads `▚▚ uzi · floor  workers  pulls  ci`, without numeric
key hints. `?` help still lists the `1`–`4` shortcuts.
The two forge screens are both
read straight through the API's stored forge connection PAT: no `gh`, no
personal token, no leaving the terminal to see whether a PR went green.
In either layout, `tab` cycles floor → workers → pulls → ci → floor;
`shift+tab` reverses the order and `1`–`4` jump directly. Both forge lists scope to one repo at a time — `R` cycles
your enabled repos (hidden when only one is enabled), defaulting to the
repo of your newest run — and `/` filters a list by title, branch, author,
or workflow name.

- **`pulls`** lists every open PR/MR on the scoped repo, banded **NEEDS
  YOU** (changes requested, or a conflict), **IN FLIGHT** (a draft, or a
  review still pending), and **READY** (approved, or no review required,
  with no conflict). Each row carries a review cell, the branch, the title,
  and a `↳ <run>` link when a uzi run opened it; per-check counts live in the
  PR view, not the list row (the list read carries no per-check detail). Polls
  every 10s.
- **`ci`** lists the repo's CI/workflow runs, banded **RUNNING**,
  **FAILED**, and **RECENT**, each row carrying a `▰▱ done/total` jobs
  micro-bar while it's running. Like the board, each band heading carries
  faint column names over its cells: `event`, `branch`, `status`, then
  `elapsed` (RUNNING) or `took` (finished bands) for the run time, `title`,
  and `jobs/age` (RUNNING: the jobs bar, or the age before jobs report) or
  `age` (time since the run was triggered), following the columns shown at
  the terminal's width. On a forge version with no Actions/CI-runs
  API it degrades to a one-line notice instead of an empty list. Polls
  every 10s.
- **PR view** (`enter`/`→` on a `pulls` row) drills into one PR: CHECKS
  (failing → pending → passed → skipped, each with its description and
  elapsed time — `↑↓` moves the cursor and shows the selected check's URL),
  REVIEWS (the latest state per reviewer), and MERGE (conflicts, required
  checks, the blocked reason). Re-polls live every 5s, with a `● live · 5s`
  header state and `re-polled Ns ago`.
- **CI run view** (`enter`/`→` on a `ci` row) drills into one run's JOBS,
  expanding the selected job's steps beneath it (GitHub Actions only —
  GitLab and Forgejo jobs carry no steps). Same 5s live re-poll.

A rate-limited forge read draws `~ rate-limited · retry in Ns` in the
header in place of an error and keeps polling once the wait is over — the
same per-connection budget `FORGE_INTERACTIVE_RATE_MAX` documents in
[Configuration](./configuration.md). `esc` (or `←`) backs a drill-in out
to the list it opened from; `esc` on a forge list returns to the floor. The
run detail view above gains its own cross-link into this: `m` opens the PR
view for that run's merge request, when it has one.

### Split view on a tall terminal

With the default `auto` setting, a terminal at least 80 columns wide and
tall enough shows the floor on top and the scoped repo's CI list below it.
The top pane can show floor or workers; the bottom pane can show pulls or CI.
The top title keeps `floor · workers` visible; the bottom separator keeps
`pulls · ci` visible and names the repo. The fleet summary stays on the title
line whichever top tab is selected. Account meters and the floor run summary
appear only with floor on top. The footer is shared.
The bracketed label (`[floor]`, `[workers]`, `[ci]`, or `[pulls]`)
shows which pane has focus. Both visible lists keep refreshing. Press `tab`
to cycle floor → workers → pulls → ci → floor, or `shift+tab` backwards.
`ctrl+w` switches focus between the selected top and bottom tabs;
`1`/`2` select floor/workers on top, and `3`/`4` select pulls/CI below.
`esc` from the bottom focuses the selected top tab. `R` cycles the scoped repo when
the bottom pane has focus. Run, worker, PR, and CI run detail open full-screen;
`enter` or `→` on a top-pane worker opens its detail, and `esc` or `←` returns to the
originating pane with its tab, selected worker and focus.

Press `s` on a list to collapse the split to its selected top tab (floor or
workers) for this session; press it again to restore the split when the
terminal is large enough. A resize that makes the terminal too small also
collapses to that top tab. Both tabs, cursors, filters, and the scoped repo
are kept for the next split, while the top tab takes focus after collapse.
The split enters at 43 rows (`minHeight + 2`) and leaves below 41 rows
(`minHeight`), avoiding a layout flip on a one-row resize. The 41-row minimum
includes the fleet summary and is derived from the
shared header, separator, footer, each pane's worst-case headings and
spacers, and eight actual list rows per pane; the layout changes only on
a resize. If the
terminal is too small, `s` shows `terminal too small to split` and keeps
the current layout. Split hints and size notes yield to the existing keys
and version readout when the footer is too narrow.

To keep the full-screen lists at every terminal size, set this in
`~/.config/uzi/config.toml`:

```toml
[tui]
split = "off"
```

`split = "auto"` is the default; `auto` and `off` are the supported values.
The `off` setting also disables `s`. `uzi tui --demo` and
`uzi tui --sketch` use `auto` regardless of this setting.

The run detail's left rail grows with the terminal: about a fifth of its
width, at least 26 columns and at most 44, so milestone titles, crew labels
and the now line truncate less on a wide terminal. Once the terminal is
92 columns or wider the transcript always keeps at least 60 columns; below
that the rail stays at 26 columns. Three more `[tui]` keys tune the detail view:

```toml
[tui]
milestone_numbers = true   # default false
rail_min_width = 36        # default 26
blink = false              # default true
```

- `milestone_numbers = true` prefixes each rail milestone title with its
  position in the approved list (`M1`, `M2`, …, right-aligned once there are
  ten or more), and the `MILESTONES` header names the in-progress milestones
  by the same positions (`· M2`) instead of their ids. When the run already
  wrote the same number at the start of the title (`M3 `, `m3 - `, `M3:` on
  the third row), it is dropped so the row is not doubled. A different
  number stays, so a plan numbered from zero reads `M1 M0 investigation`
  and the run's own numbering is never hidden. A word that merely starts
  with a number, like `M3Migration`, is left alone. The board row is
  unchanged.
- `rail_min_width` raises the rail's floor, and may exceed the automatic
  44-column cap. The 60-column transcript minimum still wins on a terminal
  too narrow for both. Values below 26 are rejected.
- `blink = false` pins the static frame instead of the half-second blink of
  in-progress milestones, the same reduced-motion opt-out as
  `UZI_TUI_NO_BLINK=1`. Either one turns the blink off; `blink = true` does
  not override the environment variable.

An invalid value for any `[tui]` key stops `uzi tui` with a usage error
naming the key. Like `split`, these keys are ignored by `--demo` and
`--sketch`.

### Keybindings

```
←/→, h/l, tab detail: focus the crew rail / the transcript (h/← rail, l/→ transcript; tab cycles). Detail opens focused on the crew rail.
j/k, ↑/↓     move within the focused pane (board: row · detail: between agents on the rail, or scroll the transcript)
g            detail: follow live — re-attach and jump to the newest output (live runs only)
c            detail: fold / unfold the crew list; it also folds by itself when MILESTONES/SPEND/ACCOUNTS would not fit
enter / →    open the selected run (board), worker (workers), or reported run (worker detail)
←            worker detail: return to its originating list or run
W            open the run's worker (run detail; lowercase w still reworks)
/            filter the board or workers list
a            toggle shared own/factory scope (board or workers; admin token required)
h            hide finished runs — completed/failed/cancelled, keeps active + needs-you (board only; no-op on the admin board)
p            order ON THE FLOOR highest progress first; press again for the default order (board)
r            refresh
v            open/close the review overlay (detail)
f            start a follow-up (detail, owner only)
y/n          approve/reject, at a plan gate (detail, owner only)
x            cancel the run, asks to confirm (detail, owner only)
esc          back out / dismiss
?            this help
q            quit immediately; ctrl+c asks to confirm, and a second ctrl+c quits at once
```

The run detail view has **two focusable panes**: the crew rail (one lane per
agent) and the transcript. `←`/`→` (or `tab`) move focus between them; the
focused pane is drawn bright, the other dimmed. `↑`/`↓` then act *within* the
focused pane — moving the agent selection when the rail is focused, scrolling
the transcript when it is. A run opens focused on the crew rail.

The transcript **follows live** (tail -f): while a run is producing output the
transcript auto-tails the newest frame and shows a `⇣ following` badge.
Scrolling up detaches it — the badge becomes `⏸ N new · g ⇣` (N is how many
lines are below the fold) and the view holds still so you can read — and `g`
(or scrolling back to the bottom) re-attaches and jumps to the newest output.
Only a live run follows; a finished run's transcript is static.

Note what isn't here: there's no `[a]`-for-approve —
early drafts of this feature used it, but `[a]` doubling as admin-toggle
*and* approve would put "approve a plan" one keystroke from `[x]` cancel on
a live run, so approve/reject moved to `y`/`n` and `a` stayed admin-only.
`[q]` quits immediately; `ctrl+c` asks first (so a stray `ctrl+c` can't drop a
watched run), and a second `ctrl+c` is the escape hatch when the confirm
prompt itself is what's stuck.

**A run parked on a clarifying question (`awaiting_input`) has no in-TUI
composer** — it renders the same "blocked on a human" waiting treatment a
plan gate gets, but `y`/`n` don't apply to it. Answer from another terminal
with `uzi run answer <id>` (see [Commands](#commands)), from the web run
view, or from Slack; the TUI picks the change up on its next refresh.

The list screens and forge drill-ins (PR view, CI run view) use these
navigation bindings:

```
tab          floor → workers → pulls → ci → floor (both layouts)
shift+tab    cycle backwards through the same list order
ctrl+w       split: switch focus between the selected top and bottom tabs
1 / 2 / 3 / 4  focus floor / workers / pulls / ci
s            collapse or restore the split for this session (list screens)
R            cycle the scoped repo (forge list focused; hidden with one enabled repo)
enter / →    open the selected row (pulls → PR view · ci → CI run view)
←            back out of a drill-in (PR view, CI run view) to its list — the symmetric partner of →
↑ / ↓        move the cursor (PR view: over CHECKS · CI run view: over JOBS)
u            open the PR's linked uzi run (pulls row, PR view; shown only when linked)
w            rework the linked run (pulls row, PR view; shown only when linked)
f            fix ci: queue a CI-fix run for the branch (pulls row, PR view, CI run view)
m            detail: open the PR view for this run's merge request (when it has one)
esc          back: a drill-in returns to its list, a list returns to the floor
```

`f` means something different here than in the run detail table above — a
follow-up there, "fix ci" on the forge screens that bind it — but the two
views never overlap, so the key never carries two meanings at once. `u` and
`w` drop out of the legend on a PR with no linked run. A `ci` list row offers
no row actions (just `enter` to drill in); `f fix ci` lives on the CI run
view, where the run's branch is known.

### Steering is run-level, not per-agent

The steer bar sends `follow_up`, `approve_plan`, `reject_plan`, or `cancel`
to the **run** — there's no wire to whisper to one live subagent. The lane
rail is where you *watch* per-agent activity; the run (and its lead, who
then directs its own subagents) is what you *steer*. A queue indicator
above the bar (queued, received, routed, included in a prompt) reflects the same steer queue `uzi run inputs`
prints.

### Who can steer what

The steer bar only appears when you own the run — an admin who opens
someone else's run through `[a]` sees the transcript, lanes, and review
render normally, but the steer bar and queue indicator are replaced with a
one-line reason instead of controls that would 404. Ownership is checked by
asking the server (the same read the steer write itself scopes by), not by
comparing ids client-side, so the two can't drift apart.

**`uzi tui <chat-run>` opens and is read-only, on purpose.** Chat runs never
appear on the board — you can only reach one by id — and the TUI always
suppresses the steer bar for `kind=chat`: a chat follow-up is a
forge-minting action that belongs to the web's guarded, cookie-only chat
surface, and the plain run-input write doesn't know to keep a raw follow-up
out of it. Watching a chat run's transcript and lanes still works.

### The live channel and degradation

Run detail subscribes to the same `/api/ws` hub the web run view rides,
now reachable with a Bearer CLI token (`uzc_`/`uza_`) as well as a browser
session — that's the one backend change this feature needed; per-run
authorization (owner-or-admin) and the socket's origin check are both
unchanged. If the socket can't be opened or drops, the view falls back to a
plain 2s REST poll — the same cadence `run logs --follow` uses — and says so
on screen rather than freezing silently. A non-TTY stdout is refused up
front, before anything tries to draw (see above).

## Reviewing and triaging from the CLI

`uzi review` reads a run's judge output and sets the same **Mark done** /
**Dismiss** triage the [run judge](./judge.md#triage-resolve-dismiss-and-count)
page does, from the terminal:

```sh
uzi review show <run-id>                                    # verdict + recommendations + triage
uzi review resolve <run-id> <rec-id>                         # mark a recommendation done
uzi review dismiss <run-id> <rec-id> --reason wont-do        # valid, not worth doing
uzi review dismiss <run-id> <rec-id> --reason not-an-issue   # false positive
uzi review undo <run-id> <rec-id>                            # clear a disposition
uzi review stats [--json]                                    # your triage tally, across all runs
uzi review file <run-id> <rec-id>                            # file this recommendation as a forge issue
uzi review file <run-id> <rec-id> --repo <repo-id>           # file against a specific repo (ambiguous default)
```

`show` is one run. `backlog` is every recommendation across **all** your runs,
deduped by `(category, target)`, so a recommendation open in two of the five
runs it recurs in is a single row reading `2 open of 5 runs` (`5 runs, all
settled` once none are open) — the terminal form of the
[Judge menu](./judge-menu.md):

```sh
uzi review backlog                                           # what still needs triage
uzi review backlog --bucket all --json                       # settled groups too, for an agent
uzi review backlog --run <run-id>                            # only coordinates that recur in that run
uzi review backlog --category improve_uzi,install_worker_tool  # only these recommendation labels
uzi review resolve --category <c> --target <t>               # mark the whole group done
uzi review dismiss --category <c> --target <t> --reason wont-do
```

`--category` narrows `backlog` to one or more recommendation labels. It is
multi-value — pass a comma-separated list (`--category improve_uzi,install_worker_tool`)
to show groups in *any* of the named labels — and server-validated: an unknown
label is a usage error (exit 2), never a silently empty list, exactly like an
unknown `--bucket`. An empty or omitted `--category` means all labels. The valid
labels are `enable_tool`, `install_worker_tool`, `adjust_template`, `improve_agent`,
`add_agent`, `improve_uzi` and `cost_efficiency`. Like `--run` (and unlike `--bucket`), the label
predicate is applied *before* the server's row cap, so narrowing by label makes
truncation less likely to bite; it composes cleanly with `--bucket`. Note this
`backlog --category` is a **distinct** flag from the `--category` on
`resolve`/`dismiss`: there it is one literal group coordinate to act on, here it is a
multi-value label filter.

Three things to know before acting on a group action's output:

- **`updated` counts coordinates, not recommendations.** One review can carry
  the same `(category, target)` twice and both share a single disposition row,
  so dismissing a group of 5 can correctly report 4.
- **`updated: 0` succeeded and wrote nothing.** The `--json` field itself is
  `0` for three different causes, but the printed message no longer treats
  them as one answer: when the write's own re-read comes back untruncated and
  still holds the coordinate, it says **"that coordinate is already
  settled"** — that's your own data, so naming it leaks nothing. A coordinate
  that's misspelt and one belonging to another user still give the identical
  **"no open member of yours matched"** message; the server refuses to tell
  those two apart on purpose (distinguishing them would let you enumerate
  which coordinates exist for other users), and a truncated re-read folds
  "already settled" back into that same ambiguous message too, since a
  settled coordinate can simply have fallen outside the read window. Re-read
  `backlog` if the message doesn't already tell you which case you're in.
- **`truncated: true` means a missing group is unknown, not settled** — the row
  cap applies before grouping, so a surviving group's counts can be understated
  too. Narrow with **`--run <run-id>`**: the anchor is the only filter applied
  *before* the cap, so it is the only one that changes what gets cut. `--bucket`
  filters the surviving rows and cannot reach the missing ones. The `triage` tally is exempt: it's the canonical all-time aggregate and
  matches `uzi review stats` and the web nav badge exactly.
- **When the write's own re-read is truncated, the CLI prints the `--run`
  remedy for you** — one ready-to-paste `uzi review backlog --run <run-id>`
  line per run *this call actually settled* (read off the write's own record,
  never off the truncated re-read), not a placeholder to fill in yourself. An
  empty result from following one of those lines is the answer, not a dead
  end: nothing on that run is still un-triaged. If the follow-up read is
  itself cut, it prints its own truncation warning above the listing, so an
  empty result with no warning above it is complete. `--json` on the
  *original* write call is the only complete record of what that call did;
  neither `--bucket` nor a later re-read can reconstruct it.

Passing only one of `--category`/`--target` is a usage error (exit 2). An empty
half is a literal empty string, not a wildcard, so sending it would report a
successful no-op.

`uzi review file <run-id> <rec-id>` files one recommendation as a real forge
issue on **your own** connection. Title and description are server-templated
defaults from the same draft the web filing UI shows — the CLI files the
defaults; editing the draft before filing stays a web action. A successful
file records the issue under the review's `filed_issues` and moves the
recommendation to the `filed` bucket. `--repo <repo-id>` overrides the draft's
default repo; when the default is ambiguous and no `--repo` is given, the CLI
prints the server's picker note and exits with a usage error (exit 2) rather
than guessing. Exit 5 if the recommendation is already filed or mid-filing,
exit 4 if the run or recommendation is unknown or not yours. There is no
group form — filing is one issue per recommendation, matching the web; only
`resolve`/`dismiss` have a `--category`/`--target` group shape.

`<rec-id>` is the short, git-style id `show` prints as the first column of
each recommendation (or the full UUID from `--json`); an unambiguous prefix
resolves against the run's **current** review, so you can paste straight out
of `show`'s output. An ambiguous prefix is a usage error (exit 2, "use a
longer id"); an id that matches nothing is a not-found (exit 4) with a
refresh hint — the review may have changed under a re-judge.
`dismiss` requires `--reason wont-do` or `--reason not-an-issue`; anything
else is a usage error (exit 2), raised before any request is sent. `undo` on
a recommendation with no disposition is treated as already-undone (a
friendly line, exit 0), not a failure.

`uzi run review <id>` still works — it's a hidden, deprecated alias for
`uzi review show <id>`.

**The mutation verbs are owner-only, whatever the token.** A `uzc_` token
drives `resolve`/`dismiss`/`undo`/`stats` on its own runs, same as clicking
the buttons yourself. A read-only `uza_` token can `show` anyone's review
(the same admin reach other judge reads get) and `stats` always reports the
token owner's *own* tally, but the read-only ceiling still holds for writes:
the **per-run** `resolve`/`dismiss`/`undo` against **another** user's review is
refused (exit 4, not found), exactly as for a non-admin `uzc_` token. On its
**own** runs, though, a `uza_` token can triage same as any owner — the
ceiling blocks reaching into someone else's review, not every write
everywhere.

The **group** form is owner-only too, but it refuses *silently* rather than
with a 404, and the difference is a contract, not an oversight. Its unit is a
`(category, target)` coordinate, not an id, so there is nothing to report as
not-found: another user's coordinate simply resolves to zero of *your* rows and
comes back `200`, `updated: 0` — the same answer a misspelt coordinate gives
(an already-settled coordinate of your own is told apart by its message; see
above). That indistinguishability between "misspelt" and "someone else's" is
the point; a per-item outcome would rebuild exactly the existence oracle the
404-on-everything rule removes. Don't read `updated: 0` as an error, and don't
read it as success either.

## Incidental findings: `uzi findings`

While a worker implements a PRD it sometimes notices a bug **outside** the task at
hand — a leaked ticker in a sweeper it read on the way past, a retry that can never
succeed. Rather than smuggle an unrelated fix into the run's MR or drop the
observation, it flags an *incidental finding* without stopping its turn. Nothing
reaches the forge until you act: the findings collect into a per-repo backlog,
deduped by `(repo, location)` across runs, that you triage from the terminal the same
way as the [judge backlog](#reviewing-and-triaging-from-the-cli).

```sh
uzi findings list                                            # what still needs triage
uzi findings list --bucket all --json                        # filed, done and dismissed too, for an agent
uzi findings list --repo <repo-id>                           # one repo
uzi findings list --run <run-id>                             # coordinates that also occur in that run
uzi findings draft <finding-id>                               # preview one issue without filing
uzi findings draft <finding-id> <finding-id> ...              # preview one grouped issue
uzi findings file <finding-id>                               # file a forge issue from a coordinate
uzi findings file <finding-id> <finding-id> ...              # file ONE issue for several coordinates
uzi findings file <finding-id> --send-to-uzi                 # file and request run labels
uzi findings file <finding-id> <finding-id> ... --send-to-uzi # same for a group
uzi findings release <operation-id> --confirm-no-issue       # free a group filing that never confirmed
uzi findings dismiss <finding-id> --reason wont-do           # valid, not worth doing
uzi findings dismiss <finding-id> --reason not-an-issue      # false positive
uzi findings resolve <finding-id>                            # mark it done yourself
uzi findings undo <disposition-id>                           # undo a done or a dismissal
uzi findings stats [--repo <repo-id>]                        # your triage totals, across your repos
```

`list` prints one row per `(repo, location)` coordinate, grouped by repo, carrying
the actionable `finding_id`, the latest title, `seen in N runs`, and a state — a
dismissed row shows its reason (`Dismissed · Won't do` / `Dismissed · Not an issue`), a
coordinate you marked done yourself reads `done`, and one the issue-close sync settled
(below) reads `Done via #N`. The
`open_count` (what still needs triage) prints as a meta line and rides the `--json`
envelope. `--bucket` filters by disposition and defaults to `to_file`; `filed`,
`done`, `dismissed` and `all` show the rest. `--repo <repo-id>` (from
`uzi repo list`) and `--run <run-id>` narrow the list. As with `review backlog`, an
unknown `--bucket` is a usage error (exit 2), never a silently empty list, while a
well-formed but foreign or unknown `--repo`/`--run` returns an **empty list** — no
existence oracle — rather than a 404.

`draft` previews the server's issue draft without filing. Give it one finding id,
or several ids that collapse to one `(repo, location)` coordinate, for the single
finding draft. For multiple coordinates it fetches the group draft using their
distinct disposition UUIDs from one repo; the server orders group members by
disposition UUID. Older evidence ids resolve to the same coordinate and duplicates
count once; each id in a multi-id call needs a triage record. At most 50 distinct
ids can be previewed. The human output is the title, a blank line, then the body;
`--json` returns the exact server draft DTO, including its labels. A group
preview omits the filing-time operation marker, and filing may trim evidence at
a UTF-8-safe boundary to make room for it. Draft labels are suggestions: the
group draft includes assembled labels, including the mandatory marker label,
but unedited CLI filing sends only the explicit ids and the server applies its
mandatory marker label. Use explicit ids with `file`; there is no `--run` shortcut.

`file --send-to-uzi` requests the configured run-eligibility label
(`UziLabel`, default `uzi`) and autopilot label (`AutopilotLabel`, default
`autopilot`) for either a single or grouped filing. The server appends them,
deduplicated, after the mandatory finding marker and sanitized, capped explicit
labels, without displacing accepted explicit labels. Omitting the flag keeps
filing unchanged. Stored agent suggestions do not automatically attach; manual
label selection in the web draft remains available.

In human output, a confirmed issue filed with the flag also prints
"Queued for uzi: starts on the next sync if autopilot is on", followed by
"Starts automatically when autopilot is enabled in Settings and the forge identity matches; otherwise this only labels the issue for uzi."
An uncertain group result without a confirmed issue prints no queued confirmation;
the pending-operation and release guidance below still applies. JSON output keeps
the existing result DTO.

This is a label request evaluated on the next normal repo sync, not a guaranteed
run or an autopilot opt-in. The repo owner's connection PAT supplies the forge
issue author and label-event actor, which need not match the browser user.
The owner must already have autopilot enabled and a nonempty `human_username`
matching the event adder or, as fallback, the issue author; repo ownership and
opt-in alone do not suffice if both mismatch. A consent refusal records the
event and attempts one explanatory comment, leaving manual **Start run**
available. Enabling autopilot after a handled refusal requires removing and
re-adding its label. A missing current label-add event waits without a run or
comment. Existing credential, harness, active-run, open-PR and description-size
checks remain in force. See [sending a finding to uzi](./findings.md#sending-the-filed-issue-to-uzi)
and [Autopilot](./autopilot.md).

`file` turns one coordinate into a real forge issue on **your own** connection. The
title, description and labels are assembled server-side from the stored, sanitised
finding plus a mandatory marker label, so the CLI files the defaults — editing the
draft before filing is a web action. It prints the created issue's number and URL;
`--json` returns `{issue:{iid,web_url,title}, warning?}`, where a `warning` means the
issue was created but its local record could not settle (a success with a note, still
exit 0), not a retry signal. Filing a coordinate that is already filed or mid-filing
is a conflict (exit 5); an unknown or foreign `<finding-id>` is not-found (exit 4).

`file` also takes several ids of one repo and files **one** issue for all of them, with
each finding linked to it. One id takes the single-file path above. With two or
more ids (even the same id repeated), each distinct id's draft is fetched first and
resolved to its coordinate (older evidence ids included); duplicates count once. An id
with no triage record yet is a usage error (exit 2) and nothing is filed, even if it is
the only coordinate left; to file an untriaged coordinate, pass its id alone. Only when
every id resolves to one coordinate does the call fall back to the single-file filing.
At most 50 distinct ids per call. It is all or nothing: if any chosen
coordinate is already filed, dismissed or held, the call is a conflict (exit 5) and
stderr lists the `pending operation <op>` ids holding them. `--json` returns
`{operation_id, disposition_ids, phase, issue?, warning?}`, the issue plus the linked
disposition ids. If the filing cannot be confirmed (HTTP 202) the CLI prints the
operation id and a release hint and exits 5; the issue may still exist. uzi's repo sync
settles the group on its own once it finds the marked issue; that happens on the
periodic full (reconcile) sync and on a manual board Refresh. If it does not, check the
forge and, only once the operation's deadline has passed and no such issue exists, run
`uzi findings release <operation-id> --confirm-no-issue`. The flag is required: without
it the command is a usage error (exit 2), and an operation that cannot be released yet
or is unknown exits 5 or 4. Held rows show `pending group <op>` as their state in
`uzi findings list --bucket all`. Closing the filed issue on the forge marks every member
Done, as for a single finding; `undo` stays per finding.

`dismiss` triages a coordinate to `dismissed` so it stays gone and does not re-nag
across later runs (`not-an-issue` is a false positive, `wont-do` is valid-but-skip).
A missing or invalid `--reason` is a usage error (exit 2) raised before any request is
sent; a coordinate that is not dismissable (already filed, being filed, or already
dismissed) is a conflict (exit 5), and an unknown or foreign id is not-found (exit 4).

`resolve` is the twin of [`review resolve`](#reviewing-and-triaging-from-the-cli): it
marks a coordinate **done** yourself, the human counterpart to the issue-close sync
below. It works from `to_file`, `filed`, or `dismissed` (a done from `dismissed`
replaces the dismissal; resolving a coordinate the sync already set — `Done via #N`
— converts it to a human done rather than re-asserting the sync verdict). The only
refusal is a coordinate whose issue is currently being filed — a conflict (exit 5);
an unknown or foreign id is not-found (exit 4). It prints the disposition id `uzi
findings undo` takes; `--json` returns `{finding, status, disposition_id}` — no other
keys, so read the disposition id off there rather than off `list`'s table.

`undo` reopens a dismissed or done coordinate. From `dismissed` it goes back to
`open` (the To triage bucket); from a done it exposes `filed` if the coordinate has a
filed issue, otherwise `open` — it never restores a dismissal a done replaced. It keys on the
coordinate's `disposition_id`, **not** the `finding_id` the human `list` view and
`file`/`dismiss`/`resolve` use — `disposition_id` is always present (a dismissed or
done coordinate can outlive its own evidence, while `finding_id` goes nil once that
evidence is gone), so read it off `--json`, not off `list`'s table. A coordinate with
no disposition to undo — unknown, foreign, or never dismissed or done — is treated as
already-undone: a friendly line, exit 0, never a crash.

`stats` prints your Findings triage totals (total, to triage, filed, done, dismissed,
false positives) across every repo you own; `--repo <repo-id>` narrows it to one (a
foreign or unknown id is an all-zero tally, never a 404). `--json` emits the raw
totals object. It's the same number the web nav badge and the Findings tabs show for
the same repo scope.

`<finding-id>` is the id `list` prints as the first column of each coordinate; paste
it straight into `file`/`dismiss`/`resolve`. Treat `location`, the title and `repo_path` as
untrusted free text (they are agent-authored): render them as data, and branch only
on the `status`/`bucket` enums.

## Model providers: `uzi provider`

A [model provider](./providers.md) is a named gateway with its own key and model map: an
Anthropic-compatible one for the Claude engine, or a Responses-compatible one for the Codex
engine. The CLI manages the parts that never handle a credential:

```sh
uzi provider list                              # NAME, ENGINE, URL, AUTH, MODELS, KEY, TEST, RETIRED, MANAGED BY
uzi provider create --name corp-gw --base-url https://gw.example.com/anthropic \
  --model haiku=corp-haiku:200000 --model sonnet=corp-sonnet:200000
uzi provider create --engine codex --name code-gw --base-url https://gw.example.com/openai \
  --model default=gw-model-a:200000 --model gpt-6-sol=gw-model-b:200000
uzi provider edit corp-gw --name corp --model haiku=corp-haiku:200000
uzi provider create --name corp-gw2 --base-url https://gw.example.com/anthropic \
  --model haiku=corp-haiku --model sonnet=corp-sonnet \
  --model-effort haiku=off --model-effort sonnet=high   # per-model reasoning effort
uzi provider test corp                         # auth, tool-call and effort results, separately
uzi provider test corp --effort high           # check a named effort level
uzi provider retire corp
uzi provider use corp                          # select as the source of the provider's own engine
uzi provider use --none --engine claude        # clear one engine's source (or --engine codex)
```

`<name|id>` matches an id exactly or a name without regard to case. `create` needs `--name`,
`--base-url` (exactly one of the URLs your operator allowed; `uzi provider list --json` shows
them as `allowed_base_urls`) and a model map with its required key. `--engine` is `claude`
(default) or `codex`. `--auth-style` is `bearer` (default) or `x_api_key`; a Codex provider
accepts `bearer` only. `--model` is `alias=model[:context_window]` and repeatable; `edit --model`
replaces the whole map. A trailing `:0` stays part of the model id; any other all-digit suffix
after the last colon is read as the context window.

`--model-effort alias=LEVEL|off` is repeatable on `create` and `edit` and sets the reasoning effort
of one mapped model. `LEVEL` is `low`, `medium`, `high`, `xhigh` or `max` and replaces only uzi's
built-in default for that model: any explicit choice (a run override, a template pin, your
saved preference, an eval pin) still wins. `off` sends no effort for that model whatever was requested. Without the flag
the run's own effort applies. The alias (matched without regard to case) must also be given with
`--model`; an alias with no `--model`, a repeated alias, a value without `=` and a value other than
the six words are usage errors (exit 2), and so is the same gateway model set `off` on one alias and
not `off` on another. On a Codex provider, `off` for a gateway model name that matches one of the
Codex runtime's built-in model names (the match is broader than equality, see the page linked
below) is refused the same way (`invalid provider profile: ...`) before anything is written. `edit` replaces the
whole model map, so `--model-effort` needs `--model` there (a usage error without it) and an effort
you do not repeat is dropped. `list` shows an effort after the entry as `alias=model[:window] (effort
X)`, and `--json` carries `effort` on each model entry. See [Per-model reasoning
effort](./providers.md#per-model-reasoning-effort) for the precedence, the wire behaviour, the
`provider_model_effort_v1` worker capability and the rollout order (enable it only after every API
replica is upgraded).

The `--model` vocabulary is per engine. Claude: `haiku` (required), `sonnet`, `opus`, `fable`.
Codex: `default` (required) plus the optional Codex model ids `gpt-6-astra`, `gpt-5.6-sol`,
`gpt-6-sol`, `gpt-6.1-sol`, `gpt-6.2-sol`, `gpt-6.2-astra`, `gpt-6.3-astra` and `gpt-6-luna`. A Codex model the map does not name resolves through
`default` when uzi picks it, but an explicit `--model` on a run or a schedule pin needs its own key
(`provider_model_unmapped` otherwise); see [Use a provider as your Codex
source](./providers.md#use-a-provider-as-your-codex-source).

`test` prints an `auth:` line (`ok`, `rejected`, `inconclusive`) and a `tools:` line (`passed`,
`not_supported`, `inconclusive`, `not_run`), then an `effort:` line, the caveat "A pass means only
that the gateway accepted this one request; it may ignore effort, or behave differently for another
model, a run override or a subagent." and "No result certifies full compatibility with its engine."
The effort line is `effort: <outcome> (<level>, model <model>)` with the outcome `accepted`,
`rejected` or `inconclusive`, or `Effort check not run: <reason>` (the web's wording) with one of
"authentication did not succeed", "Runtime default (no effort level is sent)", "this provider is
tested only with an explicit level (pass --effort)", "this provider model sets effort off (no effort
level is sent)" (`model_effort_off`) or "this gateway has no effort value to send for
this level"; a reason the CLI does not know prints `Effort check not run: reason not recognised`. A
server that predates the check prints `effort: not reported by this server`.

`--effort <level>` (`low`, `medium`, `high`, `xhigh` or `max`) picks the level to check; any other
value is a usage error (exit 2) before anything is sent. Without it, the level is your own effort
preference for the provider's engine, except that when you have none saved (uzi's built-in default)
the level pinned on the probe model's entry, if there is one, is checked instead; a Runtime default
preference sends no effort (`not run`). A probe model whose entry sets effort `off` is never sent
one, so the check is `not run` with `model_effort_off` even when you passed `--effort`. `--json` adds
`effort_check` with `outcome`, `level`, `model` (the probe model), `source` (`requested`,
`user_default`, `provider_model` or `builtin`) and `reason` (`not_run` only); it is omitted when
the server predates the check. The
effort check is returned only, never stored, so it is not in `uzi provider list`. A test can take up
to 90 seconds and the command waits that long. When up-to-date workers would refuse
cross-checks with the key, `test` also prints one `warning:` line on stderr in every mode, `--quiet`
included, and `--json` adds `key_shape_warning` (`structural_character` or `number_only`); the exit
code is unchanged. See [The key](./providers.md#the-key) and [Test](./providers.md#test). Tests are
limited to one at a time and 30 per hour per user.

Web-only, deliberately: the **API key** (add, replace, remove, enable), a **base URL or auth
style change**, and **deleting** a provider. There is no key verb or flag, so a stolen CLI token
cannot mint or redirect a credential. `create` ends by pointing you at Settings for the key.
A server without `UZI_PROVIDER_ALLOWED_BASE_URLS` has the feature off: `list` says so
(`--json` gives `enabled: false`); `create` is refused with `provider_base_url_not_allowed` (exit 2), and `edit`, `test` and `retire` exit 5. A refusal prints the server's
`reason` (for example `provider_base_url_not_allowed`) after the message. Selecting a provider
as a source is `uzi provider use <name|id>`: it sets the source of the provider's own engine
(`users.claude_provider_id` for a Claude provider, `users.codex_provider_id` for a Codex one), and
an optional `--engine` must match the provider. Each engine has its own selection, so clearing
names the engine: `uzi provider use --none --engine claude|codex` (`--none` alone is a usage
error). Clearing Claude means Claude runs use your Anthropic token again; clearing Codex means
Codex runs use your Codex login or OpenAI key again (see
[Use a provider as your Claude source](./providers.md#use-a-provider-as-your-claude-source) and
[Use a provider as your Codex source](./providers.md#use-a-provider-as-your-codex-source)). It
applies to runs you start afterwards, and one engine's selection never affects the other's runs.
Exit codes: 2 for usage errors (pass a name or id, or `--none --engine ...`, not both; an
`--engine` that does not match the provider), 4 when the provider is not found, 5 when it is
retired, has no key or a disabled key, the feature is off, or the server answers
`provider_source_unusable` (`use --none` only clears the selection, so it succeeds even with the
feature off). `--json` prints `{"<engine>_provider_id", "name"}`, for example
`{"codex_provider_id", "name"}`. `run get` shows a `PROVIDER` row and cost as "unknown (custom
provider)". Claude provider runs start on workers that advertise `claude_provider_v1` and Codex
ones on workers that advertise `codex_provider_v1` together with the Codex harness capabilities; an
older worker leaves them queued ("no worker that supports model providers is online"). See [Model
providers](./providers.md).

**Admin-shared providers.** `list` also shows definitions your admin shares ([Admin-shared
providers](./providers.md#admin-shared-providers)); the `MANAGED BY` column says `you` for your own
and `admin` for a shared one (`--json` carries `credential_mode: "per_user_key"` on shared rows, or
`"operator_key"` on an [organization-funded](./providers.md#organization-key) definition you are
granted; its `KEY` column reads `organization key`, `organization key (disabled)` or `organization key (none)`, and you cannot attach a key to it, edit it or
test it). `use` selects it like any shared definition, and an ungranted one is a not-found.
`use` and `test` accept either kind and `use` prints "(shared by your admin)" for a shared one. When an
owned and a shared definition have the same name, `use` and `test` exit 2 and list the matching ids
(each marked `yours` or `admin`): pass an id. `edit` and `retire` resolve only your own definitions; a
name or id that identifies a shared one exits 5 with "managed by your admin; only an admin can change
it", before any write request. The key is still attached in Settings, and your own key and Test result are
the only ones the CLI shows.

## Anthropic tokens

You can hold several named [Anthropic credentials](./anthropic-token.md) and
point individual workers at them. The CLI can **read** that set and **move a
worker between its members** — it cannot change the set itself:

```sh
uzi token list                                 # labels, default flag, pool opt-in, live eligibility, enabled state
uzi token test <label> [--kind anthropic|codex|openai-key]
uzi token pool console-key --on                # add it to the auto-selection pool
uzi token pool console-key --off               # take it back out
uzi token pool work-codex --kind codex --on    # pool a Codex login (see settings codex-mode)
uzi worker set-token <worker-id> console-key   # bind a worker to a named token
uzi worker set-token <worker-id> --default     # clear the binding
uzi worker set-token <worker-id> --auto        # pick per claim, from the pool
```

`uzi token test` checks one enabled stored credential without exposing its
value. Labels are matched without regard to case. If the same label occurs
across kinds, pass `--kind`; use `uzi token list` to find the label. Anthropic
Test tries Usage first and may use a small Messages request when probing is
enabled; Codex Test reconciles a `staging` or `failed` login, while a `linked`
login gets a show-only usage read without refresh; OpenAI API key Test checks
`GET /v1/models`, which proves endpoint access alone, not inference or billing.
See [Anthropic tokens](./anthropic-token.md#good-to-know) and [Codex credential
testing](./codex-credentials.md#testing-a-credential).

The safe result has `status` (`ok`, `rejected`, `permission_denied`, or
`inconclusive`), optional `reason` (`generic`, `vault_locked`, or
`superseded`), and optional `display` (for example, `models endpoint
accessible`). `--json` also includes `kind`, `label`, and `id`; it carries no
credential value or provider response. An inconclusive result is not a
successful credential check. A result can go stale after the test.

`uzi token pool` is the one token **write** the CLI has, and it is here for
the same reason the others are not: it mints nothing and reveals nothing, it
only re-points spend among tokens you already hold. Adding, renaming,
re-defaulting and deleting stay web-only.

It pools Anthropic tokens and Codex subscription logins (OpenAI API keys have
no pool). Pass `--kind anthropic|codex` when the same label exists in both
kinds; without it that is a usage error. See [Codex account
mode](#codex-account-mode).

`uzi token list` prints two columns about the pool, and they answer different
questions:

| column | question |
|---|---|
| `POOL` | did you opt this token in? |
| `ELIGIBLE` | could auto-selection pick it *right now*? |

`ELIGIBLE` is `eligible` when it can, or `rejected` / `no_reading` /
`unmeasured` / `stale` / `below_threshold` when it cannot; `-` when the token is not pooled
(the `POOL` column beside it already says so), and `?` when the eligibility
read failed. **Check it after opting a token in**: a token uzi has never
managed to poll reads as not eligible for normal ranking while looking active —
though if it is pooled, the last-resort floor can still spend it when nothing
pooled has a usable reading.

Under `--json` the same answer is the `auto_status` field. It is always
present and is **`null` when it is not known** — which is not the same as
"not eligible", so branch on null before you branch on the value. An
un-pooled token reports `not_pooled` there rather than the table's `-`.

The last column, `STATE`, is `enabled` or `disabled since <date>` for a
credential you have [disabled](./anthropic-token.md#disabling-a-token) in
Settings; `--json` carries it as `enabled` (true/false) and `disabled_at`
(null while enabled). A disabled token keeps its `POOL` opt-in but reads `-`
under `ELIGIBLE`, since nothing picks it while it is disabled; under `--json`
its `auto_status` is `null`, because uzi reads no usage for it, so a script
checks `enabled` first and treats a `null` `auto_status` as "unknown" only for
an enabled token. `uzi token pool <name> --on` refuses a disabled token.
Disabling and enabling are
web-only; the CLI has no command for them.

`uzi worker list` carries a `TOKEN` column showing how each worker chooses:
the token's **name** when it is pinned, or `default` / `auto`. An `auto`
worker has no fixed answer, which is why it says `auto` rather than naming
whatever it happened to pick last.

`uzi run get` names the credential a run spent **and the mode that chose
it** — `console-key — auto, 62% headroom`, `console-key — pinned`,
`console-key — auto (pooled token, no fresh readings)`. See
[Anthropic tokens](./anthropic-token.md) for the full set and what each
reason means.

### Worker size

`uzi worker list` and `uzi worker get` carry a `SIZE` column right after `STATUS`:
a hosted worker's size name (`s`, `m`, `l`, `l-highmem`), or `-` for an external
worker or one without a size. `--json` carries `hosted_size` (the name) and
`hosted_size_spec` (its CPU, memory and disk quantities; absent when no size of
that name exists or the size table cannot be read). An admin can [edit the quantities](./hosted-workers.md#editing-sizes-admins).

### Upgrade status

`uzi worker list` carries an `UPGRADE` column beside `VERSION`:

| value | meaning |
|---|---|
| `up to date` | the worker runs the release it is targeted at, or a newer one |
| `outdated` | it runs an older release, and nothing is currently rolling it |
| `upgrading` | a roll is in progress; expected and transient |
| `FAILED` | a previously registered hosted worker has a fresh stuck rollout signal |
| `capacity blocked` | a fresh verified scheduler CPU/memory blocker; wait, choose a smaller worker, or add capacity |
| `provisioning` | first provision is progressing, based on positive API-owned no-registration history |
| `provisioning failed` | first provision is stuck; investigate the blocking reason |
| `-` | no usable version to compare (an unstamped local image, or a `dev` control plane) |

Two things worth knowing before acting on it. A worker's version is recorded **at
register only**, so a worker that is offline mid-roll still reports the release it was
running before — which is why `FAILED` comes from the controller watching the pod rather
than from the worker itself. And a **hosted** worker is compared against the tag the
controller is rolling to, which `values.yaml` may pin below the api's own release; the
Workers page states that divergence when it exists.

`-` normally means there is no usable version comparison, as with a locally built
image or an unstamped control plane. It is not proof that an offline hosted worker
is healthy. Confirmed first-provision and capacity failures have their own labels.
These diagnostics also appear in `uzi admin workers` and worker TUI details;
capacity remains in the attention set without claiming that storage is healthy.

### Manual worker cordon

```sh
uzi worker cordon <id> [-m <reason>]
uzi worker uncordon <id>
```

Both commands accept `--json` and act on your persistent hosted or external
workers. Admin status does not grant access to another owner's worker.
Run-bound/ephemeral workers return HTTP 409 with
`manual cordon is only supported for persistent workers`.

Cordon pauses new intake; assigned work can continue subject to existing
restrictions. It does not cancel runs, end chats or create continuation affinity.
Uncordon removes the manual hold; automatic drains, maintenance and other fences
can remain. The manual hold survives registration, roll, restart, deadlines and
ForceRoll until you explicitly uncordon or delete the worker. Offline status is
independent.

`-m` (also `--reason`) accepts an optional reason of at most 500 Unicode code
points before trimming/sanitization; blank reasons become null. Repeating a
cordon preserves its first actor, time and reason. Repeating uncordon is a
no-op. These owner writes do not add `worker create` or admin writes.

Both commands return the updated worker DTO under `--json`. Manual metadata is
`manual_cordoned_at`, `manual_cordoned_by` (actor UUID),
`manual_cordoned_by_label` (snapshot) and `manual_cordon_reason`.
`effective_cordoned` reflects the combined intake fences; automatic
`draining_since`/reason remain separate. The human output shows manual metadata
and remaining fences. Worker lists and details keep liveness separate from the
manual annotation.

The Workers page has the same owner controls. Health and admin views remain
read-only. An idle manually cordoned hosted worker may roll and return cordoned;
it supplies no serving coverage, and a multi-worker pool without an uncordoned
provider can remain held. See [manual cordon lifecycle and deployment caveats](./hosted-workers.md#pause-new-work-with-a-manual-cordon),
including older ClaimRun SQL failing after the worker-schema extension (rollback
can prolong that outage), older chat claims ignoring manual intent, and older
controllers miscounting coverage.

### Worker lane capacity

`uzi worker list` and `uzi admin workers` show `RUN SLOTS` and
`CROSS-CHECKS` separately, for example `1/1` and `1/1` for a lead and its
checker on the same worker. An unadvertised cap reads `?` (including
`0/?` when idle); an explicit disabled cap reads `0/0` when idle. Existing active
checkers remain counted if the cap becomes zero or unknown after registration.
The worker TUI and detail view also show both lanes, including during draining.
Fleet run-slot totals remain run-lane totals.

`--json` carries `active_runs` / `max_concurrent_runs` and
`active_cross_checks` / `max_cross_check_slots` on both owner and admin
worker DTOs. Dedicated checker occupancy is separate from run load; legacy
plan checks claimed on ordinary slots still count as runs. Chat counts in
neither lane. See [Cross-check slots](./worker-setup.md#cross-check-slots).

### Disk usage and checkpoint durability

`uzi worker list` and `uzi admin workers` (the cross-user list) both carry a
`LARGEST RUN` column (PRD #1809 M6, D8): the HOME size of the worker's
largest run, so a run growing toward filling the data volume is visible
before it does. It reads a compact size (e.g. `4.2GiB`), a trailing `+`
when the worker's size walk was truncated (the number is then a lower
bound), or `-` when the worker reports no run sizes at all (an older
worker, or no fresh report yet). The run id and cache bytes behind it ride
`--json` (the `run_disk` field) for scripting; this is the same figure the
`fleet.rundisk` [admin health](admin-health.md#the-checks) check's action
points an admin at.

The `RUNS` custody column of `uzi worker list` and `uzi admin workers` is
separate from `RUN SLOTS` / `CROSS-CHECKS`. It does not count
a run whose outcome the worker holds journaled but has not delivered to the api
(a pending outcome) as running. Those show as `N pending outcome(s) (oldest
<age>)` instead, so a worker stuck holding outcomes is visible at a glance.
`--json` carries the raw `terminal_pending` and `terminal_pending_since` fields
on each `reported_runs` entry. A worker over its pending-outcome cap lists
only some of its pending outcomes per heartbeat, so the count is then a lower
bound. A run whose outcome stays pending for 60 seconds
(with the default heartbeat) is flagged stalled; see
[run health](./run-health.md#what-the-flags-mean).

A worker that has latched a residue quarantine shows `(quarantined)` after its
status in `uzi worker list` and `uzi admin workers` (for example `online
(quarantined)`): it claims nothing until its container restarts, see
[Quarantined worker](worker-setup.md#quarantined-worker). The reported cause is
never put in the table; read `residue_quarantined_at` and
`residue_quarantine_cause` in `uzi admin workers --json`, or the worker view in
`uzi tui`.

A worker that lost memory authority shows `(memory authority lost)` after its
status in the same two lists: the api withholds guard-bound runs from it until
its container restarts, see
[Lost memory authority](worker-setup.md#lost-memory-authority). Read
`memory_authority_lost_at` in `uzi admin workers --json`, or the worker view in
`uzi tui`.

### Hibernated workers

A [hibernated](hosted-workers.md#hibernation) hosted worker shows `hibernating`,
`hibernated` or `waking` as its status in `uzi worker list` and
`uzi admin workers`; a wake not confirmed in time shows `(wake error)` after it, and a manual
cordon keeps its ` · cordoned (manual)` marker after the state.
`--json` carries `hibernation_state`, `hibernation_reason`, `hibernated_at`,
`wake_requested_at` and `wake_error`, and `hibernation_cleanup` (`{state, outcome, reason}`, the
[cache cleanup](hosted-workers.md#cache-cleanup-before-sleep) before sleep). `uzi tui` shows the state too. There is no
write verb: hibernating and waking are web-only admin actions.

`--json` also carries the automatic pass's last recorded blocker as
`hibernation_blocked_reason`, `hibernation_blocked_since` and `hibernation_blocked_at`
(each null when unset; the same scoping as `hibernation_reason`), and, for a hosted worker,
the display-only `roll_marker`. After the table, `uzi worker list`, `uzi worker get` and
`uzi admin workers` print, when set:

```text
Hibernation blocker (last recorded) worker <id>: <label> (since <RFC3339>, last observed <RFC3339>)
Roll marker worker <id>: <state> · canary · completed · target <v> · group <g> · reservation · blocked: <text> · observed <RFC3339>
```

The blocker line is the last recorded blocker, not the current state: it is not cleared
when the worker returns to work. In the roll marker line only the state is always shown;
`canary`, `completed`, `target`, `group`, `reservation`, `blocked` and `observed` appear
only when set. See
[Diagnosing a blocked hibernation or a stuck roll](hosted-workers.md#diagnosing-a-blocked-hibernation-or-a-stuck-roll)
for the fields and the `unknown`, `unavailable` and `absent` states.

`uzi run get` gains four rows, each emitted only when the server has
something to say:

| Row | When it appears | What it shows |
|---|---|---|
| `HOME` | the server has a fresh worker report of the run's size | the run's HOME and cache size, e.g. `4.2 GiB (cache 3.0 GiB)`; `at least` leads when the size walk was truncated (both numbers are then lower bounds) |
| `CHECKPOINT` | the run is parked (`limit_wait`, `recovery_wait`, or `paused`) and the worker reported it | whether the checkpoint published for this park contains the run's latest committed work: `contains the latest work`, or `does NOT contain the latest committed work (the worker keeps it)` |
| `DISK` | the run is parked with cause `data_volume_full` | the [waiting-for-disk-space sentence](run-recovery-wait.md#worker-data-volume-full), the timed retry or owner Resume/Cancel guidance (unknown timing labeled separately), and the run's lifetime count of counted disk parks |
| `SPEND_LIMIT` | the run is held in `recovery_wait` with cause `anthropic_spend_limit` (an Anthropic API organization or workspace spend limit, or an exhausted prepaid credit balance; not re-queued) | one line: `Anthropic API spend limit reached · Resume uses this run's current credential selection. If it still selects the capped token, raise the limit first: uzi run resume <id> · To choose another token now: uzi token list, then uzi run set-token <id> <label> · Cancel: uzi run cancel <id>`. The "To choose another token now" part is omitted on `chat`, `judge`, `self_improve` and `job` runs, which do not accept a switch. For an exhausted credit balance, top up credit instead of raising the limit. No automatic resume. See [Anthropic API spend limit](run-recovery-wait.md#anthropic-api-spend-limit) |
| `EST. TAIL` | a Claude run has usage no result frame covered (an interrupted session) | the [estimated tail](run-cost.md#estimated-tail-of-an-interrupted-session), kept apart from `COST`: `~$1.23 estimated (price-table version) · 1.2M in/34k out · partial: <reasons>`, `<$0.01 estimated` under half a cent, or `cost unknown (unpriced)`; hidden for the all-zero, complete tail |

`CHECKPOINT` shows while the run is actually parked (`limit_wait`,
`recovery_wait`, or `paused`); the API clears the underlying flag on every
claim and every `running` report, so a resumed run reports "not reported"
until its next park, rather than carrying a stale value forward. `uzi run
list` / `uzi admin runs` append `(waiting for disk space)` to the STATUS
cell for a timed `data_volume_full` park; held parks show `(disk held;
owner Resume/Cancel)` with no countdown. The CLI, TUI and web distinguish owner-held,
timed and unknown timing; owner controls require confirmed ownership.
Default `uzi run wait` and `uzi run logs --follow` stop at a disk owner hold;
explicit `run wait --until` retains its requested status targets. Timed and
unknown waits continue following.

At the default disk-park allowance, three counted parks are timed and the next
counted park holds for owner Resume/Cancel (#3969). `0` means unlimited timed
parks, and preventive parks stay uncounted and timed. Owner Resume queues one
ordinary attempt without resetting counts or unrelated budgets; admission may
refuse it and a subsequent counted park reholds. Clients send one bodyless
`POST /api/runs/{id}/resume-now` per owner action, without automatic retry. Duplicate
requests are idempotent for the current hold only: the bodyless request has no
durable binding to the observed hold, so a delayed duplicate crossing a later
hold after another claim and counted park is not durably fenced. That park can
happen during preflight before model execution starts. No concrete single-action
replay has been found. See [Resuming a disk hold](run-recovery-wait.md#resuming-a-disk-hold)
for wall accounting, rollout and custody boundaries.

An explicit `recovery_retry_not_before: null` identifies the hold; an omitted
key means unknown timing. The Go DTO already uses
`RecoveryRetryNotBeforePresent` to distinguish these, with no new wire field;
malformed non-null JSON timestamps are rejected, and finite timestamps remain
timed even when due. See [Retry timing contract](run-recovery-wait.md#retry-timing-contract).

Historical failed rows retain the `FAIL_ORIGIN` rendering `data_volume_full (the
worker's data volume stayed full after N counted disk parks)`. That stored
origin is historical read compatibility, not the current cap outcome. See
[`UZI_RUN_DISK_PARK_MAX`](configuration.md#server-api) for configuration.

`set-token` takes a **label** (the name from `token list`), not an id, and
takes effect on that worker's next claim — no restart and no re-minted join
token. Passing both a label and `--default`, or neither, is a usage error
(exit 2) rather than a guess; an unknown label is refused rather than stored.
A bound worker's **chat** runs still spend your default token: the binding
covers the run lane only.

**Adding, renaming, re-defaulting and deleting a token are web-only, and
that is a security boundary rather than an unfinished feature.** A CLI token
is a bearer credential — a stolen `uzc_` is meant to be able to read and to
drive runs, but never to *replace the credentials it runs on*. If token
writes were reachable over Bearer auth, an attacker holding a leaked `uzc_`
could swap a user's Anthropic credential for their own and quietly redirect
every future run's spend. That is exactly the escalation the split prevents,
and it is the same reasoning that keeps `worker create` out of the CLI.
`set-token` sits on the allowed side because it mints nothing and hands back
no credential: it re-points a worker between tokens the caller already owns.

**Driving the API directly?** The old kind-path routes still work as
deprecated aliases over your *default* token: `PUT
/api/me/secrets/anthropic_token` rotates-or-creates it, and `DELETE
/api/me/secrets/anthropic_token` removes it. The DELETE alias now answers
**409** once you hold more than one token, because "delete the anthropic
token" stopped naming one row — delete by id instead
(`DELETE /api/me/secrets/anthropic_token/{id}`). All of these are cookie-only,
for the reason above.

## Agents: `--json` and exit codes

Every command prints a human table by default; pass `--json` for a stable
document instead. A pipe does **not** auto-switch formats — that would be a
silent contract change — so an agent always passes `--json` explicitly.

| Code | Meaning |
|---|---|
| 0 | success |
| 1 | generic error |
| 2 | usage error (bad flags/args) |
| 3 | auth required / invalid / wrong scope |
| 4 | not found |
| 5 | conflict (e.g. the run already finished) |
| 6 | server unreachable / 5xx |
| 7 | a `run wait --timeout` elapsed before any target state |
| 8 | `uzi admin health` overall status is `danger` (or `warn`/`unknown` under `--strict`) — a success-path exit (HTTP 200), so a transport/auth failure keeps its own 3/6 |

Branch on the exit code, not on stderr text — the wording is for humans and
can change. There's also no `--token` flag: a credential must never land on
`argv`, readable via `ps`/`/proc`. Use `$UZI_TOKEN`, or `uzi auth token`,
which reads a token from stdin.

### The `--json` envelope shape is per-verb

The `--json` wrapper is **not uniform** across the run verbs, so don't reuse one
verb's unwrapping for another:

| Verb | `--json` shape |
|---|---|
| `run create` | run nested under a top-level `run` key: `{"run": {…}}` |
| `run get` | the run object at the top level: `{…}` |
| `run list` | a top-level array: `[{…}, …]` |
| `run logs` | **NDJSON** — one JSON object per line, not a single document |

### Reading one scalar: `run get --field`

To read a single value — a status, an MR url — you do not need the whole object
or a JSON parser. `uzi run get <id> --field <name>` prints the named top-level
**scalar** field raw and unquoted, one per line; `--field` is repeatable and the
lines come out in the order you named them. `--field status` is the cheap poll a
loop wants, and it sidesteps a real footgun: piping `--json` through a shell that
re-interprets escapes (notably **zsh `echo`**, which turns the CLI's valid
`\uXXXX`-escaped control bytes back into raw bytes and breaks `jq`) mangles the
document. `--field` hands back the decoded value with nothing to re-mangle. If
you *do* parse `--json`, use `printf '%s'` (never `echo`) or write it to a file.

A `null` or absent field prints an empty line (so a nil array field is an empty
line, not an error). An unknown field, or a **non-scalar** one that is populated
— any array or object field (e.g. `milestones`, `own_agents`, `agent_exclusions`,
`usage`, `current_activity`, `progress`), which you read with `--json` — is a usage error
(exit 2). `--field` and `--json` are mutually exclusive (two output modes).

The model a schedule froze onto a run is readable this way too:
`uzi run get <id> --field model` (the model alias/id, an empty line when the
schedule pinned none) and `uzi run get <id> --field override_subagent_model`
(the boolean literal `true`/`false` — whether that model was also applied to
every subagent).

A run's trigger provenance — what/how/who started it — is readable this way:
`uzi run get <id> --field trigger_source`. It is a NOT NULL server enum
(DEFAULT `manual`, so always set; historical rows carry a best-effort
backfilled value), one of: `manual`, `autopilot`, `schedule`, `self_improve`,
`ci_fix`, `mr_rework`, `chat`, `task`, `task_review`, `then_fix`, `judge`,
`judge_rerun`, `resume`, `cross_check`. The human `run get` view prints it as a `TRIGGER` row,
and `uzi admin runs` shows it as a `TRIGGER` column.

A run's plan-gate revision is readable the same way:
`uzi run get <id> --field gate_revision` (the number of the plan currently
presented at the gate, `0` for a run that has never gated under this
feature). See [Run activity pane](./run-activity.md#plan-approval-gate) and
`--expected-gate-revision` above.

A run's current claim generation is readable the same way:
`uzi run get <id> --field claim_generation` (an integer, `0` before the first
claim, or an empty line when the API predates the field). It is how
a checker's activity summary is bound to the current attempt; see
[Checker activity](#checker-activity). The CLI treats an absent field as
unknown, never as generation 0.

### Plan cross-check settings

```sh
uzi settings get
uzi settings get --json
```

The human table shows the Plan and Code cross-check cells: stage, harness,
active/inactive status, stored model and effort, worker default model,
resolved model and effort, and each resolved field's source. Stored null
fields show `Default`; explicit choices show `Pin · value`. All
cells are active and editable in **Settings → Models → Cross-check**:
in each stage the Codex cell configures the checker of a Claude lead, the Claude cell the
checker of a Codex lead. Pin or clear a cell from the CLI with `uzi settings
set|reset cross-check` ([Changing model and effort
settings](#changing-model-and-effort-settings)).

JSON returns the decoded account settings DTO, including
`cross_check_pins`. Each cell has nullable stored
`model`/`effort`, read-only nullable `worker_default_model`, separate
`resolved_model`/`resolved_effort`, `model_source`/`effort_source` and
`active`. Null Claude model metadata means SDK/account default. Sources
display as `pin` or `worker default`, and an unpinned effort as
`cross-check default`; missing or unfamiliar values show
`unknown` in the human view. See
[Configuration](./configuration.md#plan-cross-check-model-and-effort-pins)
for resolution, validation and capability requirements.

After the cross-check table, the human output prints a **Model settings**
table with the columns `SETTING  HARNESS  STORED  DEFAULT  RESOLVED  SOURCE`,
with judge rows and run-summary rows (`summary`) for `claude` and `codex`, and two `effort` rows (one per
harness) for your ordinary [reasoning effort](./worker-effort.md). `SOURCE` is
`your choice`, `instance default` or `built-in`. `--json` carries the same
cells as `judge_models` (ordered claude, codex: `harness`, `model`,
`default_model`, `default_source`, `resolved_model`, `source`; read-only) and
the stored Codex lane as `codex_judge_model`. The `summary` rows are the
intent/plan summary model for each harness; `--json` carries them as the
read-only `summary_models` (same cell fields as `judge_models`) and the stored
Codex lane as `codex_summary_model`. See
[Run judge](./judge.md#which-model-it-runs-on) and
[Run summaries](./run-summaries.md#which-model-it-runs-on).

An effort row whose preference is **Runtime default** shows `runtime default`
in `STORED` and in `RESOLVED` (Claude: `runtime default (value not reported)`),
for example:

```text
effort  claude  runtime default  medium  runtime default (value not reported)  your choice
```

When the preference is Runtime default, the Codex row's `RESOLVED` shows the
catalog default last reported for your credential by issue and other lead Codex
runs ([details](./worker-effort.md#what-the-codex-catalog-default-means)):

| `RESOLVED` | Meaning |
| --- | --- |
| `runtime default (catalog default: low, gpt-6.1-sol, Codex 0.164.0)` | Known. |
| `runtime default (catalog default: none, no reasoning level requested, gpt-6.1-sol, Codex 0.164.0)` | Known; the level is `none`. |
| `runtime default (catalog default: ultra, Codex substitutes another level, gpt-6.1-sol, Codex 0.164.0)` | Known; the level is `ultra`. |
| `runtime default (catalog default: medium, gpt-6.1-sol, Codex 0.164.0) · may differ on workers still on another version` | Varies. |
| `runtime default (catalog default unknown)` | Unknown (also shown for an absent or unrecognised state). |

```text
effort  codex  runtime default  medium  runtime default (catalog default: low, gpt-6.1-sol, Codex 0.164.0)  your choice
```

`--json` carries the effort rows as the read-only `effort_settings` (ordered
claude, codex: `harness`, `effort`, `default_effort`, `default_source`,
`resolved_effort`, `source`, `mode`, and on the `codex` cell only
`catalog_default`: `state` (`known`, `unknown` or `varies`), `effort`, `model`,
`runtime_version`, `observed_at`, the last four `null` when `state` is
`unknown`). `resolved_effort` is `null` exactly when
`mode` is `runtime_default`. Change effort with `uzi settings set effort`
([Changing model and effort settings](#changing-model-and-effort-settings)) or in
**Settings → Models**. See
[Reasoning effort](./worker-effort.md#runtime-default).

The human output ends with a `Now summary: on (default)`, `on` or `off` line:
your own switch for the model-written [Now summary](./run-activity.md#now-summary)
(`on (default)` means unset, which inherits on; the admin
[kill switch](./admin-settings.md#run-summaries) can still turn it off for the
instance). `--json` carries it as `now_summary_enabled` (`null` when unset). Change it in
**Settings → Run defaults → Run summaries**; there is no CLI write verb for it.

### Changing model and effort settings

The current Codex built-in worker fallback is `gpt-6.2-sol`; the independent
Codex judge built-in is also `gpt-6.2-sol`. Explicit user, instance, run, schedule
and template choices are not migrated. Task review and PR descriptions retain
`gpt-6-sol`; summaries retain `gpt-6-luna`. See the
[current worker baseline](./worker-model.md#current-codex-worker-baseline).


```sh
uzi settings set worker-model --harness codex gpt-5.5
uzi settings set effort --harness claude runtime
uzi settings set judge-model --harness codex <model-id>
uzi settings set summary-model --harness claude <model-id>
uzi settings set judge-runs-on codex
uzi settings set cross-check --stage plan --harness codex --model <model-id> --effort high
uzi settings reset worker-model --harness codex
uzi settings reset judge-runs-on
uzi settings reset cross-check --stage plan --harness codex
```

`uzi settings set <setting> <value>` and `uzi settings reset <setting>` write
your own model and effort defaults for new runs (`PUT /api/me/model-settings`,
which accepts a `uzc_` or `uza_` Bearer token). They write the same stored
values as the matching **Settings → Models** controls; the other users and
the instance defaults are untouched.

| Setting | `--harness` | Value | Web control |
| --- | --- | --- | --- |
| `worker-model` | `claude` or `codex`, required | A model id, passed through; the server validates it | [Worker model](./worker-model.md) |
| `effort` | `claude` or `codex`, required | `low`, `medium`, `high`, `xhigh`, `max` or `runtime` | [Reasoning effort](./worker-effort.md) |
| `judge-model` | `claude` or `codex`, required | A model id, validated by the server (the Codex judge lane accepts only curated models) | [Run judge](./judge.md#which-model-it-runs-on) |
| `summary-model` | `claude` or `codex`, required | A model id, validated by the server | [Run summaries](./run-summaries.md#which-model-it-runs-on) |
| `task-review-model` | `claude` or `codex`, required | A model id, validated by the server (Claude: any Claude id, Codex ids refused; Codex: a supported Codex role model). `reset` returns to the built-in (Claude: the SDK default, Codex: `gpt-6-sol`) | [Task review model](./worker-model.md#task-review-model) |
| `task-review-effort` | `claude` or `codex`, required | `low`, `medium`, `high`, `xhigh`, `max` or `runtime` (Runtime default, no level sent). `reset` follows your worker effort again (the built-in `medium` when that is unset) | [Task review effort](./worker-model.md#task-review-effort) |
| `judge-runs-on` | none (an error if given) | `same-as-run`, `claude` or `codex` | [Judge runs on](./judge.md#judge-runs-on) |
| `cross-check` | `claude` or `codex`, required, plus `--stage plan` or `--stage code`, required | No positional value; `--model <id>` and `--effort low`, `medium`, `high`, `xhigh` or `max`, at least one of them (`runtime` is not a checker effort) | [Cross-check pins](./configuration.md#plan-cross-check-model-and-effort-pins) |

`reset` takes the same setting and `--harness` and no value. It clears the stored
pin, so the setting follows the upstream default again (nothing is stored, so a
later change to the default applies). For `judge-runs-on`, `reset judge-runs-on` and
`set judge-runs-on same-as-run` are the same write: they clear the stored value, so
the judge runs on the harness of the run it reviews.

`set cross-check` pins the checker of one stage and harness cell (the harness
names the checker's family, as in the settings table). An omitted `--model` or
`--effort` keeps its stored value, and the model is validated like the web
control (a model of the wrong family is rejected). `reset cross-check --stage
<stage> --harness <harness>` clears both the model and the effort of that cell
only: its model then follows the worker default and its effort the cross-check
default (`high`); the other cells are untouched.
A missing or invalid `--stage`, `--harness` or effort, a `--model` or `--effort`
with no member, and `--stage`, `--model` or `--effort` given to another setting
exit 2 without a request.

`effort ... runtime` is the explicit **Runtime default** mode: uzi sends no
effort and the runtime picks its own level (see [Runtime
default](./worker-effort.md#runtime-default)). It is not a reset. A reset
removes your choice so the default applies (for the lead, the lead template's
effort when it has one, else built-in medium); `runtime` is a
stored choice that `uzi settings get` shows as `runtime default`.

Human output prints the changed row of the **Model settings** table from a fresh
[effective-settings](#effective-settings) read, so `STORED` and `SOURCE` show what
the write did (`your choice` after a set; the default's own source after a
reset). `judge-runs-on` prints the `Judge runs on:` line instead, and
`cross-check` prints that cell's row of the cross-check table (stored pin,
resolved value and source). `--json` prints
the server's response envelope unchanged: `{"settings": {...}, "effective":
{...}}`, where `effective` is the same effective-settings view
[`uzi settings get`](#effective-settings) shows. If the server's own effective
read fails after the save committed, the envelope is `{"settings": {...},
"effective": null, "effective_error": "settings_effective_readback_failed"}`
and the write still exits 0.

A saved setting applies to runs that resolve it after the save. It never changes
a run that froze its own choice, such as a run-level `--model` or `--effort`.
Effort is resolved when a worker claims the run, so an already queued run picks
up a new effort setting; see [Reasoning effort](./worker-effort.md). The judge's
harness is frozen when the judge run is created.

Exit codes:

| Exit | Meaning |
| --- | --- |
| 0 | The write succeeded. If the follow-up effective-settings read fails, the command still exits 0 and prints `Saved; the effective view is unavailable, so only stored values are shown.` (the read error goes to stderr). |
| 1 | The server predates the route: `this server does not support CLI model-setting writes; upgrade the server`. A malformed success response also exits 1. |
| 2 | Usage error: an unknown setting, a missing, invalid or unwanted `--harness`, or an invalid value is refused before any request is sent. A value the server rejects (for example a model the harness cannot run) also exits 2, with the server's message; nothing is written. |
| 3 | Authentication failed. |
| 6 | Server error or rate limit. Two 500s are worded for the write's state: "the save may or may not have been applied; check with `uzi settings get`" (the commit outcome is unknown) and `settings saved; reading them back failed` (the save is durable). Run `uzi settings get` before retrying. |

Exit 6 and the exit 0 `Saved; ...` line are different cases: exit 6 means the
server could not confirm or read back the write, while the exit 0 line means
the server confirmed the write and only the CLI's own effective-settings read
failed.

The route is an allowlist of nineteen fields: `default_harness`, the two
worker-model lanes (`default_claude_model`, `default_codex_model`), the two
effort lanes (`default_effort`, `default_codex_effort`), the four planning fields
(`planning_claude_model`, `planning_claude_effort`, `planning_codex_model`,
`planning_codex_effort`), `judge_runs_on`, the two judge-model lanes
(`judge_model`, `codex_judge_model`), the two summary-model lanes
(`summary_model`, `codex_summary_model`), the two task-review-model lanes
(`task_review_model`, `codex_task_review_model`), the two task-review-effort lanes
(`task_review_effort`, `codex_task_review_effort`) and `cross_check_pins`. The
**Settings → Models** page saves through this same route, so a Bearer token can
now also write `default_harness` and the planning fields, though the CLI has no
command for them. Any other key is a 400 naming it, and the fields of one request
are written in one transaction.

A 400 keeps the `error` and `field` of the first problem and adds an `errors`
array with one entry per problem: `{"field", "message"}` plus, where they apply,
`stage`, `harness` and `member` (the web page uses them to mark the cell). For
unknown keys only the first five, sorted, are listed, and caller text echoed
back is clipped to 64 bytes. The 200 body is `{"settings", "effective"}`. The
guarantee is that the writes commit together or not at all; the response reads
run as separate queries after the commit, not as a snapshot, so a concurrent
save from another client can interleave and the returned values may include it.
A failed prediction read after the commit is still a 200 with `effective: null`
and `effective_error`; the two 500 reasons (`settings_commit_unknown`,
`settings_saved_readback_failed`) are unchanged. Consent switches (enabling the judge, cross-check
or autopilot) and the generic `PUT /api/me/settings` stay cookie-only:
`judge-runs-on`, `judge-model`, `summary-model`, `task-review-model` and `task-review-effort` choose which harness, model or effort
already-enabled judge, summary and task-review work uses, and cannot turn that work on.

### Agent-template model and effort pins

```sh
uzi agent-template list
uzi agent-template show my-reviewer
uzi agent-template set my-reviewer --harness claude sonnet
uzi agent-template set my-reviewer --harness codex <model-id>
uzi agent-template set my-reviewer --harness codex --effort high
uzi agent-template set my-reviewer --harness claude sonnet --effort medium
uzi agent-template reset my-reviewer --harness claude
uzi agent-template reset my-reviewer --harness claude --effort
```

`uzi agent-template` reads and edits the Claude pins (`model`, `effort`) and the
Codex pins (`codex_model`, `codex_effort`) of **your own** agent templates over `GET /api/me/agent-templates`
and `PUT /api/me/agent-templates/{id}/model-pins`, both of which accept a `uzc_`
or `uza_` Bearer token. A pin is stored per family; `--harness claude` or
`--harness codex` is required for `set` and `reset`, and the other family is left
unchanged. `set` passes the model id through and the server validates it like the
web editor (see [Model pins](./agent-templates.md#model-pins)). `set` needs a
model, `--effort <level>` (`low`, `medium`, `high`, `xhigh` or `max`), or both;
`runtime` is not a template effort. `reset` clears the model pin so the family
inherits again; `reset --effort` clears only the effort pin and keeps the model
pin (see [Reasoning effort pins](./agent-templates.md#reasoning-effort-pins)).
Only the pins change; description,
tools and prompt are untouched, and the template's `customized` flag stays as it
was.

`list` prints your builtin, global and own templates with `NAME`, `SCOPE`,
`CLAUDE PIN`, `CODEX PIN`, `CLAUDE EFFORT`, `CODEX EFFORT`, `EDITABLE` and `ID`.
`show`, `set` and `reset` print the template's stored pins (`Claude pin`,
`Codex pin`, `Claude effort`, `Codex effort`), each as the value or `inherit`. The output states
stored pins only and never a resolved model, because the model a template
actually uses depends on the run role it fills (see [Model
pins](./agent-templates.md#model-pins)). `--json` prints the server's envelope;
`list` prints `{"templates": [...]}`, and `set`, `reset` and `show` print
`{"template": {...}}` (`show` has no route of its own, so it prints that entry of
the list unchanged).

Only a template you own (scope `user`) is editable. A builtin or global template
exits 3 with "builtin and global templates are edited in the web UI by an admin",
even with an admin token. Another user's template or an unknown name or id exits
4.

Every verb first lists to resolve `<name|id>`: an exact id (case-insensitive)
wins over a name; otherwise the name must match exactly one template. A name that
matches several (a template of yours that shares a builtin's name) exits 2 and
lists the ids; pass the id of one.

| Exit | Meaning |
| --- | --- |
| 0 | The template was read or the pin written. |
| 1 | The server predates the routes: the list answered an error-less 404 or 405 (or the write an error-less 405), or the write answered 400 `unknown field effort` / `unknown field codex_effort` (a server that predates effort pins), printing `this server does not support CLI model-setting writes; upgrade the server`. A malformed success response also exits 1. |
| 2 | Usage error: a missing or invalid `--harness`, a missing or empty model, an invalid `--effort`, `set` with neither a model nor `--effort`, or an ambiguous name (the ids are listed), refused before any write. A pin the server rejects (a model of the wrong family) also exits 2 with the server's message and nothing is written. |
| 3 | Authentication failed, or the template is builtin or global. |
| 4 | The template does not exist or belongs to another user, including a `404` on the write. |
| 6 | Server error or rate limit, including a typed 500 for an unknown commit outcome or a failed readback. |

Only the list's error-less 404 or 405, or an error-less 405 on the write, means an older server; a 404 on the write
is always exit 4. A malformed template id is a 400, as on `/api/agent-templates`.

### Effective settings

`uzi settings get` also reads the read-only [effective-settings
view](./configuration.md#effective-settings) (`GET /api/me/effective-settings`)
and, when the server has it, builds the **Model settings** table from it, so each
setting prints once. The rows, in order:

| `SETTING` | Rows | Notes |
| --- | --- | --- |
| `start (default)`, `start (claude)`, `start (codex)` | One each | `HARNESS`, `STORED` and `DEFAULT` show `-`. `RESOLVED` is the predicted harness, `claude or codex` when the harness is chosen when the run is created, or `refused: <token>` / `refused: <token> (<detail>)`. `SOURCE` is the harness source label (`your choice for this run`, `your default harness`, `automatic` or `chosen when the run is created`) plus its notes. |
| `worker model` | `claude`, `codex` | `RESOLVED` and `DEFAULT` show `SDK/account default` when the runtime decides. |
| `worker effort` | `claude`, `codex` | As the existing effort rows. `SOURCE` reads `lead template` when you have no per-harness effort preference and the lead template's effort is used (see [the lead template's effort](./worker-effort.md#the-lead-templates-effort)). |
| `planning model`, `planning effort` | `claude`, `codex` | The optional per-harness [planning settings](./worker-model.md#planning-model-and-effort), with one model row and one effort row for each harness. `STORED` shows `Default` when unset, and `RESOLVED` then reads the run's own (implementation) value, for example `opus` or `SDK/account default`. Where a preview shows a run's plan and implement values, it may show them as a pair. Read-only here: there is no CLI setter for these two settings. |
| `judge`, `summary` | `claude`, `codex` | Unchanged; printed from the settings read. |
| `task review model` | `claude`, `codex` | Your stored model (`your choice`) or the built-in; an unset Claude model notes `the SDK decides`. Set it with `uzi settings set task-review-model`. |
| `task review effort` | `claude`, `codex` | Your stored level, else the worker effort it follows (SOURCE is then the worker effort's source and STORED reads Default), else the built-in `medium`; `not sent` only for Runtime default. Set it with `uzi settings set task-review-effort`; `reset` follows the worker effort again. |

`SOURCE` appends each cell's notes after a `·`, for example `built-in · not sent`.
When a start choice is chosen at creation, the table is followed by one block per
such choice:

```text
start (default) is chosen when the run is created; it can run on:
  claude: chosen when the run starts
  codex: your default Codex credential
```

Each line is a harness's credential source label (a Codex account picked by
headroom reads `chosen when the run is created`), or `refused:` and its token
(with the detail in parentheses) for a harness that is not usable. A start
choice is chosen at creation only when both harnesses are usable, so in practice
both lines show credential labels. A harness that is not usable shows up in the
`start (claude)` / `start (codex)` rows as `refused: no_credential_for_harness`,
and `start (default)` shows `refused: no_usable_credential` when neither is
usable. The CLI shows the `GET` only; it does not call the start-preview.
`--schedule` adds the schedule preview, below.

`--json` carries every key of the settings read plus an `effective` key holding
the view's body: `version`, `harnesses`, `start`, `models`, `efforts` (`models` includes Claude and Codex `planning_model` cells and `efforts` their `planning_effort` cells) and `cross_check` (fields in [Configuration](./configuration.md#effective-settings)).
`effective` is `null` when the server does not have the view or the read failed.
In that case the human output falls back to the previous Model settings rows, a
line goes to stderr (`Effective settings: not available on this server` for an
older server, otherwise `Effective settings: unavailable (<error>)`), and the
exit code stays 0.

#### Previewing a schedule

```sh
uzi settings get --schedule <schedule-id>
```

`--schedule` previews what firing one of your saved schedules now, and
claiming the run, would use (`POST /api/me/effective-settings/schedule-preview`;
request fields, refusals and per-target behaviour in
[Scheduling](./scheduling.md#settings-preview)). The CLI sends only the
schedule id, so it previews the schedule as saved. After the Model settings
table it prints `If fired and claimed now (schedule <id>)` and a second table in
the same columns:

| `SETTING` | `HARNESS` | Notes |
| --- | --- | --- |
| `schedule harness` | `-` | `RESOLVED` is the harness, `claude or codex` when it is chosen when the run is created, or `refused: <token>` (with the detail in parentheses). A refusal on a known harness reads `<harness>, refused: <token>`. |
| `worker model`, `worker effort`, `credential`, `subagents` | `claude` or `codex` | One set per harness the fire can land on; with a single harness the rows are that harness's. |
| `plan phase model`, `plan phase effort` | `claude`, `codex` | Printed between the worker effort and credential rows, and only on a fire where your [planning settings](./worker-model.md#planning-model-and-effort) apply. `STORED` and `DEFAULT` show `-`. `RESOLVED` is the model or effort the plan phase ships (`SDK/account default` for an empty model), or `same as the worker model` / `same as the worker effort` when the plan phase ships nothing on that side. `SOURCE` is the planning label for a planning value, else the ordinary model or effort label of the implement value that won (for example a schedule pin). On the model row it shows `-` when the plan phase ships no model; the effort row shows the implement effort's label (for example `your choice`). |
| `fire` | `claude` or `codex` | Replaces the set above for a harness whose fire is refused, as `refused: <token>`. |

When the harness is chosen at creation, the rows for both harnesses follow
(Claude then Codex) and a line says so. A model pin the harness cannot run is
named on its own line (`codex: the model <model> from the schedule pin does not
run on this harness; the default applies`).

`--json` adds a `schedule_preview` key holding the response body
(`version`, `harness`, `refusal`, `refusal_detail`, `worker_model`,
`worker_effort`, `credential`, `subagents`, `notes`, the optional `plan_phase`
(`model`, `effort`, `model_source`, `effort_source`, each omitted when absent;
also on each alternative) and, when the harness is chosen at creation,
`alternatives`). The key is absent without `--schedule`.

Exit codes follow the schedule being something you asked for: a schedule that
does not exist for your account (or a server that predates the route) is a 404
and the command fails with a non-zero exit before printing anything, as does any
other 4xx. A 5xx or an unreachable server degrades instead: the settings still
print, `schedule_preview` is absent, a line goes to stderr (`Schedule preview:
unavailable (<error>)`) and the exit code stays 0.

### Weekly usage reserve

```sh
uzi settings reserve --threshold 70
uzi settings reserve --threshold 90 --pause-running=false
uzi settings reserve --threshold off
```

`uzi settings reserve` sets your [weekly usage
reserve](./rate-limits.md#weekly-usage-reserve): the 7-day utilization percent
at which uzi stops starting runs on your subscription and, with pausing on,
pauses running runs at their next milestone. `--threshold` is required: an
integer from 1 to 100, or `off`; anything else is a usage error (exit 2).
`--pause-running` / `--pause-running=false` sets whether running runs are also
paused; when you omit it the command reads your settings first and keeps the
current value (the default for a fresh account is on). It posts to
`PUT /api/me/usage-reserve`, which accepts a `uzc_` Bearer token. Human output
prints the result, for example `Weekly usage reserve: 70% (pause running runs:
on)` or `Weekly usage reserve: off`; `--json` returns
`weekly_reserve_pct` (`null` = off) and `weekly_reserve_pause_running`.

`uzi settings get` shows the same `Weekly usage reserve:` line after the
`Now summary:` line, followed by Codex account mode, the default harness and harness overflow;
its `--json` carries both reserve fields.

On a run the reserve touches, `uzi run get` shows:

- a queued run held at admission: a `RESERVE` row with the reason
  (`weekly usage reserve: 72% >= 70%`, or `weekly usage reserve: weekly usage
  unknown`) and a `QUEUE_REASON` row reading `weekly_reserve (held by your
  weekly usage reserve)`; `--json` adds `reserve_hold_reason` and
  `queue_reason: "weekly_reserve"`;
- a run the reserve parked: a `HOLD` row with the label `weekly usage reserve`
  and the next step (`resumes when usage drops below the threshold; override:
  uzi run resume <id>`);
- a pending reserve pause: the `PAUSE_REQUESTED` suffix described under
  `run pause` above.

### Weekly warning margin

```sh
uzi settings warning-margin 15
uzi settings warning-margin off
```

`uzi settings warning-margin <0..50|off>` sets how many percentage points below its
effective weekly limit a credential must be before the [early
warning](./rate-limits.md#early-warning-before-the-weekly-limit) shows. The
default is 15; `0` (or `off`) turns early warnings off, including the [Slack
warning](./rate-limits.md#slack-warning) (park explanations stay).
A value outside 0..50 is a usage error. It posts to `PUT /api/me/weekly-warning-margin`
(`{"margin_pts": <0..50>}`), which accepts a `uzc_` Bearer token; the response
is `{"weekly_warning_margin_pts": <n>}`. Human output prints `Weekly warning
margin: 15 points`, or a `Weekly warning margin: 0 (off ...)` line when off;
`--json` returns `weekly_warning_margin_pts`. `uzi settings get` prints the same
`Weekly warning margin:` line and its `--json` carries the field.

For a run that is near its weekly limit but not yet parked, `uzi run get` shows
the same `WEEKLY_LIMIT` and `FIX` rows as for a park.

### Codex account mode

```sh
uzi settings codex-mode auto
uzi settings codex-mode default
uzi token pool work-codex --kind codex --on
```

`uzi settings codex-mode default|auto` sets how a new Codex run chooses its
login (`PUT /api/me/codex-account-mode`, which accepts a `uzc_` Bearer token).
`default` binds your default Codex login. `auto` picks, at run creation, the
pooled Codex login whose weekly allowance resets soonest (the operator's
`UZI_AUTOSELECT_ORDER`, default `reset_first`; under it, for picks above the
headroom floor, the in-flight penalty only breaks exact weekly-reset ties, so a
burst of runs can concentrate on one login just above that floor, meaning more
mid-run limit pauses and resumes); you opt logins into the pool per login with
`uzi token pool <label> --kind codex --on` (the pool is empty until you do, and
`auto` then falls back to your default). Logins are created unpooled.
`--kind` is required only when the label is held by both an Anthropic
token and a Codex login: without it that is a usage error. Before Codex pooling
existed, `uzi token pool <label>` silently picked the Anthropic token in that
case, so a script that relied on it now needs `--kind anthropic`. An
`openai_api_key` cannot be pooled. `uzi token list` shows the Codex pool state in
the `POOL` column; its `ELIGIBLE` column is Anthropic-only and reads `-` for a
Codex login. The HTTP routes are `PUT /api/me/codex-account-mode` and `PATCH
/api/me/secrets/codex_auth/{id}/auto-eligible`.

`uzi run get` explains the pick on the `CODEX_ALIAS` row, or `not recorded` for
a run created before auto-selection:

| Reason | `CODEX_ALIAS` text |
|---|---|
| `default` | `work-codex — default` |
| `pool_empty` | `work-codex — default (auto mode, but no login is pooled)` |
| `auto` | `work-codex — auto (picked from pool)` |
| `best_of_pool` | `work-codex — auto (best of pool; every login was under the headroom floor)` |
| `pool_stale` | `work-codex — auto (no usage reading yet; first pooled login)` |
| `pool_exhausted` | `work-codex — auto (every login at capacity; soonest to release)` |

The TUI detail rail shows the short form (`default`, `pool empty`, `auto`,
`best of pool`, `pool stale`, `pool exhausted`), and `--json` carries the raw
value as `codex_select_reason`. See [Letting uzi pick the
account](./codex-credentials.md#letting-uzi-pick-the-account) for how the
choice is made.

When `auto` has pooled logins but none can be bound, Codex is unusable and the
selection never falls back to your default login. A run that did not name a
harness starts on Claude. A run that explicitly asks for Codex, including a
manual MR rework of a Codex run, is refused with a 422 whose code is
`no_credential_for_harness` and whose reason is `codex_pool_unavailable`
(the CLI prints `no pooled Codex account is available; link, re-authenticate
or pool a Codex account in Settings (reason: codex_pool_unavailable)`). A
schedule skips (or, once, holds) with the skip reason `codex_pool_unavailable`,
and an automatic MR rework is skipped. When every Codex login you hold is
disabled, the existing disabled-credential refusal applies instead (a 422 with
no reason; a schedule records `credential_disabled`). `uzi settings get` shows `Codex account
mode:` after the reserve line, and `--json` carries `codex_account_mode`.

### Harness overflow

```sh
uzi settings harness-overflow on
uzi settings harness-overflow off
uzi settings get
uzi settings get --json
```

`uzi settings harness-overflow on|off` controls the per-user boolean
`harness_overflow_enabled`, off by default. It matches **Settings → Run
defaults → Overflow to the other harness when my default is near its limits**.
The command writes `PUT /api/me/harness-overflow` with
`{"harness_overflow_enabled":true}` (or `false`); `--json` returns that
single boolean field. Other arguments are usage errors (exit 2). Human
output reads `Harness overflow: on (new runs, at creation)` or
`Harness overflow: off (new runs, at creation)`. The command reads your
settings back after the write (human output only; `--json` returns the single
boolean without the read-back); with the default harness automatic it prints
`Harness overflow: on (inactive: default harness is automatic)` (or `off`
likewise), and if the read-back fails it prints
`Harness overflow: on (saved; default harness could not be read)` and
reports the error. `uzi settings get` shows `Default harness: automatic
(chosen per run by weekly limits when both harnesses are usable)` (or `Default harness: claude` / `codex`)
after Codex account mode, then the same overflow line; its decoded settings
JSON includes `harness_overflow_enabled`.

`uzi settings get` ends with a `Judge runs on:` line for the per-user
[Judge runs on](./judge.md#judge-runs-on) setting: `Judge runs on: Same as the
run (default)` when unset, otherwise `Judge runs on: Claude (your setting)` or
`Judge runs on: Codex (your setting)`. `--json` carries the stored
`judge_runs_on` (`claude`, `codex` or `null`) and, in `effective`, the
`judge_harness` cell. Change it with `uzi settings set judge-runs-on`
([Changing model and effort settings](#changing-model-and-effort-settings)) or in
**Settings → Models → Helper runs**.

Overflow applies at creation to new implicit issue runs started manually,
by autopilot or by a schedule, with both harnesses usable, and only when your
default harness is an explicit Claude or Codex: with the default automatic it
is inactive, because uzi then
[chooses the harness by weekly limits](./rate-limits.md#how-the-automatic-default-picks-a-harness)
(reasons `auto_soonest_reset`, `auto_only_qualified` and `auto_fallback`).
Every creation with an unset default that does not take that automatic path
records `excluded`. Explicit
harnesses (including issue harness labels), run/schedule model pins,
Anthropic credential overrides and either raw saved Plan or Code cross-check
enable flag exclude overflow, even when a checker would be inactive for that
harness. Other run kinds and origins do not use overflow. A preferred score
below 20%, an other-harness score of at least 30%, and an advantage of at
least 15 percentage points are required; unknown comparisons keep the
preferred harness. The decision freezes atomically with creation; overflow
never changes an existing run or resume. See
[Worker model](./worker-model.md#overflow-to-the-other-harness) for setup and
[rate limits](./rate-limits.md#how-overflow-compares-headroom) for selected
accounts, Claude aggregation and capacity holds.

`uzi run get <id>` shows `HARNESS_PICK` rows headed `at creation:`. An `off`
or `excluded` decision was recorded before any usage was read, so it shows
only `preferred:`, `chosen:`, `reason:` and one line saying overflow was off
(`overflow off in settings`) or not considered (`overflow not considered`);
the stored reason does not say which exclusion applied, and `--json` still
carries every field. For every other
reason the last two rows are the weekly resets, `pref reset:` and `other reset:`, or
`claude reset:` and `codex reset:` for an `auto_*` reason (whose score,
measured and held rows are likewise labelled `claude` and `codex` instead of
`preferred`/`pref` and `other`). A reset reads as an RFC3339 UTC timestamp, or `unknown`. The TUI detail rail has **HARNESS at creation**, fitted as a whole block
when space permits; to fit the rail it shows a reset as `MM-DD HH:MMZ` UTC with the
year omitted (the reset falls within about a week after the run's creation). The web run page shows the same stored explanation.
These are owner-only readings, independent of live usage and claim-time
credential metadata. Legacy or unavailable decisions read `not recorded`.

In `uzi run get <id> --json`, `harness_decision` is an object with:

| Field | Meaning |
|---|---|
| `preferred`, `chosen` | Preferred harness before overflow and the run's stored harness. |
| `reason` | `off`, `excluded`, `unknown_usage`, `preferred` or `overflow`; for an unset default also `auto_soonest_reset`, `auto_only_qualified` or `auto_fallback`. |
| `preferred_score`, `other_score` | Nullable comparison percentages used for the thresholds. |
| `preferred_measured`, `other_measured` | Nullable measured headroom, kept separately from capacity holds. |
| `preferred_held`, `other_held` | Capacity-hold flags; Claude preferred means the complete token set is held, Claude receiver means any token is held. |
| `preferred_weekly_reset_at`, `other_weekly_reset_at` | Nullable RFC 3339 weekly resets of the compared accounts; `null` when unknown or already past at creation. Only `auto_*` reasons carry them. |

For an `auto_*` reason `preferred` is always `claude`: the `preferred_*`
fields describe Claude and the `other_*` fields describe Codex. A row created
before the weekly-reset fields existed shows them as `null` (unknown); a row
from before decisions were recorded reads `not recorded`.

Unknown numeric evidence is `null`, distinct from a measured zero. A hold
can make a preferred comparison zero with measured headroom still unknown.
The whole object is `null` for a legacy/unrecorded decision or a foreign
viewer, including an admin viewing another user's run. Generic mutation and
worker responses also leave it `null`; reads do not trigger a usage lookup.

### Slack notification settings

```sh
uzi settings slack get
uzi settings slack set --outcome card-only --progress card-only
uzi settings slack set --automation off
uzi settings slack set --outcome ping --progress ping --health ping --automation ping
uzi settings slack set --quiet 22:00-08:00 --decisions-respect-quiet
uzi settings slack set --quiet off
uzi settings slack set --digest 08:30
uzi settings slack set --digest 08:30 --automation digest-only
uzi settings slack set --automation ping --digest off
uzi settings slack set --show-run-details
uzi settings slack set --show-run-details=false
uzi settings slack get --json
```

`uzi settings slack get|set` reads and sets which Slack events ping you, the
same four choices as **Settings → Notifications → Choosing what pings you**
(see [Choosing what pings you](./slack.md#choosing-what-pings-you) for what each
class covers and what always posts). `set` takes one or more of `--outcome`,
`--progress`, `--health` (each `ping` or `card-only`) and `--automation` (`ping`,
`off` or `digest-only`); a class you omit keeps its stored value. `card_only`
is accepted as a spelling of `card-only`. An invalid value, or `set` with no
flag, is a usage error (exit 2) printed before any request. `set` with no flag
prints `nothing to set: pass at least one of --outcome, --progress, --health,
--automation, --quiet, --decisions-respect-quiet, --digest or
--show-run-details`.

`--show-run-details` turns on [Run card
details](./slack.md#run-card-details): the Now note, last activity and details
line on the live run card of an active run. The card is compact by default, and
`--show-run-details=false` returns to it. Saving it does not redraw a card; the
change shows on the card's next update. Omitting the flag keeps the stored
value.

Two more flags set [quiet hours](./slack.md#quiet-hours), the daily window in
which pings wait for one "While you were away" summary:

- `--quiet HH:MM-HH:MM` sets the window as two 24-hour times (`00:00` to
  `23:59`, two digits each) in your Slack time zone, for example
  `--quiet 22:00-08:00`. It may cross midnight and the two times must differ.
  The en dash that `get` prints (`22:00–08:00`) is accepted as the separator,
  so its output pastes back. `--quiet off` turns quiet hours off.
- `--decisions-respect-quiet` also makes plan gates and questions wait for the
  window to end; `--decisions-respect-quiet=false` turns that off. Without it,
  decisions post immediately. Account notices never wait.

A malformed `--quiet` value or equal times is a usage error (exit 2) printed
before any request. Omitting both flags keeps the stored window.

Two more settings control the [daily digest](./slack.md#daily-digest), one Slack
DM a day, and [Digest only](./slack.md#digest-only), which holds automation
notices for it:

- `--digest HH:MM` sets the digest time as a 24-hour time (`00:00` to `23:59`,
  two digits each) in your Slack time zone, for example `--digest 08:30`.
  `--digest off` turns the digest off. A malformed value is a usage error
  (exit 2) printed before any request. Omitting the flag keeps the stored time.
- `--automation digest-only` makes automation notices wait for the digest
  instead of posting a DM. It needs a digest time: choose it with
  `--digest HH:MM` in the same command, or after one is saved. Without a time
  the server refuses it with `Set a daily digest time before choosing Digest
  only for automation`. While automation is `digest-only`, `--digest off` alone
  is refused with `Choose Ping me or Off for automation first`; pass
  `--automation ping` or `--automation off` in the same command to turn the
  digest off. Both refusals are exit 2 and nothing is saved.

A server that predates the daily digest rejects `--digest` with `invalid request
body` and the CLI adds a hint that the server may predate the digest. `get`
prints no digest line for such a server, rather than `off`.

Both verbs print one line per class, the `Run card details` line, the
quiet-hours lines, the daily digest line and the line
`Not affected by the ping choices above: ...` (what the class choices leave
alone and what quiet hours can still hold):

```text
Run finished (outcome): card only
Progress: ping me
Health: ping me
Automation: off
Run card details: hidden (compact card)
Quiet hours: 22:00–08:00
Decisions wait during quiet hours: yes
Daily digest: 08:30
Time zone: Europe/Bucharest (from Slack)
Not affected by the ping choices above: decisions, holds that need you, scope-capped completions, credential switches, account notices. Quiet hours can hold all but account notices until the window ends (decisions only with --decisions-respect-quiet).
```

`Run card details` reads `shown` when the setting is on and `hidden (compact
card)` when it is off. `Quiet hours` reads `off` when no window is saved, and
`Daily digest` reads `off` when no digest time is saved; `Automation` reads
`digest only` under `digest-only`. The `Time zone` line, the zone both the quiet
window and the digest time are read in, reads `Time zone: UTC (Slack did not
report a time zone)` when Slack reported none; a server that predates quiet
hours prints no zone line, and a server that predates the digest prints no
`Daily digest` line.

`--json` returns the stored values as `outcome`, `progress`, `health` and
`automation` (wire values `ping`, `card_only` and `off`), plus `quiet_start` and
`quiet_end` (`"HH:MM"`, or `""` when off), `decisions_respect_quiet`,
`show_run_details` (boolean) and the
read-only `tz` and `tz_source` (`slack` or `utc_fallback`); with nothing saved,
every class is `ping`, quiet hours are off and `show_run_details` is `false`.
Automation can also read `digest_only`. `digest_at` is the digest time
(`"HH:MM"`) or `null` when the digest is off; the key is absent from a server
that predates the digest, which is not the same as off, so `--json` from such a
server has no `digest_at` key. The verbs call `GET` and `PUT /api/me/slack/prefs`,
which accept a `uzc_` Bearer token; the `PUT` is a partial update (a body with
none of the settings is a 400 reading `at least one of outcome, progress,
health, automation, quiet_start with quiet_end, decisions_respect_quiet,
digest_at, or show_run_details is required`) and a
read-only `uza_` admin token is refused with a 403. A server that predates the
route answers 404.

`uzi settings get` ends with a one-line summary, for example `Slack pings: run
finished ping · progress card only · health ping · automation off · quiet
hours 22:00–08:00 · run card details hidden (compact card) · daily digest 08:30 ·
time zone Europe/Bucharest` (the quiet-hours part appears only when a window is
set; the run card details part is always present, `shown` when Show run details
is on and `hidden (compact card)` when it is off; the daily digest part shows its
time or `off`, and is omitted for a server that predates the digest; the time
zone part appears only when quiet hours or a digest time is set). The whole line
is left out silently when the preferences cannot be read (a server that predates
the route included), and `--json` does not carry it; use `uzi settings slack
get --json`.

### Cross-check history

`uzi run cross-checks` reads one owner-only page of retained Plan and Code
attempts grouped by parent work run, including after consent is disabled.
Active/Past describes the union of retained attempt activity, independently
of parent status. Stage and outcome filter attempts without changing group
lifecycle. See [Cross-check history](./cross-check.md#browse-retained-cross-checks).

| Flag | Values and default |
|---|---|
| `--lifecycle` | `active` (default), `past` |
| `--stage` | `all` (default), `plan`, `code` |
| `--outcome` | `any` (default); with `past`: `didnt_finish`, `raised_issues`, `passed`, `replaced` |
| `--limit` | Groups per page, 1–25, default 25 |
| `--attempt-limit` | Attempts per parent, 2–20, default 10 |
| `--cursor` | Returned next-group cursor; excludes `--attempt-cursor` |
| `--attempt-cursor` | Returned older-attempt cursor; repeat for up to eight distinct parents |
| `--json` | Emit the bounded API envelope |

```sh
uzi run cross-checks
uzi run cross-checks --lifecycle past --stage plan --outcome raised_issues
uzi run cross-checks --lifecycle past --cursor '<next_cursor>'
uzi run cross-checks --lifecycle past \
  --attempt-cursor '<older_cursor_for_parent_a>' \
  --attempt-cursor '<older_cursor_for_parent_b>' --json
```

Copy opaque cursors from the preceding response and keep lifecycle, stage and
outcome unchanged. Group cursors allow 512 encoded bytes, attempt cursors 256
each, with at most eight and 3072 aggregate encoded bytes; the request target
allows 4096 bytes. These are explicit continuations, not a snapshot.
For `refresh_needed`, reload without cursors using the same filters.

Human output reports groups on this page, shown/matching/filtered/total
retained attempts, hidden active context and **Earlier rounds omitted: load
older attempts**. Attempts display in Plan-then-Code round order after the
API selects its bounded newest window. Check execution, recorded verdict and
effect on run are separate; unknown or missing checker evidence does not
prove completion. A historical approval does not certify a later candidate.

`--json` returns `{"groups":[...],"next_cursor":"..."}`, with
`next_cursor` omitted when absent. Groups include counts, `attempts`,
optional `older_cursor`/`omission` and `refresh_needed`; the
[API summary](./cross-check.md#page-sizes-and-continuation) describes the fields.
The command makes one request, never drains either cursor family automatically
and never fetches full findings or checker detail. Use `uzi run get <id>`
and `uzi run logs <checker-id>` for the existing detail surfaces.

### Plan cross-check evidence

`uzi whoami` shows your `PLAN CROSS-CHECK` consent value. Change it in
**Settings → Run defaults → Cross-check**; there is no CLI write verb for
this cookie-only consent setting.

`uzi run get <id>` shows `PLAN_CROSS_CHECK` for a current cross-check human
gate reason. Its `PLAN_CHECK_*` rows show the stored candidate's result,
reason, checker id, recorded model/effort, independent model/effort sources,
tokens/cost and findings. `PLAN_CHECK_MODEL_SOURCE` and
`PLAN_CHECK_EFFORT_SOURCE` show `pin` or `worker default`, and the effort also
`cross-check default` when unpinned; missing legacy or
unrecognized sources show `unknown`. JSON summary fields
`checker_model_source` and `checker_effort_source` remain nullable for legacy
records. Settings changes do not rewrite this recorded evidence. A human
revision changes the evidence prefix to `EARLIER_PLAN_CHECK_*` and adds a
warning that the check does not certify the current plan. Missing cost stays
unavailable; legacy `subscription` usage reads `no estimate`. Priced Codex
checks in either auth mode show API-equivalent cost, not a bill.

The human view bounds findings to 20 items and sends displayed text through
`Plain` for terminal/control sanitization. Use `uzi run get <id> --json` for
the structured `plan_cross_check_required`, `plan_cross_check_gate_reason`,
optional `plan_cross_check_diff_refusal` and optional `plan_cross_check_summary`
fields, or
`uzi run get <id> --field plan_cross_check_required` for the run's snapshot.
While the gate reason is `planning_diff_refused`, the `PLAN_CROSS_CHECK` row
appends the refusal sub-code with underscores shown as spaces, e.g.
`(unsupported entry)`; see
[planning-diff refusals](./cross-check.md#planning-diff-refusals).
A stored checker APPROVE and a current human gate can coexist: decide against
the displayed gate revision, not historical findings. See
[Cross-check](./cross-check.md) for fallbacks and terminal delivery failures.

For a run [checked before your review](./cross-check.md#checked-before-your-review),
`uzi run get <id>` adds these rows. `PLAN_CHECK_MODE` and the `passed` /
`not checked` / `checked an earlier version of this plan` results are specific
to that mode; the `PLAN_CHECK_ROUNDS` and `PLAN_CHECK_ROUND_<n>_*` rows
appear for any plan cross-check with recorded rounds (and `PLAN_CHECK_DEADLINE`
while its latest round is pending), auto-approved runs included:

| Row | Value |
|---|---|
| `PLAN_CHECK_MODE` | `checked before your review`. |
| `PLAN_CROSS_CHECK` | The gate result, for example `plan cross-check: passed after 2 rounds`, `plan cross-check: not checked` (once a plan is presented, or on a finished run), `plan cross-check: checked an earlier version of this plan`, or `plan cross-check: unavailable, not supported on this worker`. `passed` needs no gate reason, a latest check that approved and a check of the current plan. |
| `PLAN_CHECK_ROUNDS` | The number of rounds shown (at most 5). |
| `PLAN_CHECK_DEADLINE` | The checker deadline in RFC 3339 UTC, while the latest round is pending. |
| `PLAN_CHECK_ROUND_<n>_RESULT` | Round n's verdict. |
| `PLAN_CHECK_ROUND_<n>_SUMMARY`, `_<i>_FILE`, `_<i>_SEVERITY`, `_<i>_SUMMARY`, `_<i>_RATIONALE`, `_MORE` | Round n's findings (20 items at most, then `N findings omitted`). The latest round's findings appear in the `PLAN_CHECK_*` rows above instead. |
| `PLAN_CHECK_ROUND_<n>_RESPONSE_STATE` | `reported`, `truncated`, `not_reported`, `unknown`, `replanned_after_interruption`, `reported_in_presented_plan` or `no_following_candidate`. |
| `PLAN_CHECK_ROUND_<n>_RESPONSE` | `lead's response (unverified claims): ` followed by the "Cross-check dispositions" text of the next candidate, sanitized. It is the lead's claim, never a verified resolution, and may include older entries. |

After a human revision the `PLAN_CHECK_` rows use the `EARLIER_PLAN_CHECK_`
prefix like the rest of the evidence. In `--json`, `plan_cross_check_gated` is `true` for such a
run (omitted otherwise), and `plan_cross_check_summary` gains `rounds` and
`deadline_at`; an older server omits all three and the CLI prints no new rows.

### Code cross-check evidence

The coverage rows show every stored path, its assessment, reason and recorded-read flag, plus omitted-path, judgment and activity metadata. Legacy checks say "coverage not reported". This is an advisory account; see [Review coverage](./cross-check.md#review-coverage).

The [Code cross-check](./cross-check.md#code-cross-check) consent is set in
**Settings → Run defaults → Cross-check**; there is no CLI write verb for it.

`uzi run get <id>` prints a `CODE_CHECK` row for a run that took the setting
at creation: `Pending`, `Completed` or `Incomplete`, or `Pending · evidence
unavailable` / `Incomplete · outcome unavailable` when no summary is stored.
The rows after it, all prefixed `CODE_CHECK_`, are `REASON` (the reason class
with underscores shown as spaces), `CHECKED_SHA`, `CHECKER_ID`, `FAMILY`,
`MODEL`, `EFFORT`, `COST` and, when owner guidance applied, `GUIDANCE`
(`custom guidance applied (sha256 <12 hex>)`). `FINDINGS` reads `Findings
unavailable` when the stored findings cannot be read (the dispositions then
read `Dispositions unavailable`) or `No findings recorded` for an empty list. `DISPOSITIONS` reads `Pending
report`, `Finalized` or `Dispositions unavailable`; once finalized on a
completed check, `COUNTS` reads `N addressed, N declined, N not reported`.
Each finding adds `_ID`, `_SEVERITY`, `_PATH`, `_TITLE` and `_DETAIL` rows
(plus `_LINE` and, when reported, `_DISPOSITION` and `_DISPOSITION_REASON`),
numbered from 1 and bounded to 20 findings; `CODE_CHECK_MORE` counts the
rest. An interrupted attempt changes the prefix to `EARLIER_CODE_CHECK` and
reads `Earlier attempt evidence · incomplete: interrupted`. Displayed text
goes through the same terminal sanitization as the Plan rows.

`uzi run get <id> --json` carries `code_cross_check_required` and the
structured `code_cross_check_summary`.

`uzi repo list` has two columns for the per-repository owner settings:
`CHECK_GUIDANCE` is `none` or `set (N bytes)` and never prints the text, and
`CHECK_REPO_INSTRUCTIONS` is the instructions toggle. `--json` carries the
stored `code_cross_check_guidance` and `cross_check_repo_instructions_enabled`.
The CLI never writes either; use the **Code cross-check** panel on the Repos
page.

### Checker activity

A Plan or Code checker run records the paths it read and searched (see
[Checker activity](./cross-check.md#checker-activity)). The checker is a child
run of kind `cross_check`; its id is in the `PLAN_CHECK_CHECKER_ID` or
`CODE_CHECK_CHECKER_ID` row of the lead's `run get`.

`uzi run logs <checker-id>` prints each activity event as a human row in the
payload column, for example:

```
#7    status           cross-checker    activity capture started
#9    status           cross-checker    read api/cmd/uzi/run_get.go L1-200 · ok
#10   status           cross-checker    search api/internal/forge · 3 matches · ok
#11   status           cross-checker    read denied (outside checkout)
#14   status           cross-checker    activity summary: 4 reads, 1 search, 0 dropped, complete
```

A denied attempt outside the checkout shows the category and never the path;
a read of the Claude SDK spill file shows as `(tool output)`. A truncated
match count reads `N+ matches`. The row goes through the same terminal
sanitization and 200-character cell cap as other payloads. An event this CLI
does not recognise, or an activity payload that does not validate, keeps the
generic payload row, and `--json` always carries the raw payload.

`uzi run get <checker-id>` prints one `ACTIVITY` row for a `cross_check` run:

- `4 reads, 0 searches, 0 dropped, complete` (or `incomplete`): the summary for
  the run's current attempt.
- `activity capture in progress`: the run is not finished and its current
  attempt has emitted the start marker.
- `activity capture incomplete`: the run finished with a marker and no summary.
- `activity capture unavailable`: the run started and finished without a
  marker. A missing marker does not prove an older worker.
- `earlier attempt (generation N): ...`: an earlier attempt's summary, labelled
  and appended after the current state with `; `.
- `historical; current capture unknown: ...`: the API predates
  `claim_generation`, so the newest summary cannot be tied to the current
  attempt.

The row is omitted when there is nothing to say, and a log read error prints no
`ACTIVITY` row. The state is derived from the run's messages and its
`claim_generation`; a summary or marker from a higher generation than the run
reports is ignored.

A run's PRD-completion declaration is readable the same way:
`uzi run get <id> --field prd_done_path` (the repo-relative path the run
declared it moved a completed PRD to, e.g. `prds/done/72-x.md`) and <!-- check-docs:ignore-path: didactic example path, not a real PRD -->
`uzi run get <id> --field prd_patch_settled_at` (an RFC3339 timestamp once
the PRD-link patch lifecycle has settled, an empty line while still
pending). Both are emit-only-when-set on the human view too — `run get`
prints them as `PRD_MOVE` and `PRD_PATCH_SETTLED_AT` rows only when the run
has declared a move — and appear the same way under `--json`.

A running run's wall-clock stop time — the same clock the **near timeout**
[run-health](./run-health.md) flag (its `slow` value under `--json`) counts down
to — is readable the same way:
`uzi run get <id> --field deadline_at` (an RFC3339 timestamp, an empty line
when the run has none). It's set only while a non-`chat`, non-`judge`,
non-`interactive` run is actually `running`, so a queued run, a gated run, a
chat, and a finished run all print nothing. `run get`'s human view prints it
as a `DEADLINE` row right after `HEALTH`, folded to local time plus a
countdown (`15:20 · 1h05m left`, or `15:20 · stopping` once past) instead of
the raw timestamp, emit-only-when-set the same way `PRD_MOVE` is above. On a
run [extended](./run-health.md#giving-a-run-more-time) past its frozen
budget, the row gains a trailing `· +2h extended` clause naming the total
extra time granted so far.

`run get` also prints a `NOW` row right after the `MILESTONES` block: the
run's server-derived current activity, folded to
`<agent> · <agent_label> · <tool> <detail> · <age> ago` — the CLI twin of
the web run view's now line and the TUI's crew-rail/board second line (see
[Milestones and the now line](./run-activity.md#milestones-and-the-now-line)).
It's emit-only-when-set: absent for a terminal run or one with no recorded
activity, so a finished run and any pre-#1064 run print no such row.
When the lead has attributed agents to one or more in-progress milestones,
`run get` prints a `NOW <id>` row per attributed milestone instead of the
single global row — folded the same way, with live tool/age on only the
uniquely-matching lane and role · label alone on the rest; an in-progress
milestone the lead did not attribute gets no `NOW` row at all, just its
plain mark in the `MILESTONES` block. A run with no effective attribution
keeps the single global `NOW` row unchanged.
`run get` also prints a `PROGRESS` row for a live run: the server-derived
estimate, e.g. `≈70% · milestone 3 of 3` (`3 of 3 done` when no milestone is active), or a flag when a number would
mislead: `stalled · since HH:MM` (UTC), `waits on you · plan gate|question|follow-up`,
`parked · limit wait|pool wait|recovery wait|paused`, `queued` or `planning`
(see [Progress estimate](./run-activity.md#progress-estimate)). A run waiting
on a question can add ` · may be blocked by <id>` when the open question
mentions an issue another live run of the same owner and repo is working (a
hint, not a recorded dependency; see
[May be blocked by](./run-activity.md#may-be-blocked-by)). While the model-written
[Now summary](./run-activity.md#now-summary) is on and a note exists for the active
milestone, a percent row appends ` · now: <text> (model summary, 2m ago)`; the text is
untrusted model output printed as plain text, and `--json` carries it as
`progress.now_note` (`text`, `at`), present only on this single-run read. The row is
omitted when the run has no estimate and once the run is terminal. `--json` carries `progress` as an object (`null` for a terminal
run), so `--field progress` is a usage error (exit 2) while the run is live
and prints an empty line once it is terminal, as for `milestones`.
`--json` carries the full `current_activity` object; `current_activity` is
an object, so `--field current_activity` is the documented usage error
above (exit 2) even when the run has one — read it with `--json` instead.

`run get` also prints the [run summaries](./run-summaries.md), when they've
landed: an `INTENT` row (what the run will implement), a `PLAN SUMMARY` row
(what the proposed or approved plan will do), and one `DELTA` row per way
the plan diverged from the original ask. All three are emit-only-when-set —
a pre-feature run or one still queued prints none of them, and a seeded run
(one that skipped planning) prints its `INTENT` row but no `PLAN SUMMARY` or
`DELTA` rows. The scalar two are readable individually with
`--field summary_intent` / `--field summary_plan`; `summary_deltas` is an
array, so read it with `--json` instead.

`run get` also prints a run's inferred/hinted scheduling requirements (see
[Capability-aware scheduling](./capability-scheduling.md)), emit-only-when-set
like the rows above — a run predating the feature, or one whose plan-time
inference produced nothing, carries none of them: a `REQUIRED_CAPABILITIES`
row (the hard, closed-vocabulary set — today `docker`/`jvm` — a subset of
which the run's worker must have to claim and to clear the plan-approval
gate), a `REQUIRED_TOOLS` row (provisionable toolchains that will simply be
installed at run time, never a blocker), and a `SIZE_CLASS` row (`s`/`m`/`l`,
coarse repo size, which can floor large-repo budgets). All three are comma-joined where the value is a list, and
readable the same way under `--json`.

`IGNORED_INFERRED_CAPABILITIES` shows the run's captured repo inference policy
when non-empty. The JSON field is `ignored_inferred_capabilities`. This affects
inferred scheduling requirements only; explicit repo hints still win, and
`required_tools` is unchanged. Configure the policy in the repo's Tools panel
or through its settings API; the CLI has no repo-settings command.

`CAPABILITY_SOURCE` lists known repo-hint and inferred sources, current required
status, and ignored inference. `CAPABILITY_TRIGGER` lists bounded detector path
samples and reasons, with a note for omitted paths. `CAPABILITY_PROVENANCE` marks
unavailable history. The detail JSON field
`capability_provenance` includes `hints_known`, `inference_known` and per-capability
source flags, triggers and truncation. Unknown legacy provenance remains unknown;
an empty observed scan is distinct from missing evidence. Evidence stays outside
approval identity and summary polling.

`run get` also prints the lead agent's model and effort as two rows, emitted
only for a run with a lead agent (issue, CI-fix, prompt, self-improve,
MR-rework and non-review task runs; not review, cross-check, chat, job or
isolated-lane runs): `LEAD` is the run-page chip text without its `lead: `
prefix (for example `opus · high (requested xhigh)`), and `LEAD_SOURCE` joins
the chip's tooltip lines with `; ` (where each value came from and what the
runtime reported). Before a worker claims the run, `LEAD` reads `model and
effort resolve at claim`, or `<model> · effort resolves at claim` when a
schedule pinned the model; a claimed run with nothing recorded reads `not
recorded`. `--json` carries the full `lead_config` object. The values are
worker-attested and display only; see [See which model a run
used](./worker-model.md#see-which-model-a-run-used). The human view prints no
`MODEL` or `EFFORT` row (`LEAD` shows a schedule-frozen model itself and
`LEAD_SOURCE` labels it "fixed by schedule"): read the model a schedule froze with `--field model`.

### Lead model and effort history: `uzi run lead-config`

```
uzi run lead-config <run-id> [--json]
```

Lists every recorded lead configuration of a run, one row per recorded
snapshot (`SEQ`) across all claim attempts, so one phase entry usually has
several rows, newest attempt first and `plan` before `implement`
within an attempt. Columns: `GEN` (the claim attempt), `PHASE`, `ENTRY` (the
phase entry within the attempt), `SEQ` (the row number within the attempt
and phase; it keeps counting across that phase's entries), `REQUESTED` and
`SOURCE` (the model and effort uzi asked for, and where each came from),
`OBSERVED` and `EVIDENCE` (what the runtime reported, and how), and
`REPORTED` (an RFC 3339 UTC time, with ` (later changes not recorded)` when the
worker hit its per-phase row limit). A run with no lead agent, or whose worker
recorded nothing, prints `run <id> has no recorded lead config`.

- **Capped at 256 rows.** A longer history lists the first 256 rows and prints
  `showing the first 256 entries (newest attempt first); the rest are not
  listed`.
- **`--json`** prints the server response, `{"entries": [...], "truncated":
  bool}`, with each entry carrying `claim_generation` and the same fields as
  `lead_config.phases[]` in `run get --json`. `entries` is `[]` when empty.
- **Provider model with effort off.** On a run bound to a custom provider, a row whose model
  resolves to a model-map entry set to `off` on the run's frozen provider revision carries
  `provider_effort_off: true` (omitted otherwise). `SOURCE` then ends with `configured: effort off
  for this provider model`, and `run get` shows `configured: effort off for this provider model
  (requested high, this run)` (the requested level and where it came from). This records the
  configuration, not what the gateway received: `OBSERVED` stays what the runtime reported. See
  [Per-model reasoning effort](./providers.md#per-model-reasoning-effort).
- **Access.** Owner or admin, like `run get`; any other user gets a not-found
  error. It works with a `uzc_` CLI token (`GET /api/runs/{id}/lead-config`).
- **Display only.** Rows are attested by the worker and never feed billing,
  authorization or scheduling.

### Run status, and what `--follow` waits for

A run's raw `status` (in `run get --json`, `run list --json` and
`run get --field status`) is one of exactly **thirteen** values:
`queued`, `claimed`, `running`, `awaiting_approval`, `awaiting_input`,
`awaiting_followup`, `limit_wait`, `pool_wait`, `recovery_wait`, `paused`, `completed`,
`failed`, `cancelled`. Only the last three are **terminal**, and `uzi run logs
--follow` returns **only** on those three. The seven non-terminal parks it will
*not* stop at:

- `awaiting_approval` — the plan gate;
- `awaiting_input` — a clarifying question, answered with `run answer`;
- `awaiting_followup` — an interactive task (`uzi handoff --interactive`)
  parked after a clean `signal_done`, awaiting your next `run follow-up`; it
  does **not** auto-resume on its own — wind it down explicitly with `run
  stop`, or let its worker-side idle timeout finalize it — see [Interactive
  mode](./handoff.md#interactive-mode);
- `limit_wait` — parked on a Claude or Codex subscription usage window, promoted
  back to `queued` once past its `retry_not_before` (reset plus jitter, or bounded
  fallback when no usable reset is known); see [Paused on a usage limit](run-limit-wait.md).
  A custom-provider run's gateway rate limit also parks here, retries at 1, 5 and
  15 minutes and then waits for you; `uzi run resume` resumes it (see
  [A custom provider's gateway rate limit](run-limit-wait.md#a-custom-providers-gateway-rate-limit));
- `pool_wait` — an `auto` worker held because its Anthropic token pool is
  genuinely empty, resumed once a token is pooled — see [Letting uzi pick the
  token](anthropic-token.md#letting-uzi-pick-the-token-auto-selection);
- `recovery_wait` — parked to recover from a resumed turn that came back empty
  (no model activity) or hit a transient provider error; the sweep auto-resumes
  those interruptions on a capped backoff. Disk parks (`data_volume_full`) have
  three timed counted retries by default, then hold for owner Resume/Cancel;
  preventive parks stay uncounted and timed. See [Worker data volume full](run-recovery-wait.md#worker-data-volume-full).
  An Anthropic API spend limit or an exhausted prepaid credit balance
  (`anthropic_spend_limit`) is owner-held with no timer; see
  [Anthropic API spend limit](run-recovery-wait.md#anthropic-api-spend-limit).
  Empty-turn and resumed-gate recovery have no lifetime cap;
  negotiated `codex_idle_stall` parks instead have three timed retries by default,
  then require owner Resume/Cancel. See [Codex idle stalls](#codex-idle-stalls).
  Typed `provider_outage` parks use the elapsed streak bound and can become
  `paused` / `provider_unavailable` — see [Recovering
  from a transient interruption](run-recovery-wait.md). An exhausted worker-death episode also parks here with cause
  `worker_requeue_exhausted`, requiring explicit owner Resume or Cancel
  without an automatic timer. Retained-source budget exhaustion can use cause
  `retained_recovery_exhausted`: three timed retries by default, then an owner
  hold with no countdown. An integrity refusal uses `retained_recovery_adoption_failed`,
  requiring owner Resume or Cancel with no automatic retry (Resume is refused on the
  `secret_remediation_active` detail); it also holds a run whose
  predecessor an independent restore does not support (canonical, hosted or no boundary
  record), where no adoption was attempted. A retained continuation
  whose departure was never witnessed uses the server-only cause
  `retained_continuation_unwitnessed`, with the same owner-only Resume or Cancel.
  See [Retained recovery exhausted](#retained-recovery-exhausted),
  [Retained recovery adoption failed](#retained-recovery-adoption-failed) and
  [Unwitnessed continuation hold](#unwitnessed-continuation-hold). A Codex credential
  refresh or release that found the owner's vault locked also parks here
  (cause `vault_locked`); it takes the same capped backoff and no lifetime
  cap. The owner's successful explicit vault unlock or eligible foreground
  browser restore best-effort queues an already parked run promptly; the
  scheduled retry remains the fallback, and a worker starts it through the normal claim path — see
  [Vault locked](run-recovery-wait.md#vault-locked). A Codex subscription
  run can also park here because its account is quarantined or needs a fresh
  login (cause `codex_account_unavailable`); unlike the transient park it has
  no backoff or cap, and it resumes when the account is usable again, or fails
  if the run's credential binding changed — see [Codex
  account unavailable](run-recovery-wait.md#codex-account-unavailable).
- `paused`: an ordinary pause requested by the owner (`uzi run pause` or
  `/park`) or the run's lead (`park_run`), resumed on demand from the run
  page or `uzi run resume <id>`. The requester does not determine the display
  path: `park_run` and the owner's `/park` answer share the lead-park execution
  path; `uzi run pause` uses the owner path. See [Pausing and resuming a
  run](run-pause.md). An ordinary pause does **not** auto-resume. A `paused` run can also
  show **Iteration limit reached** (`hold_reason: iteration_budget_exhausted`):
  eligible runs with negotiated `iteration_park_version: 1` and authoritative
  persisted `completion_attempts = 0` park at iteration exhaustion. The owner chooses
  **Resume** or **Cancel**. Resume grants a fresh finite invocation allowance with
  no added wall time; if the wall budget is spent, **Extend**, then **Resume**.
  Extend alone leaves this hold paused; **Stop** is unavailable. See
  [Paused at the iteration limit](run-pause.md#paused-at-the-iteration-limit).
  Prior-attempt, excluded and legacy runs keep their existing dispositions.
  A `paused` run can instead be a **completion-blocked hold** on a run whose
  [structural completion interlock](run-completion-hold.md) couldn't finish a frozen milestone —
  same status, a different reason, and a different resume path
  (`uzi run decide <id> --continue`, not `run resume`). `run get` prints the
  distinction as a `COMPLETION` row reading `Completion blocked`, alongside
  emit-only-when-set `COMPLETION_UNMET`/`COMPLETION_ATTEMPTS`/`HOLD_CONTEXT`
  rows (the same fields under `--json`: `completion_phase`, `hold_reason`,
  `completion_unmet`, `completion_attempts`, `hold_context`) — an ordinary
  pause carries none of them. Before it parks that way, an interlocked run
  also passes through two running-state `COMPLETION` labels of its own —
  **Checking completion** and **Reworking unmet milestones** — still `status:
  running` underneath, not a distinct CLI status value. A `paused` run can
  also be **waiting on a disabled credential** (`hold_reason:
  credential_disabled`): a token or Codex login it needs was [disabled in
  Settings](anthropic-token.md#work-that-needs-a-disabled-token-waits). It
  resumes on its own once that credential is enabled again. `run get` prints
  a `HOLD` row reading `credential disabled` with the next step (enable it in
  Settings, or `uzi run set-token` where the run accepts a token switch),
  `run list` shows `paused (credential disabled)`, and the TUI draws it as
  `⊘ cred disabled` in NEEDS YOU.
  A `paused` run can also be **held on a model provider** (PRD #4320):
  `hold_reason: provider_destination_not_allowed` means the operator removed the provider's
  URL from `UZI_PROVIDER_ALLOWED_BASE_URLS`, and the run resumes by itself once it is allowed
  again; `hold_reason: provider_binding_stale` means the provider's key or revision changed
  after the run was created, so it cannot continue. `run get` prints a `HOLD` row reading
  `provider URL not allowed` or `provider binding changed`; `run logs --follow` and `run wait`
  name the next step (wait, or `uzi run cancel` and start a new run). `run resume` is refused with a 409 for both, and neither
  falls back to an Anthropic token. See [Model providers](./providers.md#what-a-run-keeps).
  A run bound to an [organization-funded key](./providers.md#organization-key) whose owner lost
  access is held as `hold_reason: provider_not_granted` (a `paused` issue, task or chat run). `run get`
  prints a `HOLD` row reading `provider access revoked` with the next step, and
  `run logs --follow` and a no-flag `run wait` stop on it with "held, provider access revoked; ask an
  admin for access, then Resume; Resume: uzi run resume <id>; Cancel: uzi run cancel <id>". Unlike the two
  holds above it is owner-resumable: once an admin restores access, `uzi run resume <id>` re-queues it
  and the next claim decides again (it parks again if access is still missing). A re-grant alone does
  not resume it. It appears in the TUI NEEDS YOU band. A judge or job ends with the typed reason
  instead of parking. A schedule skip for it reads "no longer granted the organization model
  provider".
  A `paused` run can also be **waiting because your credentials were reset**
  (`hold_reason: credentials_reset`): a Claude or chat run created before an
  admin-issued [account reset](auth-design.md) found no model credential at
  claim. `run get` prints a `HOLD` row reading `credentials were reset` with
  the action "add a credential in Settings; the run resumes automatically",
  and the web badge reads "waiting: credentials were reset". It resumes on its
  own once you add a credential; `run resume` and `run set-token` are refused
  with a 409 until then.
  A `paused` run can also be held after an owner token switch on a run with
  retained recovery work (`hold_reason: credential_switch_settling`, then
  `credential_switch_unsettled`). `run get` prints a `HOLD` row reading
  `credential switch settling` or `credential switch unsettled` with the next
  step, `run list` shows `paused (credential switch settling)` or `paused
  (credential switch unsettled)`, the TUI draws `⊘ settling` or `⊘ unsettled`
  in NEEDS YOU, and `run wait` with its default targets stops on either (a
  re-run `run wait` on a held run returns immediately). While settling, the
  worker is finishing its own operations; `run resume` and `run set-token` are
  refused with a 409 only while the holding worker is live and the same
  registration (the refusal lifts on the worker's acknowledgement, a stale
  heartbeat, worker removal or re-registration), and `run cancel` always works; see
  [Credential-switch holds](run-recovery.md#credential-switch-holds).
  `settling` means the worker is still finishing its own operations; `unsettled`
  means it finished them but did not prove the run's processes stopped (nothing
  was applied, and the next claim re-proves that). They are distinct states;
  the only change between them is `settling` to `unsettled`, when the worker acknowledges.
  On a worker with in-place switching, `run set-token` on a live Claude run
  switches the token without releasing the claim (same worker, same working
  directory; it resumes the same session, or, when the agent CLI confirms the
  session's saved transcript is missing from the run's home directory (for
  example the switch landed before it was saved, on any account), restarts once
  in a fresh session in the same directory with a `resume_lineage_break` notice,
  reason `credential_switch_resume_refused`, when its prompt can be rebuilt
  without the lost session (it cannot be, for example, for a session inherited
  from an earlier claim, earlier owner follow-ups, answers or guidance the lost
  session carried, an owner-approved completion scope or a superseded approved
  contract; [ADR-4201](../adr/4201-in-place-credential-switch.md) lists every
  condition);
  with a separate planning model, that fresh
  session must pass the planning settings check first. Otherwise no fresh
  session starts: the run is held when the refusal hit the planning settings
  check, else it fails with the original error).
  If the worker cannot prove whether that switch took effect, the run is
  `paused` with no hold reason and a `credential_switch_uncertain` message in
  the run feed (posted by the worker):
  On Claude, `uzi run resume <id>` re-resolves the token from the run's current
  choice. Codex new claims use the database-committed binding; set-token refuses
  paused Codex runs (422), and neither credential executes while unresolved. See [Paused after an uncertain token switch](./run-pause.md#paused-after-an-uncertain-token-switch).
  A `paused` run created with `--require-base` can also be **held because
  its kept work is not attested** (`hold_reason: base_attestation_missing`):
  it continued its own work, but no checkpoint proves that work was produced
  on the planned commit, so the agent never started. The work stays on the
  worker, and nothing resumes or extends it (`run resume`, `run extend`,
  `run set-token` and Stop are refused). `run get` prints a `HOLD` row
  reading `base not attested` with the next step: inspect custody with
  `uzi run recovery <id>`, recover the work with `uzi run export <id>
  --output <path>`, or start a successor run. See [Seeded
  plans](seeded-plans.md).
  A `paused` run can also be **held because its repo agents could not be
  read** (`hold_reason: repo_agent_source_unavailable`): the worker could not
  resolve, record or read the default-branch revision it reads
  `.claude/agents/` and `.codex/agents/` from, so the agent never started. `run get` prints a
  `HOLD` row reading `repo agents unreadable`; resume the run with
  `uzi run resume <id>` once the repository can be fetched, or cancel it. See
  [Repo agents](repo-agents.md#which-revision-is-read).
  A `paused` run can also be **held because its chosen model or effort cannot
  run on its harness** (`hold_reason: run_override_unavailable`): `run get`
  prints a `HOLD` row reading `model choice unavailable`, and `run wait` and
  `run logs --follow` print a notice naming the hold. `uzi run resume <id>` retries only
  if the choice has become available on that harness; otherwise cancel the run
  (`uzi run cancel <id>`) and start a new run with a different choice.
  A `paused` run can also be **held because the switch from its planning
  model and effort to its own could not be verified**
  (`hold_reason: phase_switch_unavailable`): `run get` prints a `HOLD` row
  reading `planning switch unavailable`, and `run wait` and `run logs --follow`
  print a notice naming the hold. `uzi run resume <id>` retries on a new
  claim, which verifies the switch again; `uzi run cancel <id>` ends the run.
  See [Planning model and effort](./worker-model.md#planning-model-and-effort).

For an ordinary pause, human `run get` makes one supplemental message read
(`tail=100`). Its pause detail reads **paused by the run's lead** for
`origin: lead_park` (including an owner's `/park` answer), **paused by its
owner** for `origin: owner` (`uzi run pause`), or neutral **paused** without
sufficient current evidence. The worker best-effort emits
this optional `origin` in a `paused` message after the server accepts the
park; delivery failure does not undo it. There is no new run DTO field:
`--json`, `--field` and raw `status: paused` stay unchanged, and these output
modes do not make the supplemental read.

Attribution considers the newest available `paused` marker first. It needs
a currently `paused` run with no `hold_reason`, a valid nonzero
`status_since`, a marker with a positive sequence and valid nonzero
`created_at >= status_since`, a known origin, and complete current message
coverage. An unusable newest marker leaves the label neutral rather than
falling back to an older marker. Failed reads also leave it neutral.
Pending pause fields and message prose do not establish origin. The label
names an execution path, not a person's identity or the reason for pausing.

The TUI and web run detail use their loaded messages without extra history
scans. Replay, gaps, read failures and status refreshes can temporarily leave
them neutral; follow notices without evidence can stay neutral too. Pause
time display has its own fallback and does not establish origin. System
hold presentation and remedies are unchanged. See
[Reading the pause label](run-pause.md#reading-the-pause-label).

`limit_wait` and timed `recovery_wait` causes auto-resume on a timer.
`worker_requeue_exhausted` instead requires owner Resume or Cancel; the Codex
account hold waits for its account. `anthropic_spend_limit` has no timer and needs owner Resume, Switch token or Cancel. `codex_idle_stall`, `data_volume_full` and
`retained_recovery_exhausted` retry when their timestamp is finite (even if due);
explicit NULL instead needs owner Resume/Cancel, and omitted timing is unknown. `retained_recovery_adoption_failed` requires
owner Resume/Cancel regardless of retry timing, including when it holds an unsupported restore predecessor. On the `secret_remediation_active` detail Resume is refused (409); export or operator recovery (an available archive may omit later work kept on the worker). Before Cancel, check that the exported archive or the operator recovery contains the work you need. Cancel ends the run. After Cancel, remove every flagged value from the recovered work locally, including from every unpublished commit that would be pushed (not just the working tree), and verify the resulting history no longer contains any of them before publishing. Then continue from the clean result: push the cleaned branch, or start a new run. A new run for the same issue is refused while the held run is open. `pool_wait` instead clears only when a token is
opted into the pool (or on demand with `uzi run resume-now`), so waiting alone
does not resume it.

So to wait for a plan gate or a clarification, use **`uzi run wait <id>`** (next
section). `--follow` can keep waiting at human gates; it stops at a disk owner
hold with Resume/Cancel guidance. If you see a `status` outside this list, the server is newer
than this binary — upgrade rather than trusting it to mean "active". (The live
`/api/ws` stream and `uzi tui` rewrite an unrecognised status to `unknown`; plain
`run get`/`run list --json` pass it through as-is.)

A `running` run whose agent is still drafting its plan, pre-approval, reads
**planning** instead — in the STATUS column of `run list`/`run get`, in the
TUI board and detail header's status chip, and on `admin runs` — so you can
tell "still proposing work" apart from "actively implementing" at a glance.
It's still the same `running` value underneath, not an additional status.

Human-facing STATUS labels distinguish human stops and required-base rejections
from execution failures:

| Raw `status` | `stop_kind` | `fail_origin` | Full CLI label |
|---|---|---|---|
| `cancelled` | Any value, missing or conflicting | Any | `stopped (cancelled)` |
| `failed` | `cancelled` | Any | `stopped (cancelled)` |
| `failed` | `plan_rejected` | Any | `stopped (plan rejected)` |
| `failed` | No human stop | `base_diverged` | `rejected` |

`run get` and `run list` use these full labels. The `admin runs` renderer
uses the same labels, but its endpoint lists active runs only; terminal
runs are not reachable through that listing. Human stops take precedence
over `needs landing`, even when the run carries recoverable work. When no human
stop applies, a raw `failed` run with `fail_origin: base_diverged` reads `rejected`,
before any `needs landing` presentation. On the web, its cause label is
`rejected: base changed`; the CLI origin field remains raw `base_diverged`. A plan rejection
keeps its `stopped (plan rejected)` label. Genuine
failures, including `stop_kind: auto_stopped`, keep their existing failure
or `needs landing` presentation.

TUI boards use compact `stopped`; the detail header expands it to the full
label above. Both use a neutral glyph and colour. Slack preserves
`Cancelled` for cancellations and shows `Stopped (plan rejected)` for a
failed run with `stop_kind: plan_rejected`.

These are presentation labels: raw JSON, scalar fields and status
transitions stay unchanged. Filtering raw `status: failed` in JSON still
includes failed-path cancellations, plan rejections and required-base
rejections. See [required-base changes](./run-activity.md#when-a-required-base-has-changed)
for rollout order and older payloads. `run list` exposes no `--status` flag;
`admin runs --all` takes one (see [Admin run debug](#admin-run-debug-reading-other-users-runs)).

### Provider outage recovery and owner hold

`recovery_wait` with cause `provider_outage` is a typed provider retry.
`run get` shows the count, streak start and next retry; `--json` carries
`provider_park_count` and `provider_park_streak_started_at`. The counter
belongs to the current streak, separately from the recovery backoff count.
The default elapsed bound is 24h from the first park; operators can change
`RUN_PROVIDER_PARK_MAX_DURATION` or use `0` to disable the hold while
typing/counting remain enabled. Positive completed `productive_turns` on
a provider park starts a new streak; the same evidence on an ordinary,
typed idle-stall or disk recovery park (`provider_progress_turns`) clears an
open streak. Provider-outage owner Resume, early credential-driven
promotion and credential switching clear it; automatic and vault-unlock
promotion preserve it. Detection is at the next qualifying park, with no
maximum overshoot promised.

At the bound, `paused` with `hold_reason: provider_unavailable` means the
run waits for its owner, without automatic retry or policy-driven failure.
`run get` and the TUI show Resume, Cancel and server-gated Stop hints.
Use `uzi run resume <id>` for a fresh attempt or `uzi run cancel <id>`.
For eligible Stop, run `uzi run stop <id>` to set the scope ceiling, then,
after success, `uzi run resume <id>`. There is no atomic Stop endpoint for
this hold. It requires a non-interactive milestone issue run and at least
one completed milestone; unavailable actions explain why. Existing
completion-permit and budget checks apply, and a provider outage during
finalization can open a new streak.

The hold retains the claim, worker affinity and the issue lock for issue
runs. Clone and HOME stay on the worker. Recovery depends on surviving
worker storage or an available verified recovery copy; it does not promise
that unpublished latest edits are available on another worker. A Codex run that
has been claimed once is held for its last worker and is never offered to another;
when its claimant provenance is valid, wait for that worker or follow the health
reason's restart advice. Runs claimed before this deployment have no recorded
claimant (no backfill): waiting cannot enable a fresh claim, even by their last
worker. An existing flight may continue through readoption under the existing
fences; otherwise cancel with `uzi run cancel <id>`. Cancellation does not itself
release custody
([details](./run-recovery.md#codex-runs-held-for-their-last-worker)).
`run wait` prints the provider retry/hold notice and continues waiting
through `paused` unless `--until paused` is selected.
See [Provider outage streaks](./run-recovery-wait.md#provider-outage-streaks)
for both harnesses, verified-capture limits and mixed-fleet compatibility.

### Publication parks and holds

A `recovery_wait` / `forge_unreachable` run whose `recovery_wait_phase` is
`publication` met a sustained forge outage while publishing finished work.
`uzi run get`, `--follow` and the TUI detail header share one line (the TUI
board row for an owner hold is shorter: `Publishing held · Resume
(publication-only)/Cancel · detail: enter`):

- Timed wait: `publishing paused: forge unreachable; waiting 12m of 24h,
  retry at 15:04`, or `waiting 12m, no limit` when
  `RUN_PROVIDER_PARK_MAX_DURATION` is `0`, followed by ` · PR #42` (GitHub,
  Forgejo), ` · MR !42` (GitLab) or ` · branch <name>` when known.
- Owner hold: `publishing held: <reason>`, with a fixed sentence per
  `publication_hold_reason` (`publication_retry_exhausted`,
  `publication_custodian_unavailable`, `publication_model_required`,
  `publication_source_unavailable`, `publication_intent_mismatch`,
  `publication_forge_auth_rejected`). An unrecognised reason is shown as
  unrecognised, and an unrecognised phase as a generic parked line.
- `publication_forge_auth_rejected` (the forge rejected the credentials while
  publishing; the work is kept) prints: `The forge rejected this run's
  credentials. Check or update the token in Settings → Forge, then Resume.`
  `uzi run recovery` prints the same sentence. `uzi run set-token` is refused
  while this hold is in place. After you fix the token, Resume queues one
  publication-only episode with the current token. If the forge's REST API still
  rejects the token, the next claim's token check fails and the run ends `failed`
  with fail origin `guardrail_blocked`; only the fresh claim hold is released and
  the original custody hold and work survive for recovery. If REST accepts it but
  git still rejects, the run holds again. See [Forge auth rejection at
  publication](./run-recovery-wait.md#forge-auth-rejection-at-publication).

A hold prints `Owner Resume or Cancel; no automatic resume.`, then
`uzi run resume <id>` (starts a new publication-only attempt; no model work)
and `uzi run cancel <id>`. Resume grants no other budget. The park does not
use or show the pre-clone forge park count.

With `--json` the run carries `recovery_wait_phase`, and while the run holds
an active publication intent `publication_wait_started_at`,
`publication_wait_limit_seconds`, `publication_hold_reason`,
`publication_first_wait_at`, `publication_park_total`, `publication_episode`
and `publication_intent`. The run's forge cooldown object adds `surfaces`
(`git`, `api`), the unverified evidence surfaces. See
[Forge unreachable while publishing](./run-recovery-wait.md#forge-unreachable-while-publishing).

### Worker recovery exhaustion

`recovery_wait` with cause `worker_requeue_exhausted` means automatic
worker-death recovery has stopped and the owner must Resume or Cancel.
`uzi run get <id>` shows `WORKER_RECOVERY` and `RECOVERY_EVIDENCE` rows:
the automatic limit (0 or N), episode used/remaining allowance, episode
number, lifetime charged `requeue_count`, historical checkpoint tip or
available capture at disposition time, and uncertainty flags. Checkpoint
and capture observations do not verify current availability or latest edits;
pending publication/capture, retained custody or unavailable server evidence
do not guarantee an archive/export. See [Worker recovery exhausted](run-recovery-wait.md#worker-recovery-exhausted)
for the exact evidence wording and server fallback.

With `--json`, `worker_recovery` is a typed object with `episode`,
`automatic_requeue_limit`, `episode_used`, `episode_remaining` and
`evidence`. Evidence has `checkpoint_tip`, `available_capture`,
`publication_uncertain`, `capture_uncertain`, `custody_uncertain`,
`unknown` and `recorded_at`; it is historical, not current export availability.

The owner can use `uzi run resume <id>` or the existing
`uzi run resume-now <id>` to release this exact run hold and queue one
explicit attempt. A new episode gets the current `RUN_MAX_REQUEUES`
automatic allowance; 0 grants none. Lifetime charges/readoption refunds and
the existing wall budget survive. The once-per-run finalize-resume exception
is initial-episode only and cannot exceed an owner-started episode's cap.
Timer, credential, vault, account and ordinary input events do not release
or renew this hold.

A default `uzi run wait <id>` stops on this cause; an explicit `--until`
retains exactly its selected status set, including when it is the default
set written explicitly. Ordinary recovery waits continue as before.
`uzi run logs <id> --follow` reports a change to this cause even when the
status stays `recovery_wait`. The TUI puts this hold in NEEDS YOU with
owner actions, counts and historical evidence, without a self-retry countdown.

### Codex policy hold

A run paused on a confirmed `codex_policy_hold` shows, in `uzi run get`, the
cause, the resume modes this episode accepts, a pending one-claim fresh start
and whether the required recovery head is verified. Cancel is the only other
action; there is no Stop. `--json` carries the same fields under `policy_hold`
(`hold_cause`, `resume_modes`, `pending_fresh`, `outcome_id`).

Resume it with the existing verb plus the policy flags:

```
uzi run resume-now <id> --policy-mode <mode> --episode <outcome_id> \
    [--guidance <text> | --guidance-file <path>] [--yes]
```

- `--policy-mode` is one of `preserve`, `fresh_from_saved_work`,
  `fresh_one_claim`; any other value is refused before a request is sent.
- `--episode` is required and must be the hold's `policy_hold.outcome_id` (a
  UUID). If the hold changed since you read it, the server answers 409
  "policy hold changed or does not match this mode; refresh the run and choose
  again"; run `uzi run get` again and choose again.
- `--guidance` and `--guidance-file` are mutually exclusive, optional, at most
  16000 bytes of UTF-8 with no NUL byte. Resending the same request after it was
  applied prints "already resumed (this request was applied earlier)"; the same
  request with different guidance is a 409 and the new guidance is not recorded.
- The mode's label and consequence are printed to stderr, then you confirm on a
  terminal. `--yes` skips the prompt; without a terminal and without `--yes`
  the command refuses and sends nothing.

| Mode | Label | Consequence |
|---|---|---|
| `preserve` | Resume the preserved conversation | Continues the same conversation with your guidance. If the conversation is missing or rejected, the run is held again; it never starts a new conversation. |
| `fresh_from_saved_work` | Fresh conversation from the saved work | Starts a fresh conversation from the saved work and resolves this refusal. Any earlier requirement to preserve the old conversation ends for the rest of the run, until a new refusal. |
| `fresh_one_claim` | Fresh conversation for one pickup | Lets exactly the next pickup start one new conversation from the saved work. Later pickups preserve that new conversation again; a fresh start that is never confirmed is held, not repeated. |

Without `--policy-mode`, `uzi run resume-now <id>` is unchanged.

### Codex live credential switch

`uzi run set-token <run-id> <label>` selects an enabled owner-owned Codex
subscription or OpenAI API-key label. Codex refuses `--auto`, `--default`
and `--inherit`; it does not use Anthropic pool or binding selection.
The web picker offers the same explicit choice. An ambiguous eligible label
(two or more matching credentials, compared case-insensitively) is refused before anything is written; rename a
credential in the web UI, since the CLI cannot rename, then retry. Running and worker-held
awaiting_approval/input/followup runs switch at the next safe boundary.
Claimed returns 409; queued and every park return 422, including worker-held
limit_wait/recovery_wait. Policy episodes unresolved at request or apply
refuse the switch; a busy refresh lease/intent asks you to retry.

Success keeps worker, generation and worktree without an attempt, custody
or reclaim transition. It attempts the saved session; confirmed provider
refusal alone permits a fresh thread and lineage notice, subject to
preservation holds. Unproven teardown keeps settling/unsettled custody.
An uncertain apply pauses with `credential_switch_uncertain`, and neither
credential executes until resolved. No release/reclaim fallback is added.
Real cross-account provider acceptance is unproven; owner two-account
acceptance remains pending and non-closing. See
[Codex switch and recovery limits](codex-credentials.md#switching-a-live-run).

### Codex idle stalls

`recovery_wait` / `codex_idle_stall` covers measured no-output and productive
Codex stalls. The default allows three automatic parks, then holds for the owner.
A finite `recovery_retry_not_before`, including a due timestamp, means timed
recovery; NULL means held with no countdown, and omitted timing means unknown.
The full worker ACK lacking a retry time is held; an omitted public DTO field
does not establish that fact.

Use `uzi run resume <id>` (or `resume-now`) to queue either form early, or
`uzi run cancel <id>` to end it. Resume clears the retry, resets the internal
idle count to 0, grants a fresh wall window and revokes the Codex capability.
It preserves lifetime recovery backoff, provider streak, session, affinity,
worker recovery episode and requeue baseline, with ordinary claim-release and
custody semantics. Timer promotion preserves the count and grants a fresh wall
window too; the default can therefore buy three extra full wall windows.
Claude `set-token` can promote a timed park; a held park returns a named 409
requiring Resume first. Codex `set-token` refuses these parks with 422.

Default wait and log follow stop for a NULL-retry hold, continue through finite
or unknown timing, and report finite-to-held changes within the same cause/status.
Explicit `--until` is unchanged. Same-session recovery requires a resolvable
ordinary unwired non-Docker path; retained-source and Docker recovery use fresh
paths/threads. Read `resume_lineage_break` warnings: recovery does not guarantee
exactly-once effects. See [Codex idle stalls](run-recovery-wait.md#codex-idle-stalls)
for progress accounting, source custody and deployment limits.

### Retained recovery exhausted

`recovery_wait` / `retained_recovery_exhausted` means a durably confirmed
retained-source recovery budget was exhausted. The default cap allows three
timed parks (roughly 1m, 2m, 4m plus jitter), then holds for the owner.
`retained_park_count` counts these retries, not worker-death requeues.
`worker_recovery` remains stored-episode and historical evidence; neither it
nor an earlier available archive proves latest-work coverage.

A finite `recovery_retry_not_before`, including a due timestamp, shows a timed
retry; NULL shows an owner hold with no countdown, and omitted timing is unknown.
Owner `uzi run resume <id>` or `resume-now` queues either form early and clears
its retry; `uzi run cancel <id>` ends either form. Resume preserves the count
and cap. Timer promotion grants a fresh run wall window, while manual Resume
preserves remaining wall budget and may require `uzi run extend` first.
Token/credential changes do not promote this cause.

Default wait and log follow stop at the owner-held form and continue through
timed retries; explicit `--until` keeps its status set. Follow reports a
finite-to-NULL transition even within the same cause/status. Both forms keep
source custody; execution release does not authorize deleting source. See
[Retained recovery exhausted](run-recovery-wait.md#retained-recovery-exhausted)
for renewal bounds, storage risks and rollout requirements.

### Retained recovery adoption failed

`recovery_wait` / `retained_recovery_adoption_failed` means retained adoption failed,
a predecessor needs secret-scan remediation review, or this release does not support
the predecessor for independent restore. The agent did not start. Local work and custody are
preserved; the run is owner-held with no automatic retry, regardless of a
displayed retry timestamp. In the #4058 predecessor-remediation case, Resume holds again unless
that remediation was resolved through a separately authorized route. The same cause
also holds a run whose predecessor an independent restore does not support (canonical,
hosted or no boundary record, when the earlier checks pass): the worker refused before
any source effect, adopted nothing and proved no quiescence; Resume holds again on the
same release, and an owner-held hosted run blocks its worker's ordinary image roll until
you cancel or discard it
([Run recovery](run-recovery.md#when-a-restarted-worker-continues-from-a-saved-pin-independent-restore)).

Read `uzi run recovery <id>` and export an available archive before deciding.
Use `uzi run resume <id>` (or `resume-now`) to request another bounded attempt,
or `uzi run cancel <id>` to end the run, except on the active detail below. Resume preserves remaining wall time
and may need `uzi run extend` first. It does not guarantee success: repeated
adoption failure holds again. An earlier archive may omit latest local work.
Timers, token changes and credential changes do not release this hold.

The run's `recovery_wait_detail` (shown by `uzi run get --json`) can qualify the hold:

- `secret_remediation_active`: the retained source still descends from a
  secret-scan-flagged commit, so retrying unchanged cannot help. `uzi run get`, `list`,
  `wait`, `inputs` and the TUI board and detail never offer Resume. The commands show both
  routes in their guidance line, then Cancel: export an available archive (`uzi run export <id> --output <path>`,
  which may omit later work kept on the worker; an archive is not proven to hold the
  latest work), or an operator recovers the retained work from worker storage
  ([Run recovery](run-recovery.md#retained-source-failure-and-local-proof)). Before Cancel,
  check that the exported archive or the operator recovery contains the work you need.
  Cancel ends the run. After Cancel, remove every flagged value from the recovered work
  locally, including from every unpublished commit that would be pushed (not just the
  working tree), and verify the resulting history no longer contains any of them before
  publishing. Then continue from the clean result: push the cleaned branch, or start a
  new run. A new run for the same issue is refused while the held run is open. The TUI
  detail pane shows one pointer row above Cancel (`Before Cancel, see the steps: uzi run recovery`),
  not the full steps. For an owner's `secret_remediation_active` run, `uzi run recovery`
  prints a `run <id> guidance: ...` line with the full guidance (not in `--json`, and not
  for `remediation_proof_unknown`). `uzi run resume` and
  `resume-now` return 409 before any write (no claim, generation, audit row or custody
  release): "The retained source is held under an active secret-scan remediation; Resume
  cannot succeed unchanged. An available recovery archive (`uzi run export <id>`) may
  omit later work kept on the worker; an operator can recover the retained work from
  worker storage. Before Cancel, check that the exported archive or the operator recovery
  contains the work you need. Cancel ends the run. After Cancel, remove every flagged value
  from the recovered work locally, including from every unpublished commit that would be
  pushed (not just the working tree), and verify the resulting history no longer contains
  any of them before publishing. Then continue from the clean result: push the cleaned branch, or
  start a new run. A new run for the same issue is refused while the held run is open."
- `remediation_proof_unknown`: the proof could not be verified, so a retry may help;
  the output says so and Resume stays available.
- absent: unclassified; the generic guidance above applies. The #4058 and #3644 holds
  stay unclassified.

**What was flagged (#4918).** On the first two details only, the run owner's single-run
read also says which proof stopped adoption. `uzi run get --json` carries
`recovery_wait_reason` (`finding_on_source`, `restricted_root_reachable`,
`restricted_root_on_related_tip` or `proof_unavailable`) and, with the first three
reasons, `recovery_wait_finding`: `commit` (12 hex characters), and, when the worker knew them,
`detector` (`gitleaks_rule` or `exact_value`), `rule_id`, `attribution`
(`commit_hit`, `object_history`, `scanned_tip`, `path_change` or `detector_commit`), the
`variable` NAME of a run variable and `more` (further findings, 1 to 999). There is no
path and no value field. The fields are owner-only: a non-owner admin, a list, a
summary and the Slack card never carry them. The human views draw them from the same
values:

- `uzi run get` prints a `REMEDIATION_REASON` row, `<reason> · <sentence>`, and for an
  active reason a `REMEDIATION_FINDING` row (omitted for `proof_unavailable`). The
  sentences are: "A secret-scan finding on the retained source." (`finding_on_source`),
  "A restricted commit is reachable from the retained source."
  (`restricted_root_reachable`), "A restricted commit is reachable from a related tip
  the guard must prove." (`restricted_root_on_related_tip`) and "The remediation proof
  was unavailable (missing, untrusted, unknown or stale)." (`proof_unavailable`).
- The finding line joins its fields with ` · `. For `finding_on_source` it is
  `<detector> · commit <commit> [· <qualifier>] · path withheld [· and <N> more]`; for a
  restricted commit, `restricted commit <commit> · earlier finding: <detector>
  [· <qualifier>] · path withheld`, or `restricted commit <commit> · detector unavailable
  · path withheld` when only the commit is known. The detector reads `Gitleaks rule
  <rule_id>`, `exact-value match of the provider key`, `exact-value match of run variable
  <NAME>` or `exact-value match of a run variable`. The qualifier follows the commit
  only when the worker could not tell it introduced the value: `commit returned by
  object-history lookup` (`object_history`), `scanned tip, introducing commit unknown`
  (`scanned_tip`) or `commit changes this path, introducing commit unknown`
  (`path_change`); `commit_hit` and `detector_commit` carry none. The path is always
  withheld.
- Evidence the API has not stored (it is written after the park is acknowledged, so it can
  lag the park or be missing), an unknown reason or a hold the worker could not classify
  shows `Reason not shown: not recorded for this hold, or visible to the run owner only.`
  as the reason and no finding row. An active reason without a record shows `Finding not
  recorded (detector and commit unavailable).`; a record this CLI does not recognise shows
  `Finding record in an unrecognised format.` and prints none of its values.
- The TUI recovery pane shows the same sentence and finding line, wrapped to the pane's
  width. `uzi run logs --follow` prints them once in its hold notice, when it first sees the
  park; if it reads the run before the evidence is stored it prints the fallback, and a later
  `uzi run get` or the TUI shows the evidence.
- A run with no detail, the #4058 and #3644 holds and `source_end_declined` show none of
  this and keep their generic text. [`uzi run recovery`](#reviewing-and-resolving-held-work-uzi-run-recovery--uzi-run-discard)
  prints the same lines.

Default wait and log follow stop for this owner decision, and the TUI marks
NEEDS YOU. Explicit `--until` keeps its selected status set. See
[Retained recovery adoption failed](run-recovery-wait.md#retained-recovery-adoption-failed)
for storage risks and rollout requirements.

### Unwitnessed continuation hold

`recovery_wait` / `retained_continuation_unwitnessed` means a retained
continuation (a run with an open custody hold from an earlier claim generation)
was claimed, its `running` report was refused, and no flight departure was
witnessed within twice the claim grace. The claim is released and local work and
custody are kept; there is **no automatic retry**. `uzi run get`, `list`, the
inputs view and the TUI show an owner hold. Read `uzi run recovery <id>`, then
`uzi run resume <id>` or `uzi run cancel <id>`. Default `uzi run wait` and log
follow stop for this decision; explicit `--until` keeps its status set. See
[Unwitnessed continuation hold](run-recovery-wait.md#unwitnessed-continuation-hold).

### Fresh resume: `uzi run fresh-resume`

```
uzi run fresh-resume <run-id> [--yes] [--request-id <uuid> [--selection-token <token>]]
```

Resumes a run held at a worker-exhaustion `recovery_wait` on a **separate persistent hosted worker**, seeded from the run's saved evidence (a recovery capture or the checkpoint ref). The feature is off unless the operator sets `UZI_FRESH_RESUME` ([Configuration](configuration.md)). Eligibility, how the evidence is chosen and what happens after the start are in [Fresh resume on a separate hosted worker](run-recovery.md#fresh-resume-on-a-separate-hosted-worker).

The command is **preview, then confirm, then start**:

1. **Preview.** It reads the server's preview and prints the evidence generation (`Ge`) and the run's latest claim generation, the evidence kind, the commit, the checkpoint ref or capture id, and any generations that saved no evidence.
2. **Cutoff text.** It prints what a fresh resume may lose or cost (edits after the evidence may be missing; the original worker's source and custody are kept; unsaved edits may be lost if that worker's volume is gone; a healthy seeded run counts one extra custody admission unit; a repeat fresh resume while two workers hold custody needs a third eligible worker). The text is printed on stderr before the prompt whatever `-q` or `-o json` say. With `--yes` it is printed only for human, non-quiet output.
3. **Confirm.** An interactive terminal is asked `Start a fresh resume on a separate hosted worker? [y/N]`; anything but `y` or `yes` aborts and starts nothing. Without a terminal and without `--yes` the command refuses with exit 2 and starts nothing.
4. **Start.** It posts the selection token from the preview with a request id and prints the transfer (`started`, or `already started by this request` for a replay). With `--json` it prints the transfer object (`id`, `run_id`, `request_id`, `state`, `replay`, `evidence_generation`, `kind`, `sha`, `capture_id` or `checkpoint_ref`, `admission_deadline`).

**One request id per confirm.** Each confirm action uses one UUID request id, generated for you unless you pass `--request-id`. If the start's reply is lost to a transport failure, the command retries the **same** request id up to twice, waiting the server's `Retry-After` or a short bounded backoff, and the server answers a replay with the existing transfer rather than creating a second. If the retries are used up, the error prints the retry hint: `retry with --request-id <uuid> --selection-token <token>`. Passing both flags starts directly with that token, without a new preview, so a replay still reaches the server while the transfer is active. `--request-id` alone still goes through the preview and cutoff text, and a `--selection-token` without `--request-id` is a usage error (exit 2). The request id must be a canonical lowercase UUID.

**Exit 5 on a refusal.** A run that is not eligible, or a start the server refuses, exits 5 with nothing started and a one-line explanation. The preview statuses and the 409 reasons are:

| Reason | Meaning |
| --- | --- |
| `disabled` | Fresh resume is not enabled on this instance. |
| `ineligible` | The run is not held in a state a fresh resume can start from. |
| `no_destination` | No other persistent hosted worker is online with fresh resume support. |
| `custody_limit` | Starting would take you past your custody hold limit. |
| `no_evidence`, `expired`, `unbound`, `prereq_unproven`, `ambiguous` | No usable evidence; see [how the evidence is chosen](run-recovery.md#how-the-evidence-is-chosen). |
| `in_progress`, `fresh_resume_in_progress` | A fresh resume of this run is already pending or claimed. |
| `stale_selection` | The selection changed since the preview; run the command again to review the new preview. |
| `request_completed` | That request id already finished; run the command again for a new preview. |

An unknown reason prints a generic refusal line and never the raw server text. With `--json`, a refused preview prints the preview object before exiting 5.

**The hold-line hint.** The hold line the CLI prints for a worker-recovery-exhausted hold and for a retained-recovery hold appends `Fresh resume on a separate hosted worker: uzi run fresh-resume <run-id>` when the run looks eligible (one of the four owner-held `recovery_wait` causes with an explicit null retry stamp, an `issue`, `mr_rework` or `self_improve` run, no `codex_policy_hold` or reserve pause, and not a claimed Codex run). The CLI can only check the fields it has, so the hint merely keeps the line off holds the server always refuses; the server stays the authority and may still refuse with `ineligible`.

### Waiting for a state: `uzi run wait`

`uzi run wait <id>` blocks until the run reaches a state you can act on — the
built-in primitive for driving a gated run headless, replacing the hand-rolled
`while … run get … sleep` poll loop. With no `--until` it stops on any
**actionable or terminal** state (`awaiting_approval`, `awaiting_input`,
`awaiting_followup`, `completed`, `failed`, `cancelled`) and waits through the
rest (`queued`/`claimed`/`running`/`limit_wait`/`pool_wait`/`recovery_wait`/`paused`),
except a default wait also stops at `recovery_wait` with cause
`worker_requeue_exhausted`, `worker_memory_pressure`,
`retained_recovery_adoption_failed`, `retained_continuation_unwitnessed`, or
owner-held `retained_recovery_exhausted` or `codex_idle_stall` (NULL retry), `anthropic_spend_limit` (an
Anthropic API spend-limit or exhausted-credit hold, Resume, Switch token or Cancel), and at a `paused` run held on
`base_attestation_missing`, `run_override_unavailable`, `phase_switch_unavailable`
or a credential-switch hold, for an owner decision:
timed limit and recovery waits retry on a timer, pool waits need an available pooled token,
and ordinary owner or lead pauses need `uzi run resume`. A bare `run wait` means
"wait for the plan gate, a clarification, an interactive task's park,
worker recovery exhaustion, **or** the end".

- It **exits 0** the moment a target state is reached — including if the run is
  already in one when you call it.
- It polls `GET /api/runs/:id` every `--interval` (default 3s) client-side (no
  server long-poll), printing each transition to **stderr**; `--json` prints the
  final run object (same shape as `run get --json`) to **stdout**.
- `--timeout <dur>` is opt-in and gives **exit 7** if it elapses before any
  target state. There is no default timeout: a healthy gated run stops at its
  gate, so a bare wait cannot hang.
- A single transient `6` (a server blip) is retried, not fatal; a `4` (not
  found) is immediate.
- `--until <a,b>` overrides the stop set, validated against the thirteen statuses.
- `--min-plan-seq <n>` is for waiting on a REVISED plan after `uzi run
  revise`: it makes the wait stop at `awaiting_approval` only once a plan
  message with seq greater than `<n>` exists, so it does not return on the
  stale pre-revise gate. It gates only the `awaiting_approval` stop; every
  other target still stops unconditionally. Default is off (`-1`); `0`
  means "wait for any plan" (a plan message's seq is always ≥ 1).

**Narrow the wait after approving.** A run lingers at `awaiting_approval` for a
beat after a successful `run approve` (the async flip to `running`), so the
second wait in a gated loop must exclude the gate it just cleared:

```
uzi run create --repo <id> --issue <iid> --json      # gated run
uzi run wait <id>                                     # returns at awaiting_approval
uzi run approve <id>
uzi run wait <id> --until completed,failed,cancelled  # narrowed, not a bare wait
uzi run get <id> --field mr_web_url                   # the MR, raw
```

## Bundled skill and session-start hook

**Two targets, one embedded body.** The CLI installs (and self-upgrades) the
same bundled skill into **two** harnesses: Claude Code
(`~/.claude/skills/uzi-cli/SKILL.md`) and Codex CLI
(`~/.agents/skills/uzi-cli/SKILL.md`, independent of `$CODEX_HOME`). Both
copies are generated from the binary's own command tree — neither ever drifts
from the CLI you actually have installed. Every executing non-skill `uzi`
command refreshes both, best-effort, before it runs (set
`UZI_SKILL_AUTO_UPGRADE=0` to disable that); the automatic path only ever
writes the Codex copy when a Codex config home already exists, so it never
litters a machine that doesn't run Codex.

All four `uzi skill` verbs (`status`, `install`, `install-hook`,
`uninstall-hook`) take `--target claude|codex|all`:

- **Omitted** (the default) — every auto-detected target: Claude always,
  Codex only when its config home (`$CODEX_HOME`, or `~/.codex` when unset)
  already exists as a directory.
- **`claude`** / **`codex`** — that target only. An explicit `codex` (or
  `all`) acts even when Codex was not auto-detected; `install`/`install-hook`
  then create the directories Codex needs, while `status`/`uninstall-hook`
  stay read-only/no-op over an absent directory.
- **`all`** — both targets, unconditionally.

`uzi skill install [--force] [--target ...]` refreshes the selected target(s)
explicitly — `--force` overwrites even a file you edited (your edit is
preserved to `SKILL.md.bak` first) — and `uzi skill status [--target ...]`
reports every selected target's path and whether it's installed and current.

**The session-start hook, opt-in.** The per-command refresh above only helps
once a `uzi` command has run — right after an upgrade, a fresh session can
still read the OLD skill before that happens. Run
`uzi skill install-hook [--target ...]` to narrow that window, for the
selected target(s):

- **Claude Code** — wires a `SessionStart` hook (matcher `startup`) into
  `~/.claude/settings.json` whose command is `uzi skill install --target
  claude`, so the skill is refreshed at session start rather than waiting for
  your next `uzi` command.
- **Codex CLI** — wires a `SessionStart` hook (matcher `startup|resume`) into
  `$CODEX_HOME/hooks.json` whose command is `uzi skill install --target
  codex`. Codex requires you to **review and trust the hook once via
  `/hooks`** before it runs — uzi never writes Codex trust state or
  `config.toml`, it only writes `hooks.json`.

The write is surgical and non-destructive, for either target:

- **Opt-in.** Nothing installs this for you; you run it yourself, once, per
  target.
- **Merged, not clobbered.** It adds just our one hook entry to the target's
  hook file, alongside any hooks other tools already put there — those are
  left untouched.
- **Backed up first.** The prior hook file is copied to a `.bak` sibling
  before the first write.
- **Abort on malformed JSON.** If the hook file exists but doesn't parse,
  `install-hook`/`uninstall-hook` refuse to touch it rather than risk
  clobbering a hand-maintained file.
- **Idempotent.** Running `uzi skill install-hook` again for the same
  target is a no-op — it detects the hook is already present.
- **Visible in status.** `uzi skill status` (and `--json`) reports every
  selected target, and per target whether its hook is installed and current,
  alongside the skill's own state.
- **Reversible.** `uzi skill uninstall-hook [--target ...]` removes the
  selected target's hook, leaving every sibling hook (and the other target's
  hook) intact.

The hook is best-effort and near-free to run: a failed refresh never blocks
session start, and `uzi skill install` is a version-gated no-op once the
skill is already current, so the hook costs almost nothing on a normal
session start.

**JSON output.** `uzi skill status|install|install-hook|uninstall-hook
--json` without `--target` keeps today's Claude-only top-level fields (for
compatibility with existing consumers) and adds a `targets` array covering
every attempted target; with `--target` (any value), the output is
`{targets}` only. `status` always reports every selected target, whichever
form the output takes.

## Product docs, offline: `uzi docs`

The CLI carries uzi's own conceptual and onboarding docs — the same pages the
web app renders at `/docs/:slug` — **embedded in the binary**, so you (or an
agent helping you get started) can read them with no server, no token, and no
network, exactly like `uzi version`. There is no `GET /api/docs` round-trip and
nothing to configure; the corpus ships inside `uzi` and is version-matched to
the release this binary was built from.

```sh
uzi docs list                       # the user-facing pages (slug · title · audience · order)
uzi docs list --audience all        # every page, incl. operator/design/contributor docs
uzi docs show getting-started       # print a page's markdown body
uzi docs search "connect a forge"   # find pages by a substring of the title or body
```

- **`list`** prints the docs for an audience, ordered the way the web index is.
  It defaults to `--audience user` (the onboarding-facing pages) and takes
  `--audience user|operator|design|contributor|all`. `--json` returns an array.
- **`show <slug>`** prints one page's raw markdown body (the slug is the
  filename without `.md`, e.g. `worker-setup`). An unknown slug exits 4 — with a
  "did you mean" suggestion when a similar slug exists; `--json` returns
  `{slug, meta, body}`.
- **`search <query>`** does a whole-query, case-insensitive substring match over
  every page's title and body (title matches rank first) and prints
  `slug · title · snippet`. It takes the same `--audience` filter and `--json`.
  This is the fastest way to find the page that answers a "how do I…" question.

All three read the embedded corpus directly, so they never contact a server —
they are exempt from the version-skew check for that reason, and work the same
whether or not a URL is configured. The single source of truth stays the
repo's `docs/` (see [the docs README](./README.md)); the CLI embeds a
drift-checked mirror, so a terminal answer and the in-app page cannot disagree.

## Config and credentials

`~/.config/uzi/config.toml` (URL, 0644) and `credentials.toml` (token, 0600 —
the CLI refuses to read it if it's group/world-readable). `$UZI_URL` and
`$UZI_TOKEN` override both files, which is why the headless path needs
neither.

⚠️ This path is fixed at `~/.config/uzi/` and does not honour
`$XDG_CONFIG_HOME` — deliberately: on at least one machine on this team that
variable points into a git-tracked, synced directory, and honouring it would
write a live token into version control.

### Named contexts

Both files hold a **map** of contexts, not a single slot — `config.toml` has
`[contexts.<name>]` (a URL) and `credentials.toml` has `[contexts.<name>]` (a
token), keyed by the same names. This is what lets the CLI hold several
credentials at once — say a `uzc_` owner token under `default` and a `uza_`
admin-read token under a second context named `admin` — instead of forcing you
to overwrite one with `uzi auth token` or juggle a `UZI_TOKEN=…` override per
invocation.

**Which context is active**, in order: the `--context`/`-c <name>` flag, then
`$UZI_CONTEXT`, then the sticky current context (set by `uzi context use`),
then `"default"`. An empty `--context`/`$UZI_CONTEXT` counts as unset. Only
after that is resolved do the per-invocation overrides from
[Authenticate](#3-authenticate) layer on top — `$UZI_TOKEN` still overrides
whatever token the context resolved to, and `$UZI_URL`/`--url` still override
the URL — so a headless job using plain `UZI_URL`+`UZI_TOKEN` behaves exactly
as before, whether or not contexts exist.

```
uzi context list                       # every stored context, its URL, token stored?, current
uzi context current                    # the sticky current context (or "default")
uzi context use <name>                 # set the sticky current context
uzi context set <name> --url <url>     # create/update a URL-only context
uzi context rm <name>                  # remove a context; resets current to "default" if it was current
```

`uzi auth token --context <name>` and `uzi login --context <name>` store the
credential under that context (an unknown name is **created** here — that's
the only way a context comes into being besides `context set`). `uzi auth
status --all` lists every stored context; a plain `uzi auth status` reports
just the active one. `uzi logout` removes only the active context's token,
leaving its URL in place.

**URL inheritance.** A context with no URL of its own inherits the `default`
context's URL (never its token), so the common case — two tokens against one
server — needs the URL stored just once, on `default`. **Multi-server
caution**: that inheritance is only right when every context talks to the same
server. A context aimed at a *different* server needs its own URL
(`uzi context set <name> --url <url>`) — otherwise it would send its token to
the wrong host.

**Security framing.** A context is pure client-side credential *selection* —
switching contexts never changes what a token can do. Authority is still the
token's server-enforced scope (a default `uzc_` token acts as your own user;
an admin-scoped `uza_` token is what `uzi admin …` needs — see
[Commands](#commands) above), so choosing the `admin` context above only works
because that token already carries `admin_ro`; a context never grants
capability it wasn't already given. The `0600` credentials-file rule and the
no-token-on-`argv` rule (above) hold for every context — they share the one
store.

## When your CLI is older than the server

A CLI that predates a server **silently drops response fields it does not know
about** — including under `--json`, where the field reads `null` while the
server holds a real value. That is a wrong answer rather than a missing
feature, and nothing used to say so. It happened for real: a `v0.11.8` binary
reported `anthropic_secret_label: null` for two runs whose labels the server
was serving perfectly well, and the web UI showed them correctly the whole time.

So every command now compares its own version against the server's and prints
one line to **stderr** when it is behind:

```
uzi: CLI v0.11.8 is behind server 0.14.0; some fields may be missing. Run: brew upgrade vtmocanu/tap/uzi-cli
```

A CLI owned by the RC formula names that formula even when it runs a stable
version. Ownership is resolved from the executable's Homebrew path without running
`brew`; if ownership is unknown, the stamped `-rc.N` suffix selects the RC remedy.
For example:

```
uzi: CLI v0.85.0-rc.2 is behind server 0.85.0-rc.3; some fields may be missing. Run: brew upgrade vtmocanu/tap/uzi-cli-rc
```

- **stderr, never stdout.** `--json` output stays byte-exact and parseable.
- **The exit code never changes.** A skew warning is not a failure.
- **Cached**, so it costs at most one short request per hour per server —
  recorded in `~/.config/uzi/version-check.json` (0644; it holds a version
  string and a hash of the server URL, no credentials). A failed probe is
  cached too, so an unreachable server does not slow every command down.
- **It clears the moment you upgrade.** The file stores the *server's* version,
  never a verdict, so the comparison is redone against your new binary on the
  very next command — there is no cache to wait out.
- **Silent when it cannot be sure.** A binary built from source normally reports
  `dev` rather than a release, and an unparseable version on either side means
  no warning at all. A manually stamped binary can also see this warning; its
  remedy follows its stamped release channel without probing Homebrew.
- **Not shown** when the CLI is *newer* than the server (nothing for you to do),
  under `--quiet`, or for `uzi logout`, `uzi auth token` and `uzi auth status`,
  which otherwise make no network call at all.

Set `UZI_VERSION_CHECK=0` to turn the check off entirely — for a test harness
that counts output lines, say. It is a poor substitute for upgrading.

## Managing tokens

> **A password change is NOT an incident-response control for CLI tokens. You
> must enumerate and revoke each one.**

If a laptop is lost, **Settings → Access → Revoke all** is the one-click
answer — it stops every `uzi` CLI and CI job using one of your tokens at
once. Since PRD #1907 it revokes your **product tokens** too (see below), in
the same step, so no CLI or product token of yours stays live (browser
sessions are not ended: sign out for that). If you'd rather keep some, the
token list gives you what you need to decide: `token_prefix`, `last_used_at`, and `last_used_ip`. Revoke anything
you don't recognise, and treat an unfamiliar `last_used_ip` as the signal to
revoke, not just a curiosity.

![Settings → Access, the CLI token list with the Revoke all button](img/cli-access-settings.png)

There is no per-request audit log for CLI tokens — `last_used_ip` (updated at
most once a minute) is the only detection control the design has, not a full
trail.

**Product tokens (`uzp_…`) are a separate credential.** A token you mint in
**Settings → Access → Product tokens** for an external product works only on
`/api/v1` and is not a CLI token: `uzi` cannot use one, so `UZI_TOKEN` must
hold a CLI token (`uzc_` or `uza_`), and the CLI refuses a `uzp_` value with an
error saying so. Like CLI tokens, product tokens are **not** revoked by a
password change or logout; Revoke all, revoking one token, an admin, disabling
or deleting the product, or deactivating the account does revoke them. Minting
and admin product management are browser-only; the CLI has just the read-only
`uzi admin products` (with an `ID` column for the product's OAuth `client_id`, a `JOB_TYPES` column showing the job types each product may start, and `CLIENT` and `SCOPES` columns for its [OAuth client](./oauth-clients.md) registration). See [Product tokens](./product-tokens.md).
