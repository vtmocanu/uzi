---
title: Issue trackers (YouTrack and Asana)
order: 76
audience: user
---

# Issue trackers (YouTrack and Asana)

A repo can take its issues from a YouTrack or Asana project while its code, merge
requests and CI stay on its forge.

## Before you start (operator)

The operator must set `ISSUE_TRACKER_ALLOWED_BASE_URLS` (Helm
`issueTracker.allowedBaseURLs`). It is empty by default, so no connection can
be made until it is set. Entries are a bare `https://host[:port]`: https scheme
and host only. A YouTrack served under a context path (such as `/youtrack`) is
not supported. See [Configuration](./configuration.md).

## Connect

In Settings → Issue trackers, choose the tracker kind and its allowed base URL.
For YouTrack, open Profile → Account Security → New token and select the YouTrack
scope. For Asana, follow the [workspace setup](#asana) below. Paste the token
into the form and select **Connect**.

uzi seals the token and keeps it on the API server. To rotate it, connect again
with the same kind and base URL. A linked connection must keep the same account
and, for Asana, the same workspace. Only unlinked connections can be deleted.

## Link a repo

A repo that was never enabled and is not yet linked offers "Link to an issue
tracker" on the Repos page, but only when the operator has set the allowed base
URLs or you have an issue tracker connection. With neither, the Repos page looks
as it did before. Choose the connection, the project and the eligibility tag, and tick
"They can edit issues in this project". The choice cannot be changed afterwards
(no unlink or relink). A repo that was ever enabled cannot be linked: that
includes every repo that existed when issue tracker links were added and a repo
that was enabled, then removed and listed again. Link in the web before
anything enables the repo, including `/server setup`.

uzi tracks the eligibility tag by ID, so a rename keeps working and a second
tag with the same name does not qualify an issue. On YouTrack the following
sharing rules apply.

- The connection's account must be able to apply the tag, and so must the people
  who start work by tagging.
- A named group never establishes the connection account's own access. It counts
  for others only when YouTrack reports at least two members for it (a missing
  count does not count). So a tag shared only with a named group can be refused
  at link time: share the eligibility tag with named users or with All Users.
- Tag sharing is checked at link time. Whether those people can edit issues in
  the project is not checked, and the admin confirms it.

## A plain State field is required

On YouTrack, uzi needs the project's State field to be a plain one it can read. A project
whose State field is run by a state-machine workflow rule in YouTrack is not
supported, and neither is one whose State field the connection's account cannot
read as a plain State field.

At link time uzi reads the first page (up to 100) of the project's issues, with
the same permission it uses to take issues in, and refuses the project if any
issue's State field is run by a state machine. The link is refused with:

> project ABC uses a state-machine workflow on its State field; uzi needs a
> plain State field. Link a project with a plain State field, or remove the
> state-machine rule from the State field in YouTrack.

The link is also refused if an issue's response lists no State field, or lists
one that is not a plain State field, for example because the connection's
account is not allowed to see the field, or the project has no field by that
name. It is refused with:

> uzi could not read project ABC's State field as a plain State field
> (issuetracker: the State field could not be read as a plain State field: issue
> "ABC-12"). The connection's account may not be allowed to see the State field,
> or the project has no field by that name. Let that account see the State field
> in YouTrack, or link a project whose State field it can read.

The same refusal is shown on the "Map States" panel (reading and saving the
mapping). Nothing is linked or saved. If issues in the first page show both
problems, the state-machine reason is shown, because it is the more specific one.

If the check cannot be made (YouTrack answers 403 or 404, is unreachable, or
returns issues none of which is in that project), the link fails with `could not check project
ABC's State field` and the reason. Nothing is linked.

A project with no issues yet links, because there is nothing to check. It is
checked on its first State write, and that write fails closed if the State field
turns out to be run by a state machine or cannot be read as a plain State field.
Before every State write uzi checks the issue's own field again.

On a repo that is already linked to such a project (state machine or unreadable
State field), nothing is written:

- The "Map States" panel shows the reason.
- Moving, closing or reopening a card answers 409 with the reason, and the card
  stays where it was.
- A run retries its State move for up to 30 minutes without writing, then
  gives up; the merge request watch skips the move.

To fix it, link another project (a new link needs a repo that was never enabled)
or remove the state-machine rule from the State field in YouTrack. For an
unreadable State field, let the connection's account see the State field in
YouTrack (field visibility and permissions), check that the project has a State
field, or link a project whose State field it can read.

## Map board columns to States

On a linked repo each board column maps to one State, plus the open State and
the closed State. The closed State must mean done (for example Fixed or Done),
never Won't fix; uzi refuses it. Moving a card into an unmapped column is
refused until it is mapped. Use "Map States" on the repo row or in the board's
column settings.

The web shows an issue's key (for example `ABC-12`, from the project short name
stored at link time) on the board (cards, search, screen-reader labels), the
issue page (header, breadcrumb), the runs list and run page heading, created-issue
lists, the findings group-file notice, the board's needs-attention strip and
the run options name. It still shows `#number` in the
overview run row, the needs-decision card, triage, a schedule's last fire,
proposal cards, the command menu and the capacity rail.

## Not offered on a linked repo

Autopilot, GitHub Projects v2 sync, creating repo labels, eligibility by
assigning the issue to the uzi bot, and changing the issue source after the
first enable.

Only comments from the connection's account can reach a run. On YouTrack, a
scheduled run can auto-approve its plan only for an issue that account reported
and whose title and body only it edited. On Asana, scheduled plans always wait
for a person to approve them.

## An issue moved to another YouTrack project

It gets a new number there, so uzi treats it as gone from the linked project.
Later issue writes for a live run are skipped and logged, the run's code side
(branch, MR, CI) continues, and the next full sync (every
`FORGE_RECONCILE_EVERY`-th poll, default 10) removes it from the board.

## Asana

### Connect a workspace

1. Ask the operator to add `https://app.asana.com` to
   `ISSUE_TRACKER_ALLOWED_BASE_URLS` (Helm `issueTracker.allowedBaseURLs`).
   `FORGE_ALLOWED_BASE_URLS` controls code hosts separately.
2. Use a dedicated Asana account that belongs only to the projects uzi should
   see. A personal access token has the same access as its owner.
3. In Settings → Issue trackers, choose **Asana** and the Asana base URL. Paste
   the personal access token. Leave **Workspace GID** blank to use the account's
   only workspace. If the account belongs to several, Connect returns workspace
   names and GIDs. Choose or enter the intended GID, paste the token again and
   connect. A user can connect one Asana workspace.

### Link a project and map its sections

Create a separate eligibility tag for each project. With the token's account,
apply it once to a task in the project that other members can see. This makes
the existing tag discoverable in their Asana tag picker and helps them avoid
creating another tag with the same name. On the Repos page, link the project
and select that tag by its GID.

In **Map States**, choose a project section for the open State and a different
section for each column you map. Choose **Completed** for the closed State.
Give each section a distinct name and reserve `Completed` for task completion.
Moving a card changes its section in the linked project. Closing marks the
task complete. Reopening marks it incomplete and moves it to the target section.

### Poll cost

Each enabled repo lists all tasks carrying its eligibility tag across the
workspace on every `FORGE_POLL_INTERVAL`. Intake makes one Asana request per
page of up to 100 tagged tasks, including one request for an empty tag. For
example, 240 tagged tasks take three requests before retries, even if only
ten belong to the linked project. Completed tasks count. Sharing a tag between
projects makes each repo pay for the same pages and can exhaust the listing
limits before uzi filters by project. If a listing exceeds a limit, intake
fails and keeps the existing cards. A successful full reconciliation removes
cards for tasks that lost the tag or left the project.

Board actions and runs also use the token. On a rate limit (HTTP 429), uzi
honours a short `Retry-After` when the request deadline allows it.

### Feature parity for an Asana-linked repo

| Feature | Asana behavior |
|---|---|
| Intake | Tasks in the linked project qualify by eligibility tag GID. Assigning a task to the connection's account does not qualify it. |
| Issue keys and links | uzi derives the prefix from the project name and assigns a number per project. The board and issue page link to the Asana task. |
| Run input and worker issue reads | The worker can read the title, plain-text body and eligible comments through the usual issue routes. |
| Scheduled auto-approval | Every scheduled plan needs human approval. Asana's story history cannot establish who wrote the current title and body. |
| Board moves, close and reopen | Columns map to sections of the linked project. The closed State is `Completed`. Close or reopen Approval tasks directly in Asana. If a task changes sections during a reopen, check its section before retrying. |
| Create an issue | The board, findings, judge, review and proposals create tasks in the linked project's open section. |
| Lifecycle comments and merge request links | uzi posts comments as Asana stories, including the merge request link. The merge request body refers to the uzi key and omits the Asana permalink. |
| PRD link in the task description | Unavailable. Writing the plain-text body would discard rich formatting. |
| Autopilot and changing the issue source after first enable | Unavailable, as on other linked repos. |
| Privilege checks, claim, settle, CI, merge requests, clone and push | The code host handles these operations. |

## From the CLI

`uzi issue-tracker list` and `uzi repo issue-tracker-states <repo>` are
read-only. Connecting and linking are in the web only, because they take a token
or change the repo's issue source. See [CLI](./cli.md).
