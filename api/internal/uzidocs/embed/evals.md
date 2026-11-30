---
title: Run an eval
order: 49
audience: user
---

# Evals

Compare two configurations on one open issue without writing to the forge. An eval pins the issue and base commit, records the settings shown in its draft, and runs one trial at a time in ordinary worker slots. Each candidate can run one to three times. Workers must advertise `eval_trial_v1`.

```sh
uzi eval create --repo <repo-id> --issue 42 \
  --candidate a=claude:<model> --candidate b=codex:<model> --trials 2 \
  --lead-reviewer claude:<reviewer-model>
uzi eval confirm <eval-id> --revision 1 --confirm-grading --confirm-pairwise-grading
uzi eval report <eval-id>
uzi eval patch <eval-id> <trial-id> > trial.patch
```

Use `--effort a=high` or `--provider-id b=<provider-id>` for a candidate-specific override. `--base <sha>` pins an explicit reachable commit. Save `--idempotency-key <key>` to retry draft creation if the response is lost. Trials wait until you confirm the draft. If the draft shows `has_repo_env: true`, the repository has environment variables that eval trials will omit. Review the settings, estimated spend and capacity notice before confirming the draft revision.

`--spend-threshold <usd>` prevents starting another trial or review once finalized metered trial and reviewer costs reach the threshold. Subscription and unreported usage have unknown amounts. Only metered costs count, and a trial already admitted can take the total above the threshold. An estimate is available only when recent comparable runs have metered costs.

Use `uzi eval list` to find evals and `uzi eval get <eval-id>` to see the draft and current trials. `list --cursor <cursor>` continues a page. `get`, `list` and `report` support `--json`. `uzi eval cancel <eval-id>` stops admission and cancels active trial and grading work. `uzi eval delete <eval-id>` removes a draft or a finished eval and its artifacts.

The report distinguishes trials that never started, worker loss, and other failures. For older evals created without a reviewer, a completed trial with a nonempty patch counts as a pass. Infrastructure failures are reported separately. Queue time ends at first start. Active time excludes budget pauses and includes usage-limit waits. A custom provider's response time contributes to trial duration. A base commit that contains a Git submodule cannot be captured, so its trials fail with `unsupported_base` before any model call.

Use `uzi eval patch --json` to receive the patch in the `patch_base64` field. For finished evals, patch bytes are retained for up to 30 days and subject to a 200 MiB patch-and-pack cap per owner. Size and outcome summaries remain after artifact removal. The pinned base and upload limits do not impose a hard sandbox disk quota on a cold fetch or checkout.

## Grading

New eval drafts require `--lead-reviewer <harness:model>`. The admission summary names each reviewer endpoint that will receive trial diffs and the maximum numbers of single grades and pairwise comparisons. Review the summary with `uzi eval get <eval-id>` before confirming its revision. In a script, pass both `--confirm-grading` and `--confirm-pairwise-grading` for a new draft.

Use `--cross-reviewer <model>` to add a reviewer from the opposite harness. The cross reviewer is off by default, which you can also request with `--no-cross-reviewer`. Set the reviewer efforts with `--lead-reviewer-effort` and `--cross-reviewer-effort`. Use `--lead-reviewer-provider` or `--cross-reviewer-provider` to select an owner provider by name or ID. The reviewer configuration and any provider revision are frozen when the draft is created.

Each reviewer receives the same frozen task, rubric and patch after the trial ends and can read a bounded copy of the proposed tree. The report shows each reviewer's result separately and flags disagreement when verdicts differ or a scored criterion differs by at least two points. A shared resolved model is flagged where its identity can be established. The report shows rubric scores and evidence, pass counts, and grading spend separately. Infrastructure failures and completed trials with unknown grades are excluded from the pass denominator. A pending grade remains pending while the eval runs.

After single grades settle, each reviewer compares trials with the same ordinal in both orders. The reviewer sees the frozen task and both diffs as proposals X and Y, with no repository tools or earlier grades. The report preserves each order's answer and folds the two answers into a candidate preference, tie, inconsistent result, or unknown. It reports `one_sided` with a reason when either trial is missing, failed, or ungraded. The requested pair count uses the larger candidate trial count. A 3-vs-1 eval therefore reports three requested pairs, two of them missing a trial. Pairwise reviewer spend contributes to the threshold.

The authenticated API uses `POST /api/evals` to draft. Include a `lead_reviewer` object for new creates, for example `"lead_reviewer":{"harness":"claude","model":"sonnet"}`. Include `cross_reviewer` with a `model` to enable the optional reviewer. Each reviewer object accepts an optional `provider` UUID and `effort`. Use `POST /api/evals/{id}/confirm` with `{"revision":1,"confirm_grading":true}` to start a draft with grading. Include `"confirm_pairwise_grading":true` for a draft with a pairwise run limit. Include `"confirm_cross_grading":true` for a draft that includes the cross reviewer, after reviewing both destinations. Legacy drafts continue to accept revision-only confirmation. Use `GET /api/evals` with optional `cursor`, `GET /api/evals/{id}`, `GET /api/evals/{id}/report` and `GET /api/evals/{id}/trials/{trial}/patch` to read. Use `POST /api/evals/{id}/cancel` to cancel and `DELETE /api/evals/{id}` to delete. Cookie-authenticated writes require CSRF protection. The CLI uses its Bearer token.

## Compare across evals

```sh
uzi eval compare <eval-id> <eval-id>
uzi eval compare --fingerprint <fingerprint> --json
```

The API accepts `GET /api/evals/compare?ids=<id>,<id>` or `GET /api/evals/compare?fingerprint=<fingerprint>`. Use one selector and compare up to 50 of your own evals. The response includes the fingerprint and the reason for each excluded eval. If fingerprint discovery exceeds its time budget or finds more than 50 matches, choose explicit IDs.

The fingerprint matches configurations even when their candidate labels are swapped. It includes each candidate's frozen harness, provider ID and revision, effective model and effort, and native authentication mode. It also includes the frozen lead and cross reviewer configurations, provider revisions, effective endpoints and rubric version. The response exposes hashes for matching. Evals with two identical candidate fingerprints are excluded because the two sides cannot be matched by configuration.

Repeated evals on the same repository and issue contribute one paired observation per metric. Trials from the same frozen issue digest and base commit are pooled. When several snapshots exist, the most recent snapshot with graded trials on both sides contributes to the comparison.

A **95% Wilson interval** shows the uncertainty in each candidate's model-review pass rate, even with very few trials. Read it alongside the denominator and ungraded count. Infrastructure failures are listed separately. The individual pass-rate intervals are descriptive. The pass-rate difference shows `insufficient data` when fewer than three issues have evaluable trials on both sides. With more paired issues it shows `not assessed` because the comparison does not run a pass-rate difference test.

A **95% bootstrap interval** shows the uncertainty in a paired difference in lead-reviewer quality, metered cost, or active time. A cost pair excludes issues where either candidate has subscription or unreported cost among its eligible trials. Infrastructure failures are excluded from the cost calculation. The comparison repeatedly resamples whole issues so each draw keeps the two candidates together. The random seed is fixed by the selected eval IDs. A metric shows `insufficient data` when fewer than three issues pair or its interval includes zero. A single eval with two passes out of three versus three out of three shows both rates and `insufficient data` for the difference.

## Compare trade-offs and save weights

The comparison lists candidates on the quality–cost trade-off set. Another candidate dominates only if it has at least as much quality and costs no more, with a strict improvement on one of those measures. Subscription and unreported costs appear separately as `unknown`. A missing quality estimate also prevents a dominance decision. The trade-off set and composite are descriptive estimates.

```sh
uzi eval weights set --quality 60 --cost 25 --active-time 15
uzi eval compare <eval-id> --json
```

The three weights are shared across your comparisons and default to equal. Use values from 0 through 100 in increments of 0.01 and give at least one term positive weight. The API accepts `PUT /api/evals/weights` with JSON such as `{"quality":60,"cost":25,"active_time":15}`. Saving requires a user-scoped CLI token or a browser session with CSRF protection. The comparison response includes the saved or default weights and the weights actually applied.

The composite maps quality from its 1–5 rubric to 0–1 as `(score - 1) / 4`. Cost and active time use `best / value`. A genuine best value of zero gives zero-valued candidates 1 and positive-valued candidates 0 on that term. If either candidate lacks a value, the comparison names the omitted term and redistributes its weight among available terms in proportion to their saved weights. The composite is unavailable when no positive weight remains.
