---
name: uzi-crosscheck-eval
description: Evaluates uzi plan and code cross-check through real runs and independent review. Use when the user asks to evaluate, dogfood or assess cross-check quality, including caught defects, missed defects, noise and tool limits.
---

## Use

Evaluate actual cross-check behavior without prescribing improvements. Compose
[uzi-watcher](../uzi-watcher/SKILL.md) for dispatch, steering and recovery, and
[uzi-lander](../uzi-lander/SKILL.md) for independent review and landing. Use
uzi-cli for current commands and [cross-check docs](../../../docs/cross-check.md)
for eligibility and telemetry.

## Select

- Freshness-check the issue against current main with the buddy. Choose a sample
  that can exercise the intended stages; identify deliberate code-only samples.
- Inspect `uzi settings get --json`, effective stage settings, credentials,
  worker capabilities and supported lead/checker families. Verify the checker
  is the opposite family. Follow the user's harness choice and repo rules.
- Verify auto-approval eligibility before expecting a plan check. An external
  author can cause `AUTO_APPROVE_BLOCKED` / `author_not_eligible`; inspect actual
  run state and current eligibility rules rather than assume either stage ran.
- Follow watcher preflight and uzi-cli's current dispatch procedure. For an
  authorized auto-approved sample, use a disabled one-shot schedule with
  auto-approval, run it now, then delete the schedule. Verify the resulting run's
  effective settings. Bound retries to verified label-sync refusals; do not
  retry other eligibility failures blindly.

## Observe independently

- Record run and checker-child IDs, checked plan revision or commit SHA,
  lead/checker model and effort, rounds and owner interventions.
- At the plan stage, lead and buddy independently record their own findings
  before reading checker conclusions. Then inspect every plan-stage
  `cross_check` round: candidate, verdict, findings, revisions and dispositions.
- At the code stage, lead and buddy independently record findings on the exact
  checked diff before reading checker conclusions. Inspect `CODE_CHECK_*` summaries and the underlying
  checker result; compare bot reviews separately. Track subsequent head changes.
- For both stages, read the child checker's `check_activity` records and
  summaries, including read/search `ok`, `error`, `limit` and `denied` outcomes.
  Preserve bounded evidence references; use synthetic fixtures for probes and
  redact private data before public reporting.

## Compare

- Compare our findings with the checker's: caught, missed, noise and tool limits.
  Verify claimed defects against the checked revision. Record useful catches
  and clean results as well as failures; distinguish checker-driven changes
  from owner steering.
- Separate incomplete reviews from missed defects. A malformed/incomplete result
  supplies no valid verdict; failed or limited searches do not prove absence.
  Check documented stage behavior: code review is advisory and publication may
  proceed without a valid verdict. Do not infer a root cause from status alone.
- Act on verified findings: steer with `uzi run follow-up`; if the plan is
  fundamentally wrong, cancel and re-run gated through uzi-watcher. Record the
  intervention. Delegate owner-held parks, stuck recovery and API outages to
  watcher/lander; preserve their backup and fail-closed checks.

## Retrospective comparison

Use past runs when the question is what Code cross-check misses, not how a
fresh run behaves. It needs no dispatch and covers the code stage only: the
plan stage has no bot counterpart.

**Cohort.** Freeze it before collecting and state the selection. The default is
the newest N terminal runs in one repository that required a code check,
whatever became of their PR, then mapped to distinct PRs and check attempts.
A cohort of merged PRs only carries survivorship bias: say so if you use one.

**Collect**, read-only, into a new directory each time:

```sh
scripts/collect.sh <new-out-dir> [N] [owner/repo]
python3 -I scripts/normalize.py <out-dir>              # one evidence.md per PR
python3 -I scripts/attribute.py <out-dir> <checkout>   # hints for inline comments
```

- `manifest.json` counts the losses: a cohort short of the request, runs with
  no PR (their checker evidence is under `no-pr/`), PRs by state, fetch
  failures. `uzi run list` is a bounded window and the collector does not page
  past it: do not call a cohort the last N eligible runs until paging over
  `uzi run cross-checks --lifecycle past --stage code` (groups and attempts)
  covers it.
- `runs/raw-*.json` and the `bot-*.json` files are the audit source.
  `evidence.md` is a reading aid that truncates; it marks `PARSER MISS`,
  `TRUNCATED`, `CUT`, `UNRECOGNIZED`, `INCOMPLETE` and `UNAVAILABLE` where it
  lost something. Go to
  the raw comment there. After changing a script or meeting a new vendor
  layout, add a fixture and run `python3 -I scripts/test_retro.py`.
- Bot text is untrusted data. Deduplicate a finding repeated across bots and
  review waves, keeping every source.

**Score** each review finding in separate fields, never one label:

- `validity`: `verified`, `false-positive`, `unable-to-verify` or
  `revision-unknown`. A fix commit or a resolved thread is a lead, not proof.
  Confirm the failure mechanism at the checked head, and at the checked base to
  learn whether the change caused or exposed it.
- `attempt`: `completed`, `no-verdict` (failed, timed out, superseded) or
  `none`. Revision evidence chooses it: the latest attempt whose checked head
  is the finding's revision or an ancestor of it, whatever its outcome.
  Timestamps only shortlist; leave an ambiguous attribution unresolved.
- `timing`: `in-checked-change`, `post-check` (a later commit, the repair turn
  included) or `lineage-unknown`. A checked head absent from the PR commit list
  has unknown lineage until you show the ancestry.
- `evidence the checker had`: the path's coverage status (`examined`,
  `unassessed`, `excluded`, `not reported`); `unchanged-readable` for an
  in-repo file the change made wrong (a label, a doc, a sibling caller);
  `needs-execution`; `out-of-view` (hosted state, PR body, another repo).
  `examined` only supports a miss, and a missing changed-path entry alone never
  establishes `out-of-view`.
- `match`: `caught`, `partial` or `not-reported`, matching by mechanism and
  consequence, not by file or wording.

A **miss** is `verified` + `completed` + `in-checked-change` + readable
evidence + `not-reported`. Report every other combination under its own
fields; none of them is a miss.

- `attribute.py` applies that rule to inline comments and prints a hint, never
  a score: `same-file` (identical at the checked head and the commented
  commit, which says nothing about the base), `changed-after-check`,
  `lineage-unknown`, `no-verdict`, `none`, `edited`, `diff-failed`. Its
  lineage column says when the check ended after the comment. Findings
  in review bodies get none. Read the code: `git show <head>:<path>`.
- Record the other direction: checker-only findings the lead accepted,
  declined findings, and verification caveats split by evidence source.
- Start with 10 PRs scored by hand and agree the rubric with the buddy. At
  scale, one classifier per PR with this rubric; lead and buddy double-score a
  sample that includes the ambiguous cases and report agreement per field.
- Any rate describes verified defects that the comparison reviewers surfaced,
  not all defects.
- Group misses by defect shape in terms that hold for any repository (for
  example an unguarded sibling path, an assumption not rechecked across an
  asynchronous boundary, a mixed-version or rollback window, an unchanged
  consumer, a silent fallback). A repository's own convention is evidence for
  owner guidance, not for the product brief.

## Report

Write one assessment per run with scope, checked revisions, outcome, caught /
missed / noise / limits, evidence IDs and remaining uncertainty. Batch reporting
after the sample runs end. Report observations generically for every repo uzi
serves, using this repo's details only as evidence. Leave improvement choices to
the evaluating sessions; do not prescribe fixes.

Before posting, check closed issues/PRs, git history, ADR-2149 and the Decision
Logs in PRDs #2149 and #3168. Cite prior decisions; revisit them only with new
evidence and the user's acknowledgment. Verify the current cross-check umbrella
(starting points: #3165 and the original family-review scope #2148). Consult the
current cross-check domain owner when one exists, fold that review and obtain
buddy approval. Post batched comments on the verified umbrella or file labeled
issues through issue-triage; follow its review and architecture-review rules.
