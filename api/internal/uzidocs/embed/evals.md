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
