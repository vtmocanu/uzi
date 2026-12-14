---
title: Run an eval
order: 49
audience: user
---

# Evals

Compare two configurations on one open issue. Trials run without forge writes. An eval pins the issue and base commit, records the settings shown in its draft, and admits trials into ordinary worker slots: one trial at a time by default, or both candidates of a round together when you opt into [paired admission](#paired-admission). Each candidate can run one to three times. Workers must advertise `eval_trial_v1`, and `eval_trial_reclaim_v1` as well to claim an organization-funded trial (see [Use an organization-funded provider](#use-an-organization-funded-provider)).

```sh
uzi eval create --repo <repo-id> --issue 42 \
  --candidate a=claude:<model> --candidate b=codex:<model> --trials 2 \
  --lead-reviewer claude:<reviewer-model>
uzi eval confirm <eval-id> --revision 1 --confirm-grading --confirm-pairwise-grading
uzi eval report <eval-id>
uzi eval patch <eval-id> <trial-id> > trial.patch
```

Use `--effort a=high` or `--provider-id b=<provider-id>` for a candidate-specific override. `--base <sha>` pins an explicit reachable commit. Save `--idempotency-key <key>` to retry draft creation if the response is lost. Trials wait until you confirm the draft. If the draft shows `has_repo_env: true`, the repository has environment variables that eval trials will omit. Review the settings, estimated spend and capacity notice before confirming the draft revision.

On a vendor credential, a candidate model of `inherit` uses your saved default model for that harness. If you have no saved default for that harness, specify an explicit model for the candidate.

`--spend-threshold <usd>` prevents admission of new trials, reviews and trial holdouts once finalized metered trial and reviewer costs reach the threshold. Subscription and unreported usage have unknown amounts. Already admitted trials and reviews can finish and can take the total above the threshold. A holdout with a committed launch reservation can finish. Other holdouts settle ungradable when the threshold is reached. Holdouts use no model credential and add no model spend. An estimate is available only when recent comparable runs have metered costs.

Use `uzi eval list` to find evals and `uzi eval get <eval-id>` to see the draft and current trials. Both show the eval's repository and issue (the CLI still works against an older server that omits them). `list --cursor <cursor>` continues a page. `get`, `list` and `report` support `--json`. `uzi eval cancel <eval-id>` stops admission, cancels active trial and grading work, and revokes holdout custody for teardown. Eval trial and holdout runs belong to their eval: inputs sent to them through `POST /api/runs/{id}/inputs` (cancel, follow-up, plan decisions, pause, extend and the other input kinds) or through the chat steer route, or the chat cancel route (except for an orphaned trial, below), are refused with HTTP 409 and reason `eval_input_not_allowed`. To stop one, use `uzi eval cancel <eval-id>`; a holdout run finishes once its teardown is confirmed. One exception: deleting an eval removes its trial links but can leave a nonterminal trial run behind. You can end that orphaned run with `uzi run cancel <run-id>` (`POST /api/runs/{id}/inputs` with kind `cancel`, or the chat cancel route, which submits the same input), which succeeds only once the run's eval trial link no longer exists. A trial of an existing eval is still refused with "this run is controlled through its eval; to stop it, cancel the eval", every other input on any eval trial is still refused, and so is resume-now. `uzi eval delete <eval-id>` removes a draft or a finished eval and its artifacts.

The report distinguishes trials that never started, worker loss, and other failures. For older evals with neither a reviewer nor a holdout, a completed trial with a nonempty patch counts as a pass. Infrastructure failures are reported separately. Queue time ends at first start. Active time excludes budget pauses and includes usage-limit waits. A base refused by preflight fails with `unsupported_base` before any model call. Worktree expansion that exceeds a capture allowance fails with `artifact_capture` after model work. See [Repository size limits](#repository-size-limits).

Use `uzi eval patch --json` to receive the patch in the `patch_base64` field. For finished evals, patch bytes are retained for up to 30 days and subject to a 200 MiB patch-and-pack cap per owner. Size and outcome summaries remain after artifact removal. Ordinary trials have no hard sandbox disk quota on a cold fetch or checkout.

## Repository size limits

The worker measures a trial's base commit against fixed limits before any model call, then sizes the capture of the trial's result from the base it admitted. This section covers a trial's base commit, its captured changes and its artifact. [Grading limits](#grading-limits) and [Holdout limits](#holdout-limits) cover the limits that grading and holdouts apply to the same repository.

### Base commit check

After preparing the trial clone and before any model call, the worker checks the base commit and refuses it with `failure_reason` `unsupported_base` when the base:

| Kind | The base |
|---|---|
| `gitlink` | contains a Git submodule |
| `unsupported_entry` | contains an entry the capture cannot stage: a path that is not UTF-8, a path with an empty, `.`, `..` or `.git` component (`.git` in any letter case), a `.gitattributes` that is a symlink, or an unsupported entry type; or has attribute output for its own paths (the `text`, `crlf`, `eol`, `ident`, `working-tree-encoding` and `filter` values) that is not UTF-8, reported as at least 1 |
| `leaf_count` | has more than 65,536 entries (files and symlinks) |
| `listing_bytes` | has a tree listing (`git ls-tree -r -t -z`, directory records included) over 4 MiB |
| `tree_bytes` | has more than 512 MiB of file content, counted per path (content stored at two paths counts twice) |
| `file_bytes` | has a single file over 128 MiB; this is conservative, so it also refuses files the capture could stream |
| `attribute_bytes` | has `.gitattributes` whose attribute output for the base's own paths exceeds the capture's attribute allowance (see [Capture allowances](#capture-allowances)) |

`failure_reason` stays `unsupported_base` for every kind. The trial run's log carries a worker status line naming the kind, the measured value and the limit. The value reads "at least" when the measurement stopped at the limit.

A base that tracks a path at or under `.uzi/scratch`, tracks `.uzi` as a file or symlink, or has ignore rules that un-ignore `.uzi/scratch/` is refused earlier, when the worker prepares the trial's clone. An entry Git itself refuses at checkout, such as a literal `.` path component, also fails during clone preparation. These trials end with `failure_reason` `eval_trial_failed`, without the preflight status line.

At ordinary path lengths the listing limit is reached before the file count: each file takes its path plus 54 bytes, and each directory adds a record of the same shape. At about 100 bytes per file, directory records included, 4 MiB holds roughly 40,000 files.

The check covers the base tree itself: its entries, files, listing, file content, largest file and the base's own attribute output. It does not cover what the candidate changes.

### Capture allowances

The capture takes its allowances from the base the check admitted. Exceeding one ends the trial with `artifact_capture`. These allowances are relative to the base:

- Up to 8,192 paths that are not in the base.
- A listing up to the base's listing plus 2 MiB, with directory records counted when listing trees. This includes the final staged tree.
- Worktree reads up to the base's file content plus 64 MiB.
- Attribute output, stdout and stderr each, up to 6 × (the base's listing plus 2 MiB).

These limits are fixed and do not grow with the base:

- 64 MiB of changed content.
- 2 MiB of diff metadata.
- 2 MiB each for the untracked-file listing, `.git/info/attributes` and filter configuration.
- 128 MiB per file that Git converts (eol, encoding).
- The credential scan, at 16,384 objects and 66 MiB.

### After model work

The check above runs before any model call, but capture can still fail afterward with `artifact_capture` in three cases:

- Checkout expansion from eol or encoding conversions.
- A converted file over the 128 MiB buffer.
- Candidate output over its allowances, including attributes the candidate adds and content it commits at several paths beyond the base's file content plus 64 MiB.

### Artifact limits

The patch and its pack are 2 MiB each. Over either, the trial records only the size (`diff_too_large`).

### Publication scan

The optional publication scan is eligible only when all of these hold:

- There are at most 16,384 changed file versions, counted on both sides of the diff between the base and the result: a modified file counts twice, an added or deleted file once.
- The scan text and the snapshot are within 8 MiB each.
- The patch has no binary hunk.

The worker skips an eligible scan if capture leaves 15 seconds or less before the trial deadline. A started scan also yields no proof if it exceeds 16,384 path components, times out, or is aborted. An artifact uploaded without proof remains available locally. Draft publication is refused for it with `publication_scan_unverified`. See [Review trials in GitHub drafts](#review-trials-in-github-drafts).

### Grading limits

Before a reviewer reads the proposed tree (see [Grading](#grading)), the worker rebuilds it from the pinned base and the patch and exports a bounded copy. It refuses the grade, and the grade closes `reviewer_unavailable`, when the base or the rebuilt tree has a submodule or an entry the export cannot write (an unsupported entry type, or a path that is not UTF-8 or has an empty, `.`, `..` or `.git` component, `.git` in any letter case), when the rebuilt tree has a symlink whose target is empty, absolute or not UTF-8, contains a NUL byte, has a `.git` component in any letter case, leads outside the tree when read as a plain path from the link's directory, or does not resolve to an existing path inside the tree (a dangling link or a link loop, for example), or when the base exceeds the file count, listing and content limits of a trial's [base commit check](#base-commit-check): 65,536 files and symlinks, a 4 MiB tree listing with directory records counted, or 512 MiB of file content counted per path. Grading does not apply that check's per-file, attribute or `.uzi/scratch` checks. It also refuses the grade when the rebuilt tree exceeds the allowances below. These are relative to the base:

- Up to 8,192 paths that are not in the base.
- A listing up to the base's listing plus 2 MiB, directory records included.
- File content up to the base's file content plus 128 MiB.

These limits are fixed and do not grow with the base:

- Up to 4,096 bytes per symlink target, subject to the filesystem's limit.
- A deadline of up to 120 seconds for each reconstruction and export. The binary-patch expansion check runs before this deadline is set. Symlink validation and cleanup can continue after it expires. The worker checks for expiry after symlink validation before returning the checkout for grading.

Before the rebuild, the patch also goes through a binary-patch expansion check with a 128 MiB limit. A patch that check refuses closes the grade `artifact_mismatch` instead of `reviewer_unavailable`.

A pairwise comparison applies the same limits to the tree of each proposal. The export writes up to the base's file content plus 128 MiB into the worker's data volume at a time: a pairwise comparison rebuilds its two trees one after the other and removes the first before it rebuilds the second.

### Holdout limits

The repository size limits above do not change the limits for staging a holdout's tree: the pinned base when you verify a holdout, or the trial's reconstructed tree when a trial is checked. Staging is bounded by:

- 20,000 entries, directories included.
- 256 MiB of staged content, overlay files included.
- 272 MiB of Git objects read: file content plus tree and commit objects.
- Staging must finish within the holdout's 120-second preparation time, which fetching the objects and the bundle also use.

Staging also refuses a tree with a symlink or a submodule. Fetching the objects before staging has its own limits, separate from the staging limits above: a 128 MiB pack, 192 MiB of fetch response, 256 MiB for any one object, 272 MiB inflated in total and 20,000 pack objects. A tree over a limit, or with either entry, cannot run holdouts even when trials and grading accept it. A trial's holdout is then `ungradable` (`setup_failed`), and verification returns `base_setup_failed`.

## Use the Evals tab

**Evals** under Work in the web app lists your evals, creates and confirms drafts, and shows progress and the finished report. The tab uses the same owner API as the CLI. Start a comparison and save shared weights from the list. [Compare from the web list](#compare-from-the-web-list)

- **In-progress badge.** The **Evals** item in the sidebar shows an "N in progress" badge counting your evals that are running or grading, not drafts or finished evals. It refreshes when you navigate and is hidden at 0.
- **List and watch.** `/evals` shows repository, issue, status, revision, created time and any failure reason, 50 per page. `/evals/<id>` shows the frozen configuration (issue digest, base commit, candidates, reviewers, limits, estimated spend or "No estimate", publication, and "In-run cross-check: off for trials") and the trial rows with links to their runs. The page checks for updates every 5 seconds while the eval runs.
- **Cancel and delete.** Cancel a draft or an eval that is still running or grading. Delete a draft or a finished eval; deletion can be refused while holdout cleanup is pending.
- **Create.** `/evals/new` creates a draft: repository and issue, candidates A and B (harness, model, effort, provider, trials), a required lead reviewer and an optional cross reviewer, a spend threshold, a base commit, and publication (Repository default, Local only or Draft PR). The same page edits the repository's publication policy: draft PRs on or off, and up to 16 expected checks. Turning draft PRs off also stops draft PRs for evals already confirmed on that repository.
- **Review and confirm.** The draft page shows the server's admission summary, the publication disclosure and one consent per disclosed exposure (grading, the cross reviewer and pairwise grading, where they apply); the grading and pairwise statements use the CLI's wording. **Confirm revision N** is enabled only once the latest summary is shown and every consent is ticked for that revision. After a conflict (409) or a not-found answer, it waits for a fresh read of the draft before Confirm is enabled again.
- **Holdouts.** On the draft, upload the manifest to attach a holdout, then verify it. The page follows the verification attempt it shows, including a pending attempt started elsewhere (the CLI or another tab); Verify stays disabled until that attempt finishes. With holdouts disabled the controls show the reason. Owners cannot read the instance setting, so an attached draft shows as blocked once an operation (upload, verify or confirm) returns `holdouts_disabled`. A `holdouts_disabled` answer to a Confirm sent before a later successful upload or verify does not block the draft. An upload refused with `holdouts_disabled` while the holdout is still loading applies once the first read after loading shows the holdout attached. Server refusals remain authoritative. An unattached draft confirms normally.
- **Admin.** **Admin → Holdout images** (after Workers) lists, approves and removes approved holdout image digests (`sha256:` plus 64 lowercase hex digits). See [Hosted prerequisites](#hosted-prerequisites).

### Read the web report

Open a finished eval from **Work → Evals**. The detail page switches to the report when the eval completes, fails or is cancelled. Automatic refresh continues while publication, live-target CI checks or automatic publication cleanup are pending. The report also keeps refreshing while the server says a publication reservation is pending (`publication_reservation_pending`) or an expected live-target check is awaiting observation (`awaiting_observation`). The reservation hint stays set while any trial is unfinished, because the scheduler also waits for trial settlement. The reservation hint lasts until the scheduler reserves or settles the batch, which can take as long as a capacity retry keeps repeating; the CI hint ends at the latest at the CI deadline plus about 10 seconds. Neither is set for a local-only report, so those settle at once. A report with revoked authority (`authority_revoked`) never keeps refreshing for CI evidence. It refreshes only while a publication row is still `reserved`, `ref_pending`, `ref_created`, `draft_pending` or `cleanup_pending`, because the server is still reconciling or cleaning it. A retry reason of `repository_capacity` or `artifact_changed` also keeps the page refreshing. Polling stops when the evidence settles or the remaining work requires owner action. The report refreshes when you return to the tab. Use **Refresh report** to check manually. If a request fails temporarily, the page keeps the last report visible while it retries.

- **Grades and counts.** Read the lead grade and, when configured, the cross grade for each trial, including verdicts and reviewer disagreement. Open **Rubric and reviewer** for scores and evidence. Each candidate's summary uses the server's pass count and denominator and shows failed, pending, ungraded and excluded infrastructure trials separately. **All trials passed** appears when the report can assess every trial. [Grading](#grading)
- **Pairwise preferences.** Read each reviewer's comparisons between trials with the same ordinal. The report shows preferences, ties, conflicting answers between the two orders and unavailable or one-sided pairs. Use the compared and requested counts to see how much pairwise evidence each reviewer returned. Pairwise results use model evidence. [Grading](#grading)
- **Holdouts.** Read the private holdout outcome and reason alongside the model verdict and the joined verdict. For an eval with a holdout, the candidate counts use the joined verdict. [Read trial holdout results](#read-trial-holdout-results)
- **Costs and timing.** Implementation and grading costs are shown separately. Read the cost label to distinguish recorded or API-equivalent amounts from unknown or unavailable costs. Compare queue, active and elapsed time separately. Active time includes usage-limit waits, and the report shows the wait count when available. Custom provider response time contributes to trial duration and depends on the endpoint's hardware.
- **Publication and CI.** Check each trial's publication stage and reason. Where available, **CI on live target** shows the expected check's status and the evidence coordinates, including the published head and the target base at publication and at evidence collection. Skipped checks are ungraded, and CI evidence is separate from the trial verdict. The report omits draft PR links. [CI on live target](#ci-on-live-target)
- **Cleanup.** If the report shows rename-cleanup coordinates, keep the forge connection and use those coordinates to clean up the exact ref in the original repository. Then choose **Verify cleanup**. Uzi reads the forge to confirm cleanup and clears the hold on success. [Verify draft cleanup](#verify-draft-cleanup)
- **Patch download.** Choose **Download patch** in the trial row to fetch the patch on demand. The patch is available for up to 30 days after the eval finishes, subject to the 200 MiB patch-and-pack cap per owner. If the bytes have expired or been removed, the download reports that the patch is no longer available and the recorded size remains visible.

### Compare from the web list

1. Open **Work → Evals** and check the rows in the **Select** column. Use **Load more** to select across pages. The list keeps your selection as you load more, up to 50 evals.
2. Choose **Compare selected evals** to compare the current selection by explicit ID. Expand **Selected eval IDs** to see what the request used. Under **Eligible evals and exclusions**, check which evals the server included and read its reasons for exclusions, such as a configuration mismatch or a superseded snapshot.
3. Choose **Discover evals by fingerprint** when the comparison returns a configuration fingerprint. This searches for matching configurations across your evals, including pages you haven't loaded. If discovery exceeds its time budget or matches more than 50 evals, choose **Return to explicit IDs** to rerun your last explicit comparison. Use **Compare selected evals** whenever you want to run a new comparison with the currently checked rows.
4. In **Model-review pass rates**, read each candidate's rate with its pass count, sample size and 95% Wilson interval. The individual report shows holdout and joined verdicts. Check the pending and ungraded counts, infrastructure failures, stopped trials and quality exclusions alongside the rates. In **Paired issue differences**, read the paired issue count, mean difference, 95% bootstrap interval and assessment for quality, metered cost and active time. An **Insufficient data** assessment can still show estimates. [Compare across evals](#compare-across-evals)
5. Read **Descriptive trade-offs** and **Descriptive composite** alongside the candidate estimates. **Unknown cost** includes subscription or unreported usage. Under **Owner-wide comparison weights**, enter quality, cost and active time values and choose **Save weights**. The weights apply to all of your comparisons, including in the CLI. Saving refreshes the active comparison, whether it uses explicit IDs or a fingerprint. Use **Refresh comparison** to fetch it again. In the composite, compare **Saved weights** or **Default weights** with **Effective weights**, and check **Dropped terms** for inputs omitted because a candidate lacked a value. [Compare trade-offs and save weights](#compare-trade-offs-and-save-weights)

## Grading

New eval drafts require `--lead-reviewer <harness:model>`. The admission summary names each reviewer endpoint that will receive trial diffs and the maximum numbers of single grades and pairwise comparisons. Review the summary with `uzi eval get <eval-id>` before confirming its revision. In a script, pass both `--confirm-grading` and `--confirm-pairwise-grading` for a new draft.

Use `--cross-reviewer <model>` to add a reviewer from the opposite harness. The cross reviewer is off by default, which you can also request with `--no-cross-reviewer`. Set the reviewer efforts with `--lead-reviewer-effort` and `--cross-reviewer-effort`. Use `--lead-reviewer-provider` or `--cross-reviewer-provider` to select an owner provider by name or ID. A reviewer on either engine can name an organization-funded provider you are granted. The reviewer configuration and any provider revision are frozen when the draft is created. See [Use an organization-funded provider](#use-an-organization-funded-provider).

Each reviewer receives the same frozen task, rubric and patch after the trial ends and can read a bounded copy of the proposed tree (see [Grading limits](#grading-limits)). The report shows each reviewer's result separately and flags disagreement when verdicts differ or a scored criterion differs by at least two points. A shared resolved model is flagged where its identity can be established. The report shows rubric scores and evidence, pass counts, and grading spend separately. Infrastructure failures and completed trials without a conclusive verdict are excluded from the pass denominator. A pending grade remains pending while the eval runs. For an eval with a holdout, the per-eval pass counts use the joined rule below.

A single-grade Claude reviewer on a vendor credential returns its grade through the Claude Agent SDK's structured output, and the SDK re-asks within the same session when the reply does not match the grade schema ([Claude checker isolation](./cross-check.md#claude-checker-isolation)). The worker takes the grade only from that structured output, never from the reply text, so a finish without one settles `unknown` (`malformed_result`). A Claude reviewer on a model provider requests no structured output and has no re-ask: its grade is its reply text, which must be the JSON object alone. Single-grade reviewers on both harnesses are told to reply with the JSON object only, no prose and no code fence, and a pairwise comparison keeps its own instruction. A grade that fails the grade checks, including one larger than a valid grade can be, settles `unknown` (`malformed_result`), and the worker sends no reviewer text from it. When the worker rejects a Claude single grade it logs one line, `eval grade result rejected`, with a reason class and a byte size and never reply text. On a vendor credential the size is that of the serialized structured output, or 0 when the grade was refused before it was serialized; on a model provider it is that of the reply text, or 0 when the result has no text. It skips that line if the line's own text would coincide with a credential. Codex grades log no such line.

After single grades settle, each reviewer compares trials with the same ordinal in both orders. Pairwise eligibility and preferences use model grading evidence alone. The reviewer sees the frozen task and both diffs as proposals X and Y, with no repository tools or earlier grades. The report preserves each order's answer and folds the two answers into a candidate preference, tie, inconsistent result, or unknown. It reports `one_sided` with a reason when a trial is missing, the implementation failed, or a required model grade is unavailable. The requested pair count uses the larger candidate trial count. A 3-vs-1 eval therefore reports three requested pairs, two of them missing a trial. Pairwise reviewer spend contributes to the threshold.

The authenticated API uses `POST /api/evals` to draft. Include a `lead_reviewer` object for new creates, for example `"lead_reviewer":{"harness":"claude","model":"sonnet"}`. Include `cross_reviewer` with a `model` to enable the optional reviewer. Each reviewer object accepts an optional `provider` UUID and `effort`. Use `POST /api/evals/{id}/confirm` with `{"revision":1,"confirm_grading":true}` to start a draft with grading. Include `"confirm_pairwise_grading":true` for a draft with a pairwise run limit. Include `"confirm_cross_grading":true` for a draft that includes the cross reviewer, after reviewing both destinations. Legacy drafts continue to accept revision-only confirmation. Use `GET /api/evals` with optional `cursor`, `GET /api/evals/{id}`, `GET /api/evals/{id}/report` and `GET /api/evals/{id}/trials/{trial}/patch` to read. Use `POST /api/evals/{id}/cancel` to cancel and `DELETE /api/evals/{id}` to delete. Cookie-authenticated writes require CSRF protection. The CLI uses its Bearer token.

## Paired admission

An eval admits one trial at a time by default (sequential admission). Opt in to paired admission to admit each round's A and B trials together:

```sh
uzi eval create --repo <repo-id> --issue 42 --paired \
  --candidate a=claude:<model> --candidate b=codex:<model> --trials 2 \
  --lead-reviewer claude:<reviewer-model>
```

The web draft form has a **Run A and B together** checkbox, and the API accepts `"paired":true` in the `POST /api/evals` body. The mode is chosen when you create the eval, is frozen with the draft and cannot be changed afterward; the default is sequential. `uzi eval get` and `uzi eval report` print an `Admission` row (`sequential` or `paired (A and B together)`), the web draft and report pages show the same, and `admission_summary.paired` carries it in the JSON. For a paired eval, the capacity notice in the admission summary ends with "A paired round can hold two run slots at once."

### How rounds are admitted

- **A round** is the not-started trials at the lowest pending ordinal, one per candidate. When one candidate has more trials than the other (2-vs-1), the later rounds hold a single trial.
- **A round opens** only when no trial of the eval is running and every earlier admitted trial's run is terminal with its usage finalized. A round that has started therefore finishes, and its usage settles, before the next one is admitted.
- **The trials of a round are admitted together** in one transaction, all or none. A refusal leaves the whole round not started.
- **Admission is not start.** Admitting a round makes both trials eligible for workers at the same time. Worker capacity decides when each one actually starts, so with one free slot the second trial waits for a worker.
- **Sequential mode is unchanged.** A sequential eval still admits one trial at a time.

Two trials of one round can hold two run slots and two checkouts of the pinned commit at once, so a paired eval can use twice the slots and disk of a sequential one while a round runs. No disk guard was added for this; see [ADR-4809](../adr/4809-evals-core.md). Both trials can share one worker's CPU and disk, which can skew their active times. Placement is unchanged.

`--spend-threshold` is checked against finalized spend before a round opens; on a graded or holdout eval it is also checked on each progression pass while a round runs. It never cancels an admitted trial, so a round that has started can take the total above the threshold. The threshold prevents the next round from opening.

Pairing changes only how trials are admitted. Grading and holdout admission are unchanged. The comparison fingerprint covers the candidate and reviewer configuration and not the admission mode, so paired and sequential evals of the same configuration, issue and base commit are compared together. See [Compare across evals](#compare-across-evals).

### Enable paired admission

An administrator turns on paired creation with `UZI_EVAL_PAIRED_ADMISSION_ENABLED`, which is off by default (see [Configuration](./configuration.md#evals-issue-5136)).

- **Enable it only after every API and maintenance process runs this release.** Every process that admits trials must be upgraded. An older process admits only one trial of a paired round at a time, and the round gate then waits for it, which defeats pairing for that round.
- **When it is off,** a paired create is refused with HTTP 409 and reason `paired_admission_disabled` ("paired admission is not enabled on this instance"). A create whose idempotency key already created an eval still replays that eval. Only creation is gated: an existing paired eval keeps admitting rounds together after the flag is turned off.
- **Helm:** set `api.config.UZI_EVAL_PAIRED_ADMISSION_ENABLED: "true"` in the freeform `api.config` map. **Compose:** set `UZI_EVAL_PAIRED_ADMISSION_ENABLED=true` in `.env`; both compose files pass it through.
- **An older API** rejects the `paired` field as unknown. `uzi eval create` sends it only with `--paired`, so a sequential create still works against an older server.

### Upgrade and migration

Migration `00615_eval_paired_candidate_idx.sql` builds the per-candidate index concurrently while the old index still enforces sequential admission. If the build is interrupted, retrying replaces the leftover index. Migration `00616_eval_paired_admission.sql` takes `ACCESS EXCLUSIVE` locks on `eval_trials` and `evals` with a 5-second lock timeout, verifies the new index is ready and valid, then adds the paired mode and replaces the old gate. If that index check fails, repair the concurrent index before retrying. If the mode migration cannot get the locks in time, or the statements deadlock, it rolls back and the API exits at boot. Kubernetes and the packaged compose stack (`deploy/compose/compose.yaml`, `restart: unless-stopped`) restart the API and retry on their own. The root development `docker-compose.yml` has no restart policy. Run `docker compose up -d api` after the blocker clears.

The migration adds a database gate on running trials. It keeps one running trial per candidate for every eval, and for a sequential eval still allows one running trial in total. Product code writes at `READ COMMITTED` and keeps the sequential behavior. Raw SQL at `REPEATABLE READ` or `SERIALIZABLE` can receive a serialization failure (`40001`) on a legal first transition to running while another transaction updates the same eval row, which the previous index did not do.

### Stop a paired eval and its peer

The Evals report keeps refreshing while a peer trial is still running after the eval stops.

A claim refusal (for example `configuration_invalidated`) fails a paired eval while the other trial of its round can still be running. Maintenance cancels that peer on a later pass, with no timing bound. `uzi eval cancel <eval-id>` cancels it immediately and revokes publication authority. If cancelling the peer fails, the revoke is normally still committed before the error is returned: 409 (`eval_state_conflict`) when the peer cannot be cancelled yet, or a server error otherwise. A request that ends early (for example it times out while waiting for a lock), or a failure before the peer step, can leave the revoke undone, so an error does not tell you whether it was kept. The revoke is idempotent: after any error, run the cancel again. The web Cancel button is offered only for a draft or a running or grading eval, so use the CLI or `POST /api/evals/{id}/cancel` for a stopped eval.

`uzi eval delete <eval-id>` of a paired eval with a running trial is refused with 409 and reason `eval_state_conflict` until that peer is cancelled. Deleting a sequential eval is unchanged.

### Roll back paired admission

Roll back in this order:

1. Turn `UZI_EVAL_PAIRED_ADMISSION_ENABLED` off.
2. Have each owner delete their unconfirmed paired drafts, or confirm them and then wait for the evals to finish or cancel them. Confirm can still admit a pair with the creation flag off. Find the drafts with `SELECT id, owner_user_id FROM evals WHERE paired AND status = 'draft'`.
3. Immediately before stopping all API replicas of this release, recheck that no paired eval has a running trial. Wait for any remaining trials to finish or cancel their evals. A running or restarting API of this release reapplies the migrations at boot.
4. Run goose down one version at a time through the paired mode migration (00616) and its index migration (00615). Stop at the older release's head version (the highest migration that release ships). Never go below it. After any step or crash, rediscover the version with `SELECT max(version_id) FROM goose_db_version WHERE is_applied`. The mode migration's Down takes the same locks as Up and refuses, naming the cause, if paired work still blocks rollback. If it refuses, restart this release's API with paired creation off, drain or cancel the remaining work, and repeat from step 2. The index migration's Down then removes the per-candidate index concurrently.
   - `refusing to roll back 00616: a paired eval has two running trials; cancel it or wait for its round to finish`
   - `refusing to roll back 00616: a stopped paired eval still has a running peer; wait for maintenance to cancel it or run uzi eval cancel`
   - `refusing to roll back 00616: a cancelled paired eval still has a running trial; settle the trial before retrying`. Maintenance and `uzi eval cancel` skip trial cleanup for an already-cancelled eval, so this state requires operator repair.
   - `refusing to roll back 00616: an unconfirmed paired draft would lose its mode; delete it or confirm it first`
5. Start the older binaries only at the older release's head version. Unfinished paired evals continue under sequential admission, and the paired flag is forgotten.

## Trial time limit

Each trial run has a wall-clock limit, 2 hours (7,200 seconds) by default. Set a different limit for one eval when you create it:

```sh
uzi eval create --repo <repo-id> --issue 42 --trial-wall 5h \
  --candidate a=claude:<model> --candidate b=codex:<model> --trials 2 \
  --lead-reviewer claude:<reviewer-model>
```

`--trial-wall` takes a duration in whole seconds, such as `5h` or `90m`. When you pass it the CLI always sends it, including `2h`. The API accepts `"trial_wall_seconds":18000` (whole seconds) in the `POST /api/evals` body. The web Create eval form has an optional **Trial time limit (minutes)** field with a default of 120; left at 120 or empty it is not sent.

- **Default.** An omitted limit is 7,200 seconds, even when the instance's `RUN_TIMEOUT` is lower.
- **Bounds.** An explicit limit is at least 1,800 seconds (30 minutes) and at most the lower of [`RUN_TIMEOUT`](./configuration.md) and 24 days (2,073,600 seconds). The 24-day cap is the worker's safe timer limit: it arms a timer for the deadline, which cannot exceed about 24.8 days, less a margin for clock skew between the database and the worker.
- **Refusals.** A value out of range returns HTTP 400 with reason `invalid_eval_request` and the message `trial_wall_seconds must be from 1800 to <max> seconds`. When `RUN_TIMEOUT` is below 30 minutes every explicit override is refused (`this instance's run timeout is below 30 minutes, so trial_wall_seconds overrides are refused`); an omitted limit still creates at 7,200 seconds.
- **Frozen at create.** The limit is stored on the eval, in the frozen trial settings and in `admission_summary.trial_wall_seconds`. Each trial run's wall budget and its deadline (claim time plus the limit, stamped at the trial's first claim) use it. A draft keeps its limit even if `RUN_TIMEOUT` is lowered before you confirm it, and it cannot be changed afterward.
- **Idempotent replay.** The bounds are checked only for new creates, after the idempotency lookup, so a replay with the same key returns the original frozen limit even after an operator lowered `RUN_TIMEOUT`. The same key with a different limit is an idempotency conflict, and an explicit 7200 counts as different from an omitted field.
- **Where it shows.** `uzi eval get` and `uzi eval report` print a `Trial time limit` row, and the web draft review shows "Trial time limit". The eval page shows "Trial wall time".
- **Cost.** A longer limit can raise spend, because a stalled or looping trial keeps spending until the limit stops it, and it holds a run slot longer. Usage-limit waits count against the limit ([ADR-4809](../adr/4809-evals-core.md)). Trials run one at a time by default.
- **Unchanged.** Grading, holdout and pairwise timeouts are not affected.
- **Older servers.** An API from before this feature rejects `trial_wall_seconds` as an unknown field (HTTP 400), as it does `paired`.

## Use an organization-funded provider

An admin can fund a Claude or Codex provider with one organization key and grant it to named users or to all users. With a grant, you can use the provider for a candidate or reviewer on that engine. See [Organization key](./providers.md#organization-key).

```sh
uzi eval create --repo <repo-id> --issue 42 \
  --candidate a=codex:<model> --candidate b=claude:<model> \
  --provider-id a=<codex-provider-id> \
  --lead-reviewer codex:<reviewer-model> --lead-reviewer-provider <codex-provider-name-or-id>
```

- **Candidates.** A candidate uses the key when the provider is your selected source for that engine or when you name it with `--provider-id <label>=<provider-id>` (`provider_id` on an API candidate).
- **Reviewers.** A lead or cross reviewer uses the key when you name a provider for its own engine with `--lead-reviewer-provider` or `--cross-reviewer-provider`, by name or ID (`provider` UUID on an API reviewer object). Reviewers require an explicit provider to use an organization key. The lead and cross reviewer can be on different engines, with their own frozen bindings.
- **Frozen at the draft.** The draft freezes the organization key binding and provider revision of each candidate and reviewer. The key itself is never shown to you and is not stored per user. An admin edit of the definition later does not refuse the eval: its trials and grades keep the frozen revision.
- **At create.** If you were never granted, or your access was revoked, the answer is the same 404 as for an unknown ID, whatever else is true of the definition, and also when the provider is your selected source. If you are granted but the provider cannot be used (retired, no key, key disabled, or its URL no longer allowed), creation is refused with 422 and reason `no_credential_for_harness`.
- **At confirm.** Confirming re-checks your grant, the key (the same key and generation, still enabled), that the definition is not retired and the frozen revision. A change in any of these since the draft is refused with 409 and reason `eval_admission_changed`, and nothing starts. A URL removed from the allowlist since the draft, or a provider profile that has become invalid, is refused with 422 and reason `no_credential_for_harness` instead of 409, and nothing starts. A trial admission refused for one of these reasons after the eval started fails the whole eval with reason `configuration_invalidated`, so its remaining trials never start.
- **Trials.** Revocation, key rotation, disabling the key and removal of the URL from the allowlist take effect at a trial's next claim, as on other run lanes: the trial fails with a reason that begins with `provider_not_granted`, `provider_binding_stale` or `provider_destination_not_allowed` (a detail can follow after a colon, as in `provider_binding_stale: <detail>`). A claim already delivered keeps its key until the trial ends. A retired definition fails a granted owner's not-yet-claimed trial as `configuration_invalidated`; an owner who lost the grant is never told it was retired. A claim refused for one of these causes does not park the trial. It fails the whole eval with reason `configuration_invalidated`, so the eval's remaining trials never start.
- **Contention and reclaim.** Delivering the organization key for a trial takes the provider definition lock `FOR SHARE NOWAIT`. If an admin edit, revoke or key write holds that lock through all three attempts, the API returns the claim to the queue with nothing delivered. The next claim takes the next claim generation and keeps the trial's original wall deadline; it delivers the key at most once, and only if the trial is still inside its wall and the access checks still pass. Otherwise it settles as any trial claim does (`wall_exceeded`, a configuration invalidation that fails the eval, or a refusal that fails only the trial), or, if the definition is still held, it is released again; this can repeat until the wall. If the release transaction itself fails, the trial may stay claimed until one of the settlements below. Requests from the abandoned generation are refused as stale. A queued release stays eligible until its original wall expires, even if its former worker goes stale or re-registers. If it is still queued at the wall, it fails as `wall_exceeded`. A trial still claimed because the retry release did not commit follows normal settlement. At the wall it fails as `wall_exceeded`. A stale heartbeat or worker re-registration before the wall settles it as an infrastructure failure with reason `worker_lost`. The eval owner can still cancel.
- **Worker capability.** Organization-funded trials require `eval_trial_v1` and `eval_trial_reclaim_v1`. For an organization-funded Codex trial or grade, the same worker must also advertise both `codex_provider_operator_v1` and `codex_provider_operator_eval_v1`, in addition to the standard trial or grade requirements. Work waits queued when no eligible worker has the required capabilities. A trial's wall starts at its first claim.
- **Codex organization key shape.** A numeric-only key or one containing a JSON structural character is refused at claim before key delivery. The trial fails as `configuration_invalidated` or the grade settles as `reviewer_unavailable`. Admins can still save and Test such keys. See [The key](./providers.md#the-key).
- **Codex trial output.** A worker screens output from an organization-funded Codex eval before sending it. Marked trials keep buffered run messages and pending terminal reports in memory, with no disk spill or later replay. If screening refuses a payload or the worker cannot deliver output, the API keeps the prefix it already committed, even if the worker did not get the acknowledgment. Unsent output can be lost. The API reconciles an artifact upload whose outcome is unknown to the worker. If the API still holds the claim without a terminal result, it settles the trial at its wall as `wall_exceeded`, or as an infrastructure failure with reason `worker_lost` if the worker goes stale or re-registers before the wall. Existing per-user eval behavior is unchanged.
- **Grades.** A reviewer whose grant was revoked, whose key changed or whose URL was removed from the allowlist before the grader input is delivered is refused before any model call. The checks run up to and including the grader-input read; once the input has been delivered, the worker holds the key and the input, and that grade can finish. The grade is skipped as `reviewer_unavailable` at admission, the grade run fails `reviewer_unavailable` at claim, or no input is returned and the grade closes `reviewer_unavailable` at grader input. Retiring the definition before a grade is admitted also skips that grade as `reviewer_unavailable`; retiring it after the grade was admitted does not stop that grade. Grades are admitted in the same pass as trials, after the trial step: a pass whose trial admission is refused (for example a candidate on the same definition) fails the eval before it reaches any grade, so grades not yet admitted are then neither admitted nor skipped. A grade reached in an earlier pass, while another trial ran or after another candidate's trial was admitted, is skipped as above. An admin write that holds the definition past a short retry budget also settles an in-flight grade `reviewer_unavailable`. This fails closed, so an admin edit in progress can cost a grade.
- **No fallback.** A candidate or reviewer frozen on an organization key does not fall back to a vendor token or a personal key. When the key cannot be used, the trial fails or the grade is skipped as above.
- **What you can see.** The consent summary in your draft (each reviewer's endpoint and provider IDs) stays visible to you, the eval's owner, after a revoke. It holds no key material, and a user who was never granted cannot obtain it. Holdouts never carry a credential. Reports, views and comparisons carry no key or custody ID.

Before rolling an image back past #5028 M3, use the [stopped-API check for Codex organization keys](./providers.md#before-rolling-back-an-image-codex-organization-keys). For a rollback past Claude organization-funded eval support, see [Before rolling back an image (organization-funded evals)](./providers.md#before-rolling-back-an-image-organization-funded-evals).

## Verify a private holdout

An eval owner can attach private test files and verify that a declared regression fails on the draft's pinned base. Verification keeps the eval in draft. With the hosted feature enabled, a matching red receipt lets you confirm the current revision and check completed trials with the same holdout.

```sh
uzi eval holdout set <eval-id> ./holdout.json
uzi eval holdout verify <eval-id> --json
uzi eval get <eval-id>
uzi eval confirm <eval-id> --revision <current-revision> --confirm-grading --confirm-pairwise-grading
```

`set` attaches or replaces the manifest. `verify` follows the exact attempt and prints a red or green receipt. An ungradable attempt exits with an error.

Write the manifest as UTF-8 JSON with `version` set to `1`. Supply an exact approved `image_digest` of the form `sha256:<64 lowercase hex digits>`, a `files` array of `{"path":"…","content":"…"}` entries, separate `build_argv` and `test_argv` arrays, and an `assertion` equal to the exact JUnit `classname.name`. Put `{UZI_JUNIT_PATH}` once in a test argument where the tool expects its JUnit output path. For example, pass the placeholder alone or as `--report={UZI_JUNIT_PATH}`. The executable name must come first. Each attempt supplies a fresh path. Program names resolve through the image's fixed executable search path and arguments pass directly to the programs.

Choose a purpose-specific filename such as `tests/test_uzi_holdout_regression.py`. Use regular, relative file paths. Existing parent components must be directories. The manifest rejects traversal, overlapping paths, symlinks and build or dependency configuration overlays. The request and decoded content each have a 2 MiB budget, with up to 64 files, 256 KiB per file and 240 bytes per path. Each argv accepts up to 32 entries of up to 512 bytes.

The build must succeed. A unique matching JUnit failure and a nonzero test exit produce a red receipt. A passing case and zero exit produce an unexpectedly green receipt. A disagreement returns `inconsistent_result`. Missing offline prerequisites or unusable reports return `base_setup_failed`. Source acquisition always uses the pinned commit. On a server that restricts requests to advertised references, acquisition can use a bounded shallow window from the advertised HEAD and requires the original pin inside that window. Choose an approved image with the pinned base's tools and dependencies already available offline. Code in the test process can still tamper with the report supplied to it.

The owner can use `PUT /api/evals/{id}/holdout` to attach or replace a manifest, `POST /api/evals/{id}/holdout/verify` to request verification and `GET /api/evals/{id}/holdout?attempt=<attempt-id>` to follow the exact attempt returned by the POST. Reads expose metadata and bounded verification evidence. The red receipt binds the bundle version and digest, pinned base SHA, image digest and declared assertion without disclosing the private inputs. Replacing the bundle or its image advances the draft revision and invalidates the previous receipt. An attached version allows three explicitly requested verification attempts. Repeating a request while an attempt is pending follows that attempt without spending another retry.

Review the latest draft before confirming, and include cross-reviewer consent if applicable. Confirmation rechecks issue eligibility, the draft revision, and the latest verification receipt. It pins the bundle version and receipt in the same transaction that starts the eval. If the draft is refreshed or replaced, review the new revision. If its base changes, upload the bundle again and verify it against the new base. Verify every replacement bundle before confirming.

| Confirmation reason | What to check |
|---|---|
| `eval_revision_conflict` | Fetch the current draft and review its revision before confirming again. |
| `holdout_verification_required` | Verify red for the current bundle and pinned base under the current policy. A green, pending, ungradable or stale receipt cannot authorize a start. |
| `holdouts_disabled` | The administrator has disabled holdouts. Attached drafts remain blocked. |
| `holdout_image_not_allowed` | Choose an approved image and verify the replacement bundle. |
| `holdout_reupload_required` | Upload the manifest again and verify the new revision. |
| `holdout_teardown_pending` | Wait for the controller to confirm cleanup. A draft being deleted refuses upload, confirmation and verification. |
| `paired_admission_disabled` | Returned when creating an eval, not when confirming it. Clear **Run A and B together** (`--paired`) to admit trials one at a time, or ask an administrator to enable paired admission. See [Paired admission](#paired-admission). |

Disabling holdouts or removing the pinned image revokes affected custody and invalidates affected receipts. Restoring policy requires fresh verification for a draft. If `uzi eval delete <eval-id>` returns `holdout_teardown_pending`, retry deletion after the controller confirms teardown. An unresolved create or unproven stop keeps cleanup pending.

### Read trial holdout results

After a completed trial's artifact and usage settle, the hosted worker reconstructs a tree from the pinned base and frozen patch. It verifies the artifact identity, patch digest and reconstructed tree SHA before it can receive the private bundle. The worker stages a history-free copy and applies the overlay without following symlinks or changing candidate-touched paths or directory topology. Replacement of a base file requires matching its expected content. The launch uses the verified stage and the exact offline image from the receipt. The worker checks the prepared local image identity before launch. Each holdout has a dedicated, run-bound pod. The next attempt waits for confirmed teardown of the previous provision. Holdouts run after the trial has frozen and provide no inputs to implementation or model grading.

| Evidence | Holdout result |
|---|---|
| Successful build and a unique declared case that passes with a zero test exit | `pass` |
| Successful build and a unique declared case with a JUnit failure and nonzero test exit | `fail` |
| Compilation failure attributed to the candidate with the verified offline inputs | `fail` (`compile_failed`) |
| Overlay conflicts with a candidate change | `ungradable` (`overlay_conflict`) |
| Required dependency is absent from the pinned image | `ungradable` (`dependency_unavailable`) |
| Test exit and declared JUnit assertion disagree | `ungradable` (`inconsistent_result`) |
| The execution deadline expires after launch reservation, or the sandbox runs out of memory | `ungradable` (`timeout` or `oom`) |
| Deadline expires before launch reservation, the report is missing, invalid or unreadable, or setup or build evidence is inconclusive | `ungradable` (`setup_failed`) |
| Frozen artifact is unavailable | `ungradable` (`artifact_unavailable`) |
| Holdout policy is revoked before a result settles | `ungradable` (`policy_revoked`) |
| The spend threshold prevents a new holdout attempt | `ungradable` (`spend_threshold`) |

For typed Python build results, use `build_argv` such as `["uzi-holdout-python-build", "src/app.py"]` with an approved image that provides the Python adapter's interpreter and offline distribution inventory. The adapter checks supported entries in `requirements.txt` against that inventory and syntax-checks the named sources. An ordinary build command's nonzero exit alone yields `setup_failed`.

The launcher reads a bounded JUnit report of up to 64 KiB from the fresh per-attempt path. The result retains a verdict, a reason where applicable, elapsed time and bounded evidence coordinates. The private files, commands, paths, assertion text, raw XML and process output stay out of trial and reviewer inputs and owner reports.

Both `uzi eval report <eval-id>` and `uzi eval report <eval-id> --json` include bounded per-trial model and holdout results and the joined verdict. The JSON report comes from the owner-scoped `GET /api/evals/{id}/report`. The joined verdict uses the following rule for completed trials.

- The trial passes when the lead reviewer passes it, the cross reviewer passes it if configured, and the holdout passes.
- With conclusive model and holdout results, a failure in either yields a joined fail.
- Configured model reviews still outstanding on an active eval are shown as pending. The joined result remains ungraded when a nonempty patch is waiting for model evidence. A pending or ungradable holdout leaves the completed trial outside the pass denominator. Once the holdout has a pass or fail verdict, an empty patch counts as a failure. A nonempty patch with an unknown or missing model verdict remains ungraded. A historical draft with a holdout and no reviewer has an unknown model result.

Implementation failures keep their original trial outcomes, and infrastructure failures remain separate. Evals without a holdout use the existing pass rule. An eval with a pinned holdout waits for holdout and grading outcomes to settle before normal completion. Pairwise judgments and cross-eval comparisons use model evidence. Draft publication and live-target CI checks are independent of the holdout verdict.

Holdout files and commands are encrypted in the database. Active ciphertext is removed on eval deletion or by maintenance after seven days from the eval's terminal timestamp. Verification completion alone does not start that clock. Replacement retires the previous ciphertext. Bounded result summaries remain after ciphertext retirement, and patch retention follows the limits above. Backups may retain encrypted copies according to the operator's independent backup retention policy.

### Hosted prerequisites

The administrator setting `eval_holdouts_enabled` defaults off. Use `uzi admin holdout-image list [--json]` with an `admin_ro` token to view approved digests. Administrators manage exact digests through the browser-session endpoints `PUT /api/admin/holdout-images/{digest}` and `DELETE /api/admin/holdout-images/{digest}`. Both API writes require CSRF protection. The same list, approve and remove actions are on **Admin → Holdout images** in the web app. Drain custody before upgrading an enabled verification preview. Deploy the compatible V2 API and background consumers, controller, and digest-pinned worker and helpers with admission disabled. Trial holdouts require the `eval_holdout_v2` profile. Deploy the API and pinned worker from the same release so they agree on the private artifact response format. Configured model reviews require server-side grade admission through `UZI_EVAL_GRADING_ENABLED`. Keep admission disabled throughout the rollout, while any incompatible component remains, and until a trusted evidence producer is in place and the owner completes hosted acceptance in #4815.

The hosted profile requires a dedicated workload namespace, a separate trusted evidence namespace, TLS to the worker API, and a digest-pinned worker. Preload the digest-pinned worker and rootless DinD images on each eligible node. For each approved suite digest, publish an immutable directory at `/var/lib/uzi-holdout-images/sha256/<hex-digest>` on those nodes. The directory must contain `image/vfs` and `vfs/dir` from a stopped, trusted rootless daemon populated offline with the selected image. Prepare it with the same pinned DinD image and UID/GID mapping, using `--storage-driver=vfs` and `--feature=containerd-snapshotter=false`. Keep the source under operator control with real directories and no substitute mounts or symlinks at the seed or store roots. The approved suite image must supply the trusted launcher and declare no Docker volumes. The controller selects the directory by exact digest and mounts it recursively read-only into a one-shot setup container. The Kubernetes runtime must support recursively read-only mounts. Setup copies only the image store into the pod's private daemon volume, with a 2 GiB transfer cap and a 100,000-entry cap. The worker starts only after the local daemon lists the approved manifest digest. For a Helm deployment, set `workers.holdouts.workerImage` to the pinned worker reference and set `forgeCIDRs` for the worker's HTTPS access to the pinned source. Keep the instance switch off during setup.

The controller reads `evidence.json` from the `evidence-<pod-name>` ConfigMap in the dedicated evidence namespace and checks the Pod UID and node. Deploy a trusted producer for node, runtime and teardown evidence as part of #4815. Restrict writes in the evidence namespace to the trusted producer. Bundle release and launch reservation require a profile observation younger than 30 seconds. Publish observations frequently enough that they are at most 10 seconds old when the controller reads them. For hosted acceptance, target less than 20 seconds between controller visits and submissions for the same attempt. Measure evidence age at bundle release and launch under the intended load, including submission and database latency. Keep publishing fresh stop and volume-removal evidence until the controller acknowledges teardown.

**Owner acceptance in #4815 is pending and unverified.** On the real hosted profile, the owner must verify effective CPU, memory, process and scratch limits, network and mount isolation, and teardown of the pod, volumes and join material after completion, cancellation and worker loss. Verify that a stale pod cannot fetch the bundle or submit a result, that a pre-seeded conventional JUnit path is ignored, and that mismatched XML and exit status yield `inconsistent_result`. The same Pod UID can survive a daemon restart. Force a daemon exit in the same Pod and verify how the producer supersedes the prior observation and how the controller proves process stop and volume removal before releasing custody.

The staged tree is mounted read-only. The sandbox runs without network access, credentials or a Docker socket. The Kubernetes node, kernel, runtime, dedicated worker and daemon are trusted. The controller needs current evidence for the exact pod UID and digest, including the enforced outer cgroup envelope of at most one CPU, 2 GiB of memory and 128 processes. Shared overhead within that envelope counts toward the limits. A run has up to 180 seconds inside the sandbox, a 512 MiB scratch tmpfs and a 256 MiB staged tree (see [Holdout limits](#holdout-limits)).

To roll back after enabling, disable `eval_holdouts_enabled` first. Keep the compatible V2 API, background consumers, controller, profile pins, cleanup permissions, evidence access and NetworkPolicy in place. Drain every pinned eval and holdout provision before downgrading any of those binaries. Let pinned evals settle or cancel them, reconcile outstanding creates and verify pod stop, volume removal and join-material teardown. The database downgrade also requires clearing retained pinned eval records, trial attempts and outcomes. An attached draft remains blocked after disablement. The chart retains the workload and evidence namespaces, cleanup permissions and isolation policy through Helm removal and Argo CD pruning. Remove retained objects explicitly after confirming the drain.

## Compare across evals

```sh
uzi eval compare <eval-id> <eval-id>
uzi eval compare --fingerprint <fingerprint> --json
```

The API accepts `GET /api/evals/compare?ids=<id>,<id>` or `GET /api/evals/compare?fingerprint=<fingerprint>`. Use one selector. Supply 1–50 of your own eval IDs or reuse the 64-digit hexadecimal SHA-256 fingerprint returned by a comparison. The eval list has no fingerprint field. Comparison metrics use model grades and trial measurements. Holdout and joined verdicts are available in the individual eval report. Read `eval_ids` for the included evals and `excluded_evals` for each excluded ID and its reason. If fingerprint discovery exceeds its time budget or finds more than 50 matches, choose explicit IDs.

The fingerprint matches configurations even when their candidate labels are swapped. It includes each candidate's frozen harness, provider ID and revision, effective model and effort, and native authentication mode. It also includes the frozen lead and cross reviewer configurations, provider revisions, effective endpoints and rubric version. The response exposes hashes for matching. Evals with two identical candidate fingerprints are excluded because the two sides cannot be matched by configuration.

Repeated evals on the same repository and issue contribute one paired observation per metric. Trials from the same frozen issue digest and base commit are pooled. When several snapshots exist, the most recent snapshot with graded trials on both sides contributes to the comparison.

A **95% Wilson interval** shows the uncertainty in each candidate's model-review pass rate, even with very few trials. Read it alongside the denominator and ungraded count. Infrastructure failures are listed separately. The individual pass-rate intervals are descriptive. The pass-rate difference shows `insufficient data` when fewer than three issues have evaluable trials on both sides. At three or more paired issues it shows `not assessed`.

A **95% bootstrap interval** shows the uncertainty in a paired difference in lead-reviewer quality, metered cost, or active time. The mean difference subtracts the second candidate in the response from the first. A cost pair excludes issues where either candidate has subscription or unreported cost among its eligible trials. Infrastructure failures are excluded from the cost calculation. The comparison repeatedly resamples whole issues so each draw keeps the two candidates together. The random seed is fixed by the included eval IDs. A metric shows `insufficient data` when fewer than three issues pair or its interval includes zero. If the interval excludes zero, the metric has status `separated` and names the `better_candidate` for that metric. A single eval with two passes out of three versus three out of three shows both rates and `insufficient data` for the difference. The API can return `null` for unavailable rates, means, intervals and estimates.

## Compare trade-offs and save weights

The comparison lists candidates on the quality–cost trade-off set. Another candidate dominates only if it has at least as much quality and costs no more, with a strict improvement on one of those measures. Subscription and unreported costs appear separately as `unknown`. A missing quality estimate also prevents a dominance decision. The trade-off set and composite are descriptive estimates.

```sh
uzi eval weights set --quality 60 --cost 25 --active-time 15
uzi eval compare <eval-id> --json
```

The three weights are shared across your comparisons and default to 100 each. Use values from 0 through 100 in increments of 0.01 and give at least one term positive weight. The API accepts `PUT /api/evals/weights` with JSON such as `{"quality":60,"cost":25,"active_time":15}`. Saving requires a user-scoped CLI token or a browser session with CSRF protection. The save returns HTTP 204 with no body. Read the comparison again to see `composite.weight_source` (`default` or `saved`), `weights`, `effective_weights` (fractions applied to this comparison) and `dropped_terms`.

The composite maps quality from its 1–5 rubric to 0–1 as `(score - 1) / 4`. Cost and active time use `best / value`. A genuine best value of zero gives zero-valued candidates 1 and positive-valued candidates 0 on that term. If either candidate lacks a value, the comparison names the omitted term and redistributes its weight among available terms in proportion to their configured weights. The composite is unavailable when no positive weight remains.

## Review trials in GitHub drafts

A verified GitHub repository defaults to draft PR publication. Use `--publish local` to keep a specific eval local or `--publish draft-pr` to request drafts despite a repository opt-out. Unsupported connections stay local. Review the mode, repository audience, target, and maximum draft count before confirming. Draft publication triggers CI and installed apps and bots. If confirmation returns a refreshed draft, review and confirm the new revision.

```sh
uzi eval publication get --repo <repo-id>
uzi eval publication configure --repo <repo-id> --revision <policy-revision> --draft-pr-enabled=false
```

The API reserves slots for the eligible batch after all trials settle or are explicitly skipped. Each forge repository has six slots shared by pending publications and open drafts. If the batch does not fit, the report shows the deferral. Pending grading does not delay publication. The API report and `uzi eval report` omit draft URLs because the bounded report cannot confirm that a stored repository slug still belongs to the original repository. The report shows publication status, local or cleanup dispositions, and available live-target CI evidence separately from trial outcomes. While the scheduler will still try to reserve the batch, `GET /api/evals/{id}/report` sets `publication_reservation_pending` and `uzi eval report` prints a `Publication reservation | pending` row. The field is omitted when false. It is never set for local-only publication, and it clears once a batch is reserved, the reservation settles as ineligible (for example `no_publishable_trials` or `publication_scan_unverified`), or authority is revoked. Unfinished trials keep it set.

Publication requires a clean scan from the worker for the exact frozen artifact and a successful API verification. Older workers can still produce local artifacts. Incomplete scan coverage, unsupported patch content, or changes to protected CI configuration keep affected artifacts local. The API publishes the neutral commit and leaves the trial artifact available through its normal retention period.

While preparing the source branch, uzi can make one extra bounded attempt if a GitHub `502`, `503`, or `504` interrupts Git ref discovery or snapshot fetch and the deadline leaves time to send the ref create. A `Retry-After` header on one of those responses stops preparation retries for that publication.

Uzi creates the draft using the GitHub repository’s node ID and the target branch name. GitHub’s create APIs take a branch name and have no expected base SHA field. [GraphQL `CreatePullRequestInput`](https://docs.github.com/en/graphql/reference/pulls#createpullrequestinput) · [REST Create a pull request](https://docs.github.com/en/rest/pulls/pulls#create-a-pull-request)

Before sending the draft request, uzi checks that the source tip matches the published commit and the target tip still matches the commit checked during preparation. A target mismatch at that check stops the draft request. The branch can still move after the check, and GitHub can create the draft on the new tip and trigger CI, apps, and bots. If uzi observes that drift, it retains custody of the draft and source ref for cleanup and leaves live-target CI ungraded.

Drafts are available for seven days. For a settled eval, `uzi eval cancel <eval-id>` withdraws publication authority and requests custody-checked cleanup. Before closing a draft or deleting its branch, the API checks the recorded PR and ref. An unresolved write, moved ref, or unavailable credential can require manual cleanup. A new repository path or source-branch change can race the last forge check. The branch delete compares the expected commit, which cannot distinguish a branch deleted and recreated at that same commit.

The owner API reads policy at `GET /api/evals/publication/{repo-id}` and configures it with `PUT /api/evals/publication/{repo-id}` using the policy revision.

### Verify draft cleanup

Disable a repository before removing it. If removal returns a temporary `503 Service Unavailable` while publication work holds the owner lock, wait briefly and retry. If eval publications still need cleanup, repository removal returns a `409 Conflict` with the complete list of blocking publication IDs and exact source refs. For forge connection removal, the `409 Conflict` lists up to 50 owner-scoped publication ID and exact source ref pairs in the JSON `error` message, oldest first with publication ID breaking ties. The JSON response includes `total_blocking_count` for the full owner-scoped count and `truncated` to indicate whether the list omits any holds.

Keep the forge connection and run the following command for each listed publication as its owner.

```sh
uzi eval publication verify-cleanup <publication-id>
```

The authenticated API equivalent is `POST /api/evals/publication/verify-cleanup/{publication-id}`. Cookie-authenticated requests require CSRF protection. Verification uses the retained connection and remains available after the eval is deleted or the repository is disabled.

Each API process admits one cleanup verification at a time across owners. If verification returns a temporary `429 Too Many Requests`, wait briefly and retry the same verification request. Follow `Retry-After` if present. If verification reports that the publication changed during the request, retry verification.

If the eval report shows `draft_route_renamed`, uzi stopped before sending the draft request and kept custody of the leftover eval ref. Save the report’s `rename_cleanup` coordinates before deleting the eval. Through the retained connection, confirm the original repository using `forge_origin` and `repository_id`, then delete the exact `source_ref` in that repository under its current name. Use the reported `publication_id` with `verify-cleanup`. For this reason, verification requires the stored repository visibility, a complete empty draft listing, and confirmed ref absence in that repository.

Verification is read-only on GitHub. For a recorded PR, uzi checks that the exact PR is closed and unmerged and that the recorded ref is absent from the same repository. If the draft was created but its acknowledgement was lost, uzi can also verify cleanup when it finds exactly one matching closed, unmerged draft, confirms its identity independently, and verifies that the source ref is absent. For other cleanup reasons, verification uses the repository’s current visibility, so it can work after a visibility change. Successful verification clears the publication hold. After clearing the listed holds, retry the same delete request. If more holds remain, the connection removal response lists the next batch.

An unresolved PR or ref create requires affirmative evidence that the create has settled. A read that finds no PR or ref, even after waiting, is insufficient to settle an unresolved create. If verification cannot clear the hold, keep the connection and give the publication ID and exact ref to your forge administrator or support for investigation. The hold stays in place until cleanup is verified. Administrators follow the same verification requirement.


## CI on live target

Configure up to 16 exact GitHub app ID and check name pairs. Run `publication get` first to obtain the current policy revision.

```sh
uzi eval publication configure --repo <repo-id> --revision <policy-revision> \
  --draft-pr-enabled=true --check '12345:unit tests' --check '12345:lint'
```

Each configure request with check flags replaces the list. Leave out the flags to keep the list, or use `--check=` to clear it. The owner policy API accepts `expected_checks` as an array of objects with `app_id` and `name` fields. Confirmed evals keep the expected checks shown in their admission summary.

The report shows each check’s status and verified coordinates under **CI on live target**. A result must match the exact draft PR, app, name, published commit, and target base. Missing, skipped, ambiguous, and mismatched checks are ungraded. An observed target base change invalidates evidence, and a target move and return between polls can go undetected. Drafts are polled for up to 60 minutes from creation. While a check is ungraded and the poller still has or will create a poll schedule, its entry in the publications JSON carries `awaiting_observation` (omitted when false). The hint lasts at most until the 60-minute deadline plus a short cutoff of about 10 seconds. That cutoff only ends the hint, not commit visibility or expiry settlement. At the cutoff the field clears while the check can stay `ungraded`, and this hint no longer keeps the page polling (a pending check, an in-flight publication or automatic cleanup still can). **Refresh report** or returning to the tab later shows the newer state once the poller's result is committed; a refresh taken before that can still show the check as `ungraded`. The hint also clears on revocation, on target-base drift and when the poller settles. These observations describe CI on the live target and cannot establish a tested merge commit. Trial outcomes and grades are independent of draft publication and live-target CI.
