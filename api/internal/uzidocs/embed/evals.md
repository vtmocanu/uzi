---
title: Run an eval
order: 49
audience: user
---

# Evals

Compare two configurations on one open issue. Trials run without forge writes. An eval pins the issue and base commit, records the settings shown in its draft, and runs one trial at a time in ordinary worker slots. Each candidate can run one to three times. Workers must advertise `eval_trial_v1`.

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

Use `uzi eval list` to find evals and `uzi eval get <eval-id>` to see the draft and current trials. `list --cursor <cursor>` continues a page. `get`, `list` and `report` support `--json`. `uzi eval cancel <eval-id>` stops admission and cancels active trial and grading work. Eval trial and holdout runs belong to their eval: inputs sent to them through `POST /api/runs/{id}/inputs` (cancel, follow-up, plan decisions, pause, extend and the other input kinds) or through the chat cancel and steer routes are refused with HTTP 409 and reason `eval_input_not_allowed`; use `uzi eval cancel <eval-id>` instead, which cancels active trials and, for a holdout, revokes its verification attempt and requests teardown (the holdout run finishes once teardown is confirmed). `uzi eval delete <eval-id>` removes a draft or a finished eval and its artifacts.

The report distinguishes trials that never started, worker loss, and other failures. For older evals created without a reviewer, a completed trial with a nonempty patch counts as a pass. Infrastructure failures are reported separately. Queue time ends at first start. Active time excludes budget pauses and includes usage-limit waits. A custom provider's response time contributes to trial duration. A base commit that contains a Git submodule cannot be captured, so its trials fail with `unsupported_base` before any model call.

Use `uzi eval patch --json` to receive the patch in the `patch_base64` field. For finished evals, patch bytes are retained for up to 30 days and subject to a 200 MiB patch-and-pack cap per owner. Size and outcome summaries remain after artifact removal. Ordinary trials have no hard sandbox disk quota on a cold fetch or checkout.

## Grading

New eval drafts require `--lead-reviewer <harness:model>`. The admission summary names each reviewer endpoint that will receive trial diffs and the maximum numbers of single grades and pairwise comparisons. Review the summary with `uzi eval get <eval-id>` before confirming its revision. In a script, pass both `--confirm-grading` and `--confirm-pairwise-grading` for a new draft.

Use `--cross-reviewer <model>` to add a reviewer from the opposite harness. The cross reviewer is off by default, which you can also request with `--no-cross-reviewer`. Set the reviewer efforts with `--lead-reviewer-effort` and `--cross-reviewer-effort`. Use `--lead-reviewer-provider` or `--cross-reviewer-provider` to select an owner provider by name or ID. The reviewer configuration and any provider revision are frozen when the draft is created.

Each reviewer receives the same frozen task, rubric and patch after the trial ends and can read a bounded copy of the proposed tree. The report shows each reviewer's result separately and flags disagreement when verdicts differ or a scored criterion differs by at least two points. A shared resolved model is flagged where its identity can be established. The report shows rubric scores and evidence, pass counts, and grading spend separately. Infrastructure failures and completed trials with unknown grades are excluded from the pass denominator. A pending grade remains pending while the eval runs.

After single grades settle, each reviewer compares trials with the same ordinal in both orders. The reviewer sees the frozen task and both diffs as proposals X and Y, with no repository tools or earlier grades. The report preserves each order's answer and folds the two answers into a candidate preference, tie, inconsistent result, or unknown. It reports `one_sided` with a reason when either trial is missing, failed, or ungraded. The requested pair count uses the larger candidate trial count. A 3-vs-1 eval therefore reports three requested pairs, two of them missing a trial. Pairwise reviewer spend contributes to the threshold.

The authenticated API uses `POST /api/evals` to draft. Include a `lead_reviewer` object for new creates, for example `"lead_reviewer":{"harness":"claude","model":"sonnet"}`. Include `cross_reviewer` with a `model` to enable the optional reviewer. Each reviewer object accepts an optional `provider` UUID and `effort`. Use `POST /api/evals/{id}/confirm` with `{"revision":1,"confirm_grading":true}` to start a draft with grading. Include `"confirm_pairwise_grading":true` for a draft with a pairwise run limit. Include `"confirm_cross_grading":true` for a draft that includes the cross reviewer, after reviewing both destinations. Legacy drafts continue to accept revision-only confirmation. Use `GET /api/evals` with optional `cursor`, `GET /api/evals/{id}`, `GET /api/evals/{id}/report` and `GET /api/evals/{id}/trials/{trial}/patch` to read. Use `POST /api/evals/{id}/cancel` to cancel and `DELETE /api/evals/{id}` to delete. Cookie-authenticated writes require CSRF protection. The CLI uses its Bearer token.

## Verify a private holdout

An eval owner can attach private test files and verify that a declared regression fails on the draft's pinned base. Verification keeps the eval in draft. An attached draft cannot be confirmed in this release, even after a red receipt or after an administrator disables the feature.

```sh
uzi eval holdout set <eval-id> ./holdout.json
uzi eval holdout verify <eval-id> --json
```

`set` attaches or replaces the manifest. `verify` follows the exact attempt and prints a red or green receipt. An ungradable attempt exits with an error.

Write the manifest as UTF-8 JSON with `version` set to `1`. Supply an exact approved `image_digest` of the form `sha256:<64 lowercase hex digits>`, a `files` array of `{"path":"…","content":"…"}` entries, separate `build_argv` and `test_argv` arrays, and an `assertion` equal to the exact JUnit `classname.name`. Put `{UZI_JUNIT_PATH}` once in a test argument where the tool expects its JUnit output path. For example, pass the placeholder alone or as `--report={UZI_JUNIT_PATH}`. The executable name must come first. Each attempt supplies a fresh path. Program names resolve through the image's fixed executable search path and arguments pass directly to the programs.

Choose a purpose-specific filename such as `tests/test_uzi_holdout_regression.py`. Use regular, relative file paths. Existing parent components must be directories. The manifest rejects traversal, overlapping paths, symlinks and build or dependency configuration overlays. The request and decoded content each have a 2 MiB budget, with up to 64 files, 256 KiB per file and 240 bytes per path. Each argv accepts up to 32 entries of up to 512 bytes.

The build must succeed. A unique matching JUnit failure and a nonzero test exit produce a red receipt. A passing case and zero exit produce an unexpectedly green receipt. A disagreement returns `inconsistent_result`. Missing offline prerequisites or unusable reports return `base_setup_failed`. Source acquisition always uses the pinned commit. On a server that restricts requests to advertised references, acquisition can use a bounded shallow window from the advertised HEAD and requires the original pin inside that window. Choose an approved image with the pinned base's tools and dependencies already available offline. Code in the test process can still tamper with the report supplied to it.

The owner can use `PUT /api/evals/{id}/holdout` to attach or replace a manifest, `POST /api/evals/{id}/holdout/verify` to request verification and `GET /api/evals/{id}/holdout?attempt=<attempt-id>` to follow the exact attempt returned by the POST. Reads expose metadata and bounded verification evidence. The bundle digest binds the exact assertion, file contents and commands without disclosing them. Replacing a bundle or its image advances the draft revision and invalidates the previous receipt. Verification completion does not start the retention clock. An attached version allows three explicitly requested attempts. Repeating a request while an attempt is pending follows that attempt without spending another retry.

If `uzi eval delete <eval-id>` returns `holdout_teardown_pending`, the attempt has been fenced. Retry deletion after the controller confirms teardown. While deletion is pending, upload, confirmation and verification requests for that draft are refused. A controller that cannot resolve an outstanding create or prove the old process stopped keeps cleanup pending.

Holdout files and commands are encrypted in the database. Active ciphertext is removed on eval deletion or by maintenance after seven days from the eval's terminal timestamp. Replacement retires the previous ciphertext. Backups may retain encrypted copies according to the operator's independent backup retention policy.

### Hosted prerequisites

The administrator setting `eval_holdouts_enabled` defaults off. Use `uzi admin holdout-image list [--json]` with an `admin_ro` token to view approved digests. Administrators manage exact digests through the browser-session endpoints `PUT /api/admin/holdout-images/{digest}` and `DELETE /api/admin/holdout-images/{digest}`. Both API writes require CSRF protection. Keep the setting off until compatible API and background consumers and controllers are deployed, a trusted node/runtime evidence producer is in place, and hosted acceptance in #4815 passes. Drain custody before upgrading an enabled preview. Keep admission disabled until all serving binaries use the same custody protocol.

The hosted profile requires a dedicated workload namespace, a separate trusted evidence namespace, TLS to the worker API, and a digest-pinned worker. Preload the digest-pinned worker and rootless DinD images on each eligible node. For each approved suite digest, publish an immutable directory at `/var/lib/uzi-holdout-images/sha256/<hex-digest>` on those nodes. The directory must contain `image/vfs` and `vfs/dir` from a stopped, trusted rootless daemon populated offline with the selected image. Prepare it with the same pinned DinD image and UID/GID mapping, using `--storage-driver=vfs` and `--feature=containerd-snapshotter=false`. Keep the source under operator control with real directories and no substitute mounts or symlinks at the seed or store roots. The approved suite image must supply the trusted launcher and declare no Docker volumes. The controller selects the directory by exact digest and mounts it recursively read-only into a one-shot setup container. The Kubernetes runtime must support recursively read-only mounts. Setup copies only the image store into the pod's private daemon volume, with a 2 GiB transfer cap and a 100,000-entry cap. The worker starts only after the local daemon lists the approved manifest digest. For a Helm deployment, set `workers.holdouts.workerImage` to the pinned worker reference and set `forgeCIDRs` for the worker's HTTPS access to the pinned source. Keep the instance switch off during setup.

The controller reads `evidence.json` from the `evidence-<pod-name>` ConfigMap in the dedicated evidence namespace and checks the Pod UID and node. This release ships the reader. No deployed producer ships. Deploying a trusted producer for node, runtime and teardown evidence is a prerequisite for #4815. Restrict writes in the evidence namespace to the trusted producer. Bundle release and launch reservation require a profile observation younger than 30 seconds. Publish observations frequently enough that they are at most 10 seconds old when the controller reads them. For hosted acceptance, target less than 20 seconds between controller visits and submissions for the same attempt. Measure evidence age at bundle release and launch under the intended load, including submission and database latency. Keep publishing fresh stop and volume-removal evidence until the controller acknowledges teardown.

The same Pod UID can survive a daemon restart. A fresh record describes the daemon state at observation time. #4815 must force a daemon exit in the same Pod and verify how the producer supersedes the prior observation and how the controller establishes process stop and volume removal for that exact Pod before releasing custody.

The staged tree is mounted read-only. The sandbox runs without network access, credentials or a Docker socket. The Kubernetes node, kernel, runtime, dedicated worker and daemon are trusted. The controller needs current evidence for the exact pod UID and digest, including the enforced outer cgroup envelope of at most one CPU, 2 GiB of memory and 128 processes. Shared overhead within that envelope counts toward the limits. A run has up to 180 seconds inside the sandbox, a 512 MiB scratch tmpfs and a 256 MiB staged tree.

To revert after enabling, disable the instance setting and keep the API, compatible controller, profile pins, cleanup permissions, evidence access and NetworkPolicy in place while custody drains. The chart retains the workload and evidence namespaces, cleanup permissions and isolation policy through Helm removal and Argo CD pruning. Remove retained objects explicitly after confirming the drain. Verify retained holdout state, attached drafts and claims are cleaned up or safely fenced before allowing an old binary to serve those paths. An attached draft remains blocked after disablement.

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

## Review trials in GitHub drafts

A verified GitHub repository defaults to draft PR publication. Use `--publish local` to keep a specific eval local or `--publish draft-pr` to request drafts despite a repository opt-out. Unsupported connections stay local. Review the mode, repository audience, target, and maximum draft count before confirming. Draft publication triggers CI and installed apps and bots. If confirmation returns a refreshed draft, review and confirm the new revision.

```sh
uzi eval publication get --repo <repo-id>
uzi eval publication configure --repo <repo-id> --revision <policy-revision> --draft-pr-enabled=false
```

The API reserves slots for the eligible batch after all trials settle or are explicitly skipped. Each forge repository has six slots shared by pending publications and open drafts. If the batch does not fit, the report shows the deferral. Pending grading does not delay publication. The report shows verified draft links and local or cleanup dispositions separately from trial outcomes.

Publication requires a clean scan from the worker for the exact frozen artifact and a successful API verification. Older workers can still produce local artifacts. Incomplete scan coverage, unsupported patch content, or changes to protected CI configuration keep affected artifacts local. The API publishes the neutral commit and leaves the trial artifact available through its normal retention period.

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

Verification is read-only on GitHub. For a recorded PR, uzi checks that the exact PR is closed and unmerged and that the recorded ref is absent from the same repository. If the draft was created but its acknowledgement was lost, uzi can also verify cleanup when it finds exactly one matching closed, unmerged draft, confirms its identity independently, and verifies that the source ref is absent. Verification uses the repository’s current visibility, so it can work after a visibility change. Successful verification clears the publication hold. After clearing the listed holds, retry the same delete request. If more holds remain, the connection removal response lists the next batch.

An unresolved PR or ref create requires affirmative evidence that the create has settled. A read that finds no PR or ref, even after waiting, is insufficient to settle an unresolved create. If verification cannot clear the hold, keep the connection and give the publication ID and exact ref to your forge administrator or support for investigation. The hold stays in place until cleanup is verified. Administrators follow the same verification requirement.


## CI on live target

Configure up to 16 exact GitHub app ID and check name pairs. Run `publication get` first to obtain the current policy revision.

```sh
uzi eval publication configure --repo <repo-id> --revision <policy-revision> \
  --draft-pr-enabled=true --check '12345:unit tests' --check '12345:lint'
```

Each configure request with check flags replaces the list. Leave out the flags to keep the list, or use `--check=` to clear it. The owner policy API accepts `expected_checks` as an array of objects with `app_id` and `name` fields. Confirmed evals keep the expected checks shown in their admission summary.

The report shows each check’s status and verified coordinates under **CI on live target**. A result must match the exact draft PR, app, name, published commit, and target base. Missing, skipped, ambiguous, and mismatched checks are ungraded. An observed target base change invalidates evidence, and a target move and return between polls can go undetected. Drafts are polled for up to 60 minutes from creation. These observations describe CI on the live target and do not establish a tested merge commit or change a trial’s outcome or grade.
