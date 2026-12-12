---
title: Agent source
order: 51
audience: user
---

# Agent source

An admin can point uzi at a git repository of agent role definitions and have
uzi periodically sync your [agent templates](./agent-templates.md) from it —
a shared, version-controlled roster instead of hand-editing each template in
the UI. **Off by default, with no repository URL pre-filled**: a fresh
install stays offline and runs only the shipped builtins until an admin
opts in.

Nothing a sync fetches ever reaches a run silently. Every sync only
**stages** a diff; an admin has to review it and click **Approve & apply**
before any role body actually changes — see
[Staging and approval](#staging-and-approval-nothing-applies-itself) below.

## 1. Configure it

Open **Admin → Instance → Agent source**:

1. **Repository URL** — an `https://` git URL. It must be on the operator's
   `AGENT_SOURCE_ALLOWED_BASE_URLS` allowlist (see
   [Configuration](./configuration.md#agent-source-repo-sync-prd-602)) or the
   save is rejected; ask whoever deployed uzi to add your host if it isn't
   listed yet. Leave it empty to keep the source disabled.
2. **Ref** — the tag, SHA, or branch to clone. **A pinned tag or SHA is the
   recommended form**; a floating branch works too, but it means every push
   to that branch flows into the next reconcile with no gate beyond the
   approval step below — the weaker posture.
3. **Source folder** — the repo-relative subfolder role files are read from.
   Leave it empty for the default `.claude/agents`; set it to point the sync
   at a subtree like `product-agents/` instead. It selects a subtree of the
   already-cloned, already-allowlisted repo, so it adds no new network reach —
   a leading `/`, a `..` segment, or a URL/scheme is rejected at save.
4. **Sync automatically on the interval below** — the enable toggle. Leaving
   it off doesn't stop you from syncing by hand (below); it only stops the
   timer.
5. **Sync interval** — how often the enabled timer discovers updates and
   stages the configured ref, as a Go duration (e.g. `1h`). Each tick checks
   advertised refs first, then syncs; either operation can fail without
   preventing the other. The timer does not bump the pin or apply templates.
6. **Access credential** — only needed for a private repo. Write-only:
   pasting a value seals it and it is never shown again; leave it blank to
   keep whatever is already stored.
7. Save.

Enabling the source is rejected unless both a repository URL and a ref are set — configure them first.

### Preset: follow the canonical roster

Instead of typing the fields above by hand, click **Use uzi skills preset**
to follow uzi's own shared roster at `github.com/vtmocanu/skills`. One click
fills:

- **Repository URL** → `https://github.com/vtmocanu/skills`.
- **Source folder** → `product-agents/`.
- **Ref** → the **latest semver tag, resolved at click time** — never a
  hardcoded version. The card asks the server to `git ls-remote` the source
  (a lightweight ref-advertisement round trip, no full clone) and fills in
  whatever tag comes back.

The preset only fills the form — nothing is saved or synced until you
review the values and click **Save**, the same as configuring the fields by
hand. Two preconditions to know before you click it:

- **The resolve needs `github.com` on this deployment's
  `AGENT_SOURCE_ALLOWED_BASE_URLS` allowlist** (see
  [Configuration](./configuration.md#agent-source-repo-sync-prd-602)) **and
  a public source.** If `github.com` isn't allowlisted, the resolve is
  refused and the URL and folder still get filled — set a ref by hand, or
  ask whoever deployed uzi to allowlist it and try again.
- **The preset syncs the same roles uzi already ships.** uzi's builtins are
  copies of that folder at the release commit pinned as `upstream_sha` in its
  `api/internal/agenttmpl/library/manifest.json`. Approving a sync of the preset
  at that release still does three things: it adds the library roles uzi does
  not ship as builtins (`release`, `tui-ux`, `skill-reviewer`) as global
  templates, on by default; it replaces any builtin an admin has edited (see
  below); and it marks the synced builtins as synced, so they stop taking
  shipped changes on boot. At a newer release it also brings newer role text
  before your next uzi upgrade; at an older one, older text. Use the preset for
  those reasons; otherwise point the source at your own roles repo, or leave it
  off.

## 2. Sync, review, approve

Once a repository URL is saved, click **Sync now** (or wait for an automatic
tick if enabled) to fetch the configured ref and stage what it finds. The card's
**Sync status** panel shows when it last synced, the fetched commit, and
counts of roles staged, changed, and failed.

### Update checks and the update badge

Next to **Sync now** is **Check for updates**. It does the same lightweight
`git ls-remote` (a ref-advertisement round trip, no full clone) the preset
above uses, but against the **saved, configured** source with its stored
credential, and it records what it finds — a check never stages or applies
anything on its own. The enabled automatic timer also runs this discovery
on the existing **Sync interval**, independently of staging the configured
ref. **Sync now** stages without checking for newer refs; **Check for updates**
discovers without staging. Neither action bumps the pin or applies templates.
Failed discovery preserves the last-good recorded facts; a staging failure
does not erase a successful discovery.

The **Sync status** panel then derives an "update available" badge from
what the last check found, plus the current configuration, with **no
further network call**. How the badge clears depends on the pin type: a
**tag-pinned** badge clears when you **bump the pin** to the newer tag
(approving an apply does not change the pinned ref, so an apply alone
leaves it showing), while a **branch-moved** badge clears once an **apply**
advances the last-applied SHA to match the tip recorded by the last check.
The comparison is against that recorded tip, not the live branch, so a
branch that moves again after the check needs another automatic discovery
or **Check for updates** to re-evaluate. What counts as
"newer" depends on how the source is pinned:

- **Tag-pinned** (e.g. `v1.2.0`) — the badge reads **"Update available:
  `<tag>`"** when the source's newest valid semver tag is strictly greater
  than the pinned one.
- **Branch-pinned**, or no ref set (the default branch) — the badge reads
  **"Source moved"** when the branch's tip has advanced past what was last
  applied. It doesn't say how far ahead; an exact "N commits behind" would
  need a full fetch and history walk, which the update check deliberately
  avoids.
- **SHA-pinned** (a full 40-character commit hash) — no badge. An exact SHA
  pin is intentionally frozen, so there's nothing to signal.

If a change is *also* already staged and awaiting your review, a note next
to the badge says so — distinguishing "the source moved past what's
running" from "a change is staged and waiting for your approval" (the
latter is the state described in
[Staging and approval](#staging-and-approval-nothing-applies-itself)
below).

When the tag-pinned badge is showing, a **Bump pin to `<tag>`** button
appears beside it. Clicking it only rewrites the saved **Ref** to that tag
— it doesn't sync or apply anything by itself. Click **Sync now**
afterward, then review and approve the staged diff as usual.

### Health and admin badges

[Admin Health](./admin-health.md#agent-source-updates) includes an
instance-scoped housekeeping check, `agentsource.update`, derived from the
same persisted discovery facts. It reads `warn` for an available update,
`ok` when a recorded check finds no update, `na` when disabled, unconfigured
or pinned to a full SHA, and `unknown` before a recorded check or when settings
cannot be read. It never reads `danger` and cannot trigger the Danger banner
or admin Danger notices. It does not diagnose sync failures or the age of
last-good discovery facts.

Warnings and unknowns contribute to the Admin sidebar and Health tab attention
counts. The **Instance** tab also shows a separate agent-source advisory mark:
update available for `warn`, status unavailable for `unknown`. Health's action
links directly to `/admin/settings#agent-source` to review the source. As with
the card badge, bumping a tag pin clears its update signal; applying a snapshot
matching the recorded branch tip clears a branch signal. A successful sync
alone does not clear either signal.

### Staging and approval: nothing applies itself

A sync clones the pinned ref, parses every `*.md`-shaped role file it finds
in the configured **Source folder** (default `.claude/agents`), and stops
there: the result is a **staged snapshot**, not a
change to your templates. The admin card shows the staged diff — which
roles are new, changed, unchanged, or removed, and why any role was skipped
— and only **Approve & apply** writes anything to `agent_templates`. This
approve-before-apply step is the primary control on this feature: a role
body is a system prompt for an agent that runs `Bash` and edits files, so a
human reads the diff before it can run anywhere.

### How a source's model maps

A source role has one `model:` value, which selects a pin for one harness:

- A recognized Codex role model — `gpt-5.6-sol`, `gpt-6-astra`,
  `gpt-6-luna`, `gpt-6-sol`, `gpt-6.1-sol`, `gpt-6.2-sol`, `gpt-6.2-astra` or `gpt-6.3-astra` — sets the Codex pin and
  leaves the Claude pin on **Default**.
- Any other valid, nonempty model sets the Claude pin and leaves the Codex
  pin on **Default**.
- An empty model leaves both pins on **Default**.

The same mapping is used for previews, diffs, and applying a snapshot.
The staged review shows separate **Claude model** and **Codex model** rows
so you can review both pins before approving changes to shared templates.
Staged snapshots retain the raw `model` value for compatibility; snapshots
staged before the upgrade use this mapping when applied too.

### How a source's effort maps

A source role may carry an optional `effort:` line. When it is exactly `low`,
`medium`, `high`, `xhigh` or `max` it becomes the role's **Claude effort** pin;
a source never sets a Codex effort. The staged review shows it as a **Claude
effort** row, with **Default** when the source has none. Any other value is
ignored: the role still stages with no effort pin, and the review flags the
ignored value without showing it. Snapshots staged before this upgrade carry no
effort and apply with none until the source's commit changes, since an
unchanged commit is not re-parsed.

### What approving does

- Approving a synced role replaces both stored model pins with the mapped
  values, including a locally set Codex pin. A pin left on **Default** by
  the source clears the corresponding stored pin. Effort pins follow the same
  rule: the role's Claude effort is replaced with the source's (or cleared when
  it has none), and a locally set Codex effort is cleared.
- A synced role sharing a name with an existing **builtin** overrides that
  builtin's body — the synced body is what's shown and run, not the shipped
  default. It stays a builtin — still labeled and grouped as one, still
  resettable to the embedded default via **Reset to
  default** (see [Agent templates](./agent-templates.md#resetting-a-builtin-template)).
  This replaces an admin's hand edits to that builtin too, and a synced builtin
  stops taking shipped changes on boot until it is reset.
- A synced role with a **new** name (no builtin or admin-authored global
  template by that name) is added as a global template, on by default like
  any other global template.
- A synced role whose name collides with an **admin-authored global
  template** is never applied — it's staged with a visible error and
  skipped, so a sync can never silently clobber an admin's own template.
- A role that **disappears** from the source on a later sync is
  de-provisioned: a synced-only global role is deleted, and an overridden
  builtin resets to its embedded body. A role you've since edited yourself
  (an `admin`-origin builtin) or one that was never synced is never touched
  by a source's removal.

A role also fails independently of the others — an unreachable repo, one
malformed role file, or a role that ends up with every tool denied fails
just that role, with a visible reason, while every other role and your
current templates are left exactly as they were.

## Provenance: the "synced" badge

A template whose body last came from the source repo shows a **synced**
badge on the Agents list and on its detail page, in place of the usual
"differs from shipped" drift badge — see
[Agent templates](./agent-templates.md#resetting-a-builtin-template) for
what that drift badge otherwise means. It tells you the body was written by
an admin approving a sync, not typed by hand and not the shipped default,
without implying it needs resetting.

If your source is uzi's own upstream role library (`product-agents/`), a
synced body at the tag your uzi release was built from is the same text uzi
ships: the builtins are unchanged copies of those files. Syncing an older tag
gives your agents older text than the release ships. A sync that overrides a
builtin keeps any tools uzi adds to that builtin (for example the fact-checker's
forge tools), because the source library cannot list them. That holds when the
source role lists its tools; a source role that lists none inherits the default
set, which does not include uzi's forge tools.

## Known limitation: an untrusted source can hide characters in a role body

The template editor renders a role's body as plain text — it is never
executed as markup, so a hidden character there cannot run anything on its
own. But a body pulled from a source repo can still carry invisible
characters (bidi overrides, zero-width characters, other control
characters) that make the rendered text look different from what it
actually says. The staged-review preview strips these before you see them
and flags **"hidden formatting characters were removed from this
preview"** when it does, so you know the raw body (the one that's actually
applied) differs from what's shown — but the flag is an honesty signal, not
a filter on what gets stored. Treat a role body from a source repo you
don't fully trust the same way you'd treat any other code you're about to
run: read it, don't skim it.

## Clone size limit

A sync clones the tip of the pinned ref, and before it decodes anything it checks the size the fetched pack would **inflate to**. A repo whose tip has a single object over 64 MiB, more than 512 MiB in total once reconstructed, or more than 50,000 objects, is refused and the sync fails with an error naming the pack-size budget (`pack exceeds inflation budget`) instead of inflating into the api's memory. (The clone is still limited to 48 MiB on the wire and 60 seconds.) Ordinary repos are far under this, but it is a change for a very large, highly compressible repo that previously synced: if you hit it, point the source at a smaller repo. The same pre-scan guards [product skill sets](./skills.md#product-skills), with tighter limits (16 MiB per object, 64 MiB in total).

## Trust model

The design and threat model behind approve-before-apply, the SSRF
allowlist, the sealed credential, and ref pinning are recorded in
[ADR-0602](../adr/0602-agent-source-repo-sync.md).

## From the CLI: read-only

`uzi admin agent-source get` prints the config (URL, ref, folder, enabled,
interval, and whether a credential is set — never its value); `uzi admin agent-source
status` prints the sync status (last sync/apply time and SHA, staged
counts, whether a snapshot is pending review) plus the derived update
signal — `update_available`, and (once a check has run) `latest_ref` and
`update_checked_at`. These are computed the same way the web badge is: from
the last automatic or manual discovery result plus the live config, with no
network call from the CLI itself. Both commands are read-only, like every
other `uzi admin` command — see [uzi CLI](./cli.md#commands). Setting up
the source, and clicking **Sync now**, **Check for updates**, **Bump pin**,
and **Approve & apply** stay web-only actions, from **Admin → Instance
settings → Agent source** in the browser.

`uzi admin agent-source status --json` includes derived `claude_model` and
`codex_model` fields for staged roles, using the same mapping shown in the
approval review, plus the staged `effort`. It keeps `model` as the raw source
value for compatibility.
The command's text output is unchanged.
