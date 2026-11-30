---
title: Run an eval
order: 49
audience: user
---

# Evals

Compare two configurations on one open issue. Trials run without forge writes. An eval pins the issue and base commit, records the settings shown in its draft, and runs one trial at a time in ordinary worker slots. Each candidate can run one to three times. Workers must advertise `eval_trial_v1`.

```sh
uzi eval create --repo <repo-id> --issue 42 \
  --candidate a=claude:<model> --candidate b=codex:<model> --trials 2
uzi eval confirm <eval-id> --revision 1
uzi eval report <eval-id>
uzi eval patch <eval-id> <trial-id> > trial.patch
```

Use `--effort a=high` or `--provider-id b=<provider-id>` for a candidate-specific override. `--base <sha>` pins an explicit reachable commit. Save `--idempotency-key <key>` to retry draft creation if the response is lost. Trials wait until you confirm the draft. If the draft shows `has_repo_env: true`, the repository has environment variables that eval trials will omit. Review the settings, estimated spend and capacity notice before confirming the draft revision.

`--spend-threshold <usd>` prevents starting another trial once finalized metered costs reach the threshold. Subscription and unreported usage have unknown amounts. Only metered costs count, and a trial already admitted can take the total above the threshold. An estimate is available only when recent comparable runs have metered costs.

Use `uzi eval list` to find evals and `uzi eval get <eval-id>` to see the draft and current trials. `list --cursor <cursor>` continues a page. `get`, `list` and `report` support `--json`. `uzi eval cancel <eval-id>` stops admission and cancels the current trial. `uzi eval delete <eval-id>` removes a draft or a finished eval and its artifacts.

The report distinguishes trials that never started, worker loss, and other failures. A completed trial with a nonempty patch counts as a pass. Infrastructure failures are reported separately. Queue time ends at first start. Active time excludes budget pauses and includes usage-limit waits. A custom provider's response time contributes to trial duration. A base commit that contains a Git submodule cannot be captured, so its trials fail with `unsupported_base` before any model call.

Use `uzi eval patch --json` to receive the patch in the `patch_base64` field. For finished evals, patch bytes are retained for up to 30 days and subject to a 200 MiB patch-and-pack cap per owner. Size and outcome summaries remain after artifact removal. The pinned base and upload limits do not impose a hard sandbox disk quota on a cold fetch or checkout.

The authenticated API uses `POST /api/evals` to draft and `POST /api/evals/{id}/confirm` with `{"revision":1}` to start. Use `GET /api/evals` with optional `cursor`, `GET /api/evals/{id}`, `GET /api/evals/{id}/report` and `GET /api/evals/{id}/trials/{trial}/patch` to read. Use `POST /api/evals/{id}/cancel` to cancel and `DELETE /api/evals/{id}` to delete. Cookie-authenticated writes require CSRF protection. The CLI uses its Bearer token.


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
