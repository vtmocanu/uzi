# Merge mechanics: the ruleset, the admin merge, a red main, post-merge CI

Moved from the `uzi-watcher` skill (2026-09-17); this is the canonical home. Paths like
`scripts/...` are relative to `.agents/skills/uzi-lander/`.

## Merging past branch protection

`main` is guarded by a **ruleset** (`protect-main`, not classic protection, so a
`gh api …/branches/main/protection` call 404s while rules are still enforced; read the live
rules with `gh api repos/OWNER/REPO/rules/branches/main`): 1 approving non-author review
(`require_last_push_approval`, `dismiss_stale_reviews_on_push`) + up-to-date branch
(`strict`) + required status checks. The admin role bypasses that whole ruleset
(`bypass_mode: always`). A second ruleset, `protect-main-integrity`, refuses force-pushes to
`main` and its deletion for everyone, admins included. If a push or merge is refused, read
the refusal and stop rather than forcing.

- **Convention: squash** for every PR (the commit carries the PR title and `(#PR)`, which is
  what the release CHANGELOG cites). Add `--delete-branch`. `merge.sh --method merge` exists
  for the rare case that wants a merge commit.
- **Stacked PRs: retarget before merging their base.** Deleting a branch that open PRs use
  as their base closes them, and GitHub refuses to reopen them. `merge.sh` refuses with exit
  16 (`STACKED_BASE`) and names them: run `gh pr edit N --base main` for each, then re-run.
  `--no-delete-branch` skips the check only when the repo's automatic branch deletion is off.
- **The PR author is the bot account** (e.g. `vtmocanu-uzi`), distinct from your `gh`
  identity, so a human review from you satisfies the review rule — it is not a self-review.
- **Renovate PRs are the exception: Renovate authors as the repo owner.** GitHub forbids self-approval, and a granted approval is dismissed by the next
  update-branch push, so the approval rule can never be met: `--admin` is the only path.
  Reach for it directly rather than update-branching first.
- **Lockfile stacking.** Back-to-back merges of PRs sharing a generated lockfile
  (`api/go.mod`+`api/go.sum`, `agent/package-lock.json`) conflict once one lands, though each
  was clean alone; GitHub refuses the next with `Pull Request has merge conflicts`. For your
  own branch, `git fetch origin main` first (a stale `origin/main` silently omits a sibling's
  bump), `git merge origin/main`, take the union of the bumps, regenerate (`go mod tidy`, or
  `npm install --package-lock-only` in the package dir), `go build ./...`, push, merge. CI
  runs `npm ci`, so a lockfile regenerated under a newer local npm is fine while consistent
  with `package.json`. A Renovate branch you never push to: Renovate rebases it only in
  its weekly window; between windows see references/renovate.md. Right after a resolution push, a stale `merge conflicts` is
  GitHub's async mergeability lag: re-check `mergeable` after a few seconds and retry.
- **`gh pr merge` is intermittently blocked by the harness auto-mode classifier.** It is
  not deterministic; a retry often succeeds. When the user has authorized admin merges,
  merge with `--admin` (it clears the review, up-to-date, and status-check gates at once).
  `scripts/merge.sh OWNER/REPO PR --expect-head SHA` does exactly this, re-checking the head
  and the rework lane at the last moment and confirming the PR actually reads `MERGED`:

  ```
  gh pr merge PR --repo OWNER/REPO --squash --delete-branch --admin
  ```

  **Never route around a classifier denial by other means** — retry, or hand the exact
  command to the user to run via a `!`-prefixed shell line, or ask them to add a
  `gh pr merge` allow rule.
- **`BEHIND` after an earlier merge** is expected (main moved). A BEHIND PR that also
  carries a migration-number collision or a conflict needs `scripts/land-prep.sh`
  (rebase or merge + renumber + lease push) first.
- **Merging behind main.** `--admin` may land a BEHIND PR on its existing exact-head CI,
  with no fresh run on a head containing current main, only when every condition below
  holds, rechecked immediately before `merge.sh`. Otherwise, or when unsure, update the
  branch, get the rebase-lane buddy review and wait for fresh exact-head CI.
  - Required CI is green on the exact head, and that run finished within the last 24 hours.
  - `main` is not red. No required check on its current tip has failed. Its latest
    completed, non-cancelled required CI result passed, judged across the whole required
    check set, not a single green job or a partial dispatch. An in-progress tip does not
    block: it has no verdict yet, so the latest completed result decides. Any observed required-check
    failure does, except for the fix itself, even while sibling jobs still run. A later-finishing rerun on
    an older SHA never hides a failure on a newer `main` commit. If the result cannot be
    established, wait. Leave at least 5 minutes between merges to `main`, and follow a merge
    coordinator's GO/WAIT when one is running.
  - The buddy's `APPROVE` is pinned to the head, and the merge is clean (no conflict).
  - The main delta (`merge-base..origin/main`) and the PR are independent. Use the whole
    component as the unit: `api/` (with `docs/`, which `api` embeds), `controller/`,
    `web/`, `agent/`, `deploy/`. Separate Go directories in one module are not independent.
    Documentation paths (`prds/`, `adr/`, `changelog.d/`, `specs/`) are independent only
    after checking what repository checks read them: doc links (`check-docs:web`), spec
    numbering, changelog checks and embeds. A move, deletion or shared validation input
    there takes fresh CI.
  - Neither the PR nor the main delta touches a migration, a generated or shared contract
    (sqlc output and `queries/`, `api/openapi/`, `fixtures/`, run-kind or protocol lists), or
    build and test infrastructure (`Taskfile.yml`, `.github/workflows/`, `scripts/`,
    `go.mod`/`go.sum`, `package.json`, lockfiles, `tsconfig*`, `.golangci.yml`, vite/vitest
    config).
  - Neither side is trust-boundary, auth, untrusted-input or security work.

  Before merging, record an eligibility receipt in the trail or the merge note:
  - the tested head, its CI run id and completion time;
  - the tested base when known; otherwise compare from the PR's merge-base and do not claim
    an unverified tested base;
  - the current main SHA and its observed tip check state, kept apart from the evidence
    used: the SHA, run ids, conclusions and completion times of the completed required CI
    cited (it may be an ancestor);
  - the coordinator's GO/WAIT, when one runs, and the previous merge time for the spacing;
  - the full delta, including renames as old and new paths;
  - the component, dependency and exclusion assessment;
  - the pinned buddy verdict.
  Re-read head and main immediately before `merge.sh`; any change voids the receipt until
  it is recomputed. Unclear inputs take fresh CI; no dependency-analysis tooling is needed.

  Examples: a `web/`-only PR after main changed only `api/` merges on its green head, but
  only if every other condition holds and the API/DTO contract the web side uses is
  unchanged. Component separation alone does not prove that. An `agent/test` PR after main
  changed `agent/src` needs fresh CI; any PR after main touched `Taskfile.yml` needs fresh
  CI. Post-merge main CI detects a residual integration failure; it does not prevent one.
  This default never bypasses another required check, review, classifier refusal or a
  stronger repository rule. A user's per-queue rule, stricter or looser, overrides it for
  that queue.
- Merging is **outward-facing**: unless the user pre-authorized it (they chose Auto mode,
  or said "merge as admin"), surface the MR + your review and get their OK first.
- **Merge each PR the moment it is review-clean and CI-green — do NOT hold the whole
  batch to the end.** A landed PR exercises `main` CI while you work the rest, so an
  integration break surfaces early instead of all at once at the finish. Keep the phase
  order (our PRs before the routine renovate batch — references/batch.md).
- **`--admin` does NOT bypass a real git conflict.** It clears the ruleset gates (review,
  up-to-date, status checks), but a `gh pr merge` returning `Pull Request has merge
  conflicts` or `the merge commit cannot be cleanly created` is a git-level conflict —
  resolve it locally with `scripts/land-prep.sh` (it merges `origin/main` in, rather than
  rebasing, for a branch holding merge commits; `--merge` forces that), then merge.
- **Parallel PRs collide on hand-edited shared files (ARCHITECTURE.md, a shared handler),
  and each merge re-conflicts the next.** A two-PR edit of DIFFERENT regions three-way-merges
  clean; only overlapping hunks conflict. `specs/ai.md` is frozen (issue #1317) and no
  longer a conflict site.
- **After merging PRs that edited `docs/`, watch for the embedded-docs drift guard.**
  `TestEmbeddedDocsMatchSource` requires `api/internal/uzidocs/embed/*.md` to mirror
  `docs/*.md` byte-for-byte (PRD #567). A PR that changed `docs/` but branched before the
  mirror existed lands without regenerating it, so `main` goes red post-merge even though
  every PR was green. Fix on `main`: `task docs:sync` + commit (docs-only, direct to main
  is the norm here).

## A red `main` blocks every open PR

GitHub tests each PR as branch **merged with base**, so a broken `main` fails `validate-*`
on every PR at once. A `[skip ci]` doc/PRD commit is the classic cause — it never ran CI,
so a `check-docs` break (e.g. a backticked `adr/…` or `prds/…` path that does not exist
yet) sits on `main` unseen. Diagnose from a PR's failing job log (`gh run view --log-failed`,
or `gh api --allow-escape-sequences …/jobs/JOB_ID/logs`), confirm the fault is on `main` (not the PR's own diff),
then fix it. A **docs-only** fix direct to `main` is the norm here (releases land that way);
the `check-docs` opt-out for a forward-referenced artifact is a `check-docs:ignore-path`
HTML-comment marker on the line. **Never push non-doc code to `main`.**

## Post-merge CI, and fixing failures

Poll the gating runs' jobs for the merge SHA with **`scripts/watch-run-ci.sh --sha "$MERGE_SHA" --follow`**,
using the runtime-appropriate verified completion route in *Waiting, uniformly*.
`MERGE_SHA` is the exact full SHA emitted by `merge.sh`;
never type or hand-complete a prefix. The watcher resolves it through GitHub before polling
and exits 3 when it is invalid or unknown. It exits on the first confirmed failing gating job rather
than waiting for the whole run; advisory (schedule/workflow_dispatch) runs are only reported
from the listing. Keep the owned callback/log receipt; do not re-author
a poll loop per merge:

```
<this skill's directory>/scripts/watch-run-ci.sh --sha "$MERGE_SHA" --follow --interval 60 --max-ticks 200
```

It exits **0** when at least one gating run exists for the SHA and every gating run is green,
**1** on a real red (`failure`/`timed_out`/`startup_failure`/`action_required`), **2** on
timeout, **3** when no gating run ever appeared (or gh failed). Runs triggered by `schedule`
or `workflow_dispatch` are **advisory**: they never decide the exit, and before each verdict
exit the watcher prints an `ADVISORY` block listing them (`ADVISORY  <state>  <id>  <event>  <name>`;
state is the run's status until it completes, then its conclusion). On the closing exits 2 and 3
the block is cached from the last complete listing and its header names that tick (`from tick K`);
whenever no advisory run is on record (on any verdict exit) it prints `ADVISORY: none observed in a complete listing`. A run with a missing,
null or unrecognised event is gating. A manual dispatch that must gate is watched by run ID, not
by `--sha`. A SHA with only advisory runs is never green: the watcher keeps polling for a
gating run and ends in exit 3 if none appears.

**The listing limit.** The watcher lists runs with `--limit 51`. A listing of at most 50 runs
is complete; one that reaches 51 rows may be truncated, so that tick gives no verdict (no green,
red, supersession or `--follow` switch) and the watcher polls again. If that persists to
`--max-ticks`, it ends in exit 2; when the last tick reached the limit the closing line names it.
That exit 2 is not cleared by re-arming: watch the gating `ci.yml` / `kind-smoke.yml` runs by run ID instead. On supersession, `--follow` resolves the current branch
head, prints `FOLLOW sha=OLD -> NEW` for each switch and watches within the original
`--max-ticks` budget. The final result covers the last watched SHA, a descendant that contains
your merge. Main runs finish rather than cancel (#2561), so the followed head may wait for a
whole running run before its own starts: pass `--max-ticks 200`, and treat exit 2 as still
pending, never as red; re-arm it, unless it names the listing limit (above). A finished run for an older (ancestor) SHA does not cover
your merge. Without `--follow`,
supersession exits **4** (see below).

**Exit 0 means "every gating run that EXISTS for the SHA is green" (at least one) — NOT "the
full expected workflow set ran."** Measured 2026-09-02 (a docs-only fix commit to `main`, `f015f1f`): only
the `CodeQL` run existed for the SHA, and `ci.yml`/`kind-smoke.yml` never dispatched, so
the watcher saw one green run and exited 0 — a *partial* dispatch read as a full green. A
`[skip ci]` commit landing on top can also leave the current HEAD with no full CI run at all.
So a green on a **prds/docs-only or `[skip ci]`-adjacent** push does **not** prove
`validate-web`/`validate-api` ran. When you pushed a fix whose whole point is a gate
(e.g. a `check-docs` fix), confirm it another way: run the gate locally (`task check-docs:web`
etc.), OR wait for the next real code-change dispatch (the fix rides into a following PR's
merged-with-base CI) to be the authoritative green. The reliable authority for merge-readiness
stays the PR's OWN checks (`watch-pr.sh`), which run `pull_request`-triggered full CI; a bare
green `main` badge can be a subset. *(A future improvement: derive the EXPECTED workflow set
from the last known-good `main` commit's runs and fail closed until each expected workflow
has a completed run for the target SHA.)*

**merge.sh refusals (exit 10 exceptions, exits 12-15).**

- Exit 10 exceptions: a running `ci.yml`/`kind-smoke.yml` run finishes since #4107 and is allowed when the PR leaves that file alone; also allowed when its tag is already on origin and `release-ci-coverage.py` reports it covered without that run: the line names the rule.
- For `vtmocanu/uzi` main, exit 12 means main changed changelog-policy files since the PR's merge-base: rebase or merge main, wait for fresh exact-head CI, re-run `merge.sh`; merges outside it bypass this guard.
- That check uses the helper's own checkout and an exact GitHub origin URL allowlist for `vtmocanu/uzi`.
- Exit 13 (`MIGRATION_COLLISION`): an added/renamed/copied migration is at or below the live base head: renumber with `land-prep.sh`, then get fresh exact-head CI and review. Unreadable PR files or base migrations: exit 2. The check shares takeover's parser; a base move outside the lander lock after the snapshot remains a race.
- Exit 14 (`ACTIVE_HELPER`): wait or cancel with terminal/custody verification. Exit 4: ownership unreadable. Neither permits out-of-band merge.
- Exit 15 (`CHANGELOG_FRAGMENTS_UNCITED`): 2+ added fragments, no headline cites the PR or a same-repo issue this merge closes; add `#PR` to one.

**merge.sh's release-guard read (#4670).** Before merging, `merge.sh` lists main's
non-completed runs per status to look for a `chore(release):` commit's CI. A `total_count` that
disagrees between pages, or with the records fetched, can be a listing that changed mid-read, so
it is re-read up to 3 times (2, 4 and 6 s of added backoff); a mismatch that persists across all
4 reads refuses with exit 2. A failed call, empty output, more than one JSON value, a malformed
page, record or count, or a `total_count` above 1000 refuses at once, with no retry.

Before local repair, follow SKILL.md's **Main-CI repair ownership** check: inspect ci_watch schedules and episode run IDs, agree one fixer, and settle any existing repair. A scheduled repair is a prompt run on its own branch, not a ci_fix or a direct main push.

On red, read each failed job and classify: **code / conflict / missing-file** → fix on a
branch, PR, merge, re-watch (never push code to `main`); **flaky** (passes on isolated
re-run; `gh run rerun <run-id> --failed`) → file an issue, do not chase. Rerun only while
that SHA is still the `main` head: a rerun of an older SHA joins the `ci-refs/heads/main`
concurrency group and cancels the head's run, and the next push cancels the rerun. Otherwise
watch the current head's run, which covers your change; **infra / can't-fix**
→ report and stop. Green = done. This is the local session fixing CI, NOT uzi's `ci_autofix`
(which only touches pre-merge `agent/*` branches). The watcher prints two commands per
failed job. Its `gh api --allow-escape-sequences repos/O/R/actions/jobs/JOB/logs` command
returns the completed job's full log immediately, even while sibling jobs keep the workflow
run in progress; `gh run view RUN --job JOB --log-failed` may refuse until that whole run is
terminal. When only the failed step name is needed, use
`gh api repos/O/R/actions/jobs/JOB --jq '.steps[]|select(.conclusion=="failure")|.name'`.

**`conclusion == cancelled` is almost never a failure: it is concurrency
supersession.** On a PR branch a newer push cancels the in-progress run. On `main`,
`ci.yml` and `kind-smoke.yml` let the running run finish (pilot, #2561): the group keeps one
pending run, and a newer merge replaces that pending run, which then shows `cancelled`
without having started. **Do not read `cancelled` as red.** A finished `main` run covers
every commit merged since the previous finished run, so confirm the run that includes your
commit (`git merge-base --is-ancestor <yours> <run head>`) goes green. If a peer session
owns that newer commit (coordinate via SendMessage), its green is theirs to watch and
report. Rerun only the current tip: rerunning an older `main` commit replaces the pending
tip run. On a PR, rerun only the current head's run: a rerun of a superseded head's run joins
the PR's concurrency group and cancels the current head's run (2026-11-09, #4113).

## Post-merge publish steps

A plan may end with a publish after the merge: a `workflow_dispatch`, a tag push, a tap
publish. Check the gate before promising one.

- **An environment-gated workflow deploys only from the refs its policy admits.** For a job
  with `environment: <env>`, read `gh api repos/O/R/environments/<env> --jq
  .deployment_branch_policy` first (`null` = any ref, `protected_branches: true` =
  protected-branch mode); when `custom_branch_policies` is true, list the patterns
  with `gh api repos/O/R/environments/<env>/deployment-branch-policies`.
  `brew.yml` and `release.yml` use `release`, which admits only `v*` tags: a dispatch from
  `main` is rejected before any step runs (run 37106948839, #2180).
- **A dispatch runs the workflow as it exists on the selected ref.** `--ref vX.Y.Z` runs
  that tag's copy, so a workflow fix merged after the tag does not apply. Publishing with
  the newer logic means a local run from `main` (for the tap: `brew-tap-guard.py` exit 0,
  then `task brew-rc:formula` + `brew-rc:publish`) or waiting for the next tag.
- **Run each outward action in its own Bash call.** A classifier denial drops the whole
  call, including the reads and trail writes chained with it. Hand the user the exact
  `!` command when it is denied.

## Branch-writer visibility (`VISIBILITY=`)

`takeover.sh`, `watch-pr.sh`, `land-prep.sh` and `merge.sh` share `branch_writers_read`
(`lib/ci-fix.sh`), which decides whether a `ci_fix` (exact branch) or `mr_rework` (this MR
only) is active.

- **Complete read:** `uzi admin run-writers` needs a `uza_` admin_ro token plus the server
  flag `UZI_ADMIN_RUN_DEBUG`. A valid, complete result prints `VISIBILITY=all_owners`:
  every owner's writers, with older runs included.
- **Fallback:** HTTP 401/403/404 (CLI exit 3/4) or a CLI without the verb falls back to
  `uzi run list`, the lander's own latest runs, and prints `VISIBILITY=owner_only` plus
  `note: owner-only visibility; foreign or older writers are not excluded`. Owner-only
  absence is never factory-wide.
- **Refusal:** any other failure (5xx, transport, malformed, incomplete or mismatched
  result, unparseable run list) refuses and never downgrades to owner-only: merge exit 4,
  land-prep exit 4, takeover/watch-pr unknown.
- **Unchanged:** a repo not connected under the lander's own account still skips the check.
  `CI_FIX_RECENT` stays owner-scoped and keeps printing until its 24-hour window expires.
  `--no-rework-check` keeps its meaning.
- **Held PRs:** while a PR you hold waits (for a CI slot, or with a reviewed local head not
  pushed), keep `S/watch-pr.sh OWNER/REPO PR --writers-only 300 288` in the background. A red
  head can start a `ci_fix` at any time, and the readiness watch stops on red before it sees
  one. It ignores CI and review: exit 10 is an active `ci_fix`, 4 an active `mr_rework`, 14 a
  head that moved from the first head read (someone pushed; re-snapshot), 9 an unreadable
  lookup. A `ci_fix` you cancel can leave a custody hold; handle it with `uzi-watcher`'s
  recovery procedure, never by discarding on sight.
- **Audit:** each read writes one server audit line, so `watch-pr.sh` polling writes one per poll.
- **Race:** a writer may start after the read. `merge.sh` repeats the read right before
  `gh pr merge`, and `--match-head-commit` refuses the merge if anything was pushed since.
  A merged or closed MR's active `mr_rework` is cancelled by the server's MR watcher on its
  next poll, not instantly, and a late `ci_fix` push targets only the PR branch (deleted by
  default after merge), never `main`. Late work can be stranded, but it cannot change what
  was merged. Each successful (200) read writes one audit line; refused reads do not.
