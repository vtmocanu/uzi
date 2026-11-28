---
title: Run an eval
order: 49
audience: user
---

# Run an eval

Evals are planned. The core workflow will run trials against one open issue,
freeze its text and base commit, and save trial patches without publishing to
the forge. It will require a worker that supports `eval_trial_v1`.

## Try one configuration (planned M1)

1. Create a draft for a repo you own. The first milestone supports one
   candidate and one trial. Replace the placeholder values before running.

   ```sh
   uzi eval create --repo REPO_ID --issue 42 --candidate a=claude:MODEL --trials 1
   ```

   Use `--base SHA` to pin a specific commit. By default the draft pins the
   default branch head. Reuse the same `--idempotency-key` to retry creation.
2. Review the draft's revision and admission summary, then confirm using that
   revision. Creating the draft consumes no trial slot. If the repo has
   enabled environment variables, the summary warns that trials omit them
   and tests that depend on them may fail.

   ```sh
   uzi eval confirm EVAL_ID --revision REVISION
   ```
3. Check the trial status and download its frozen patch when available.

   ```sh
   uzi eval get EVAL_ID
   uzi eval patch EVAL_ID TRIAL_ID > trial.patch
   ```

   `uzi eval patch --json` with both IDs returns the bytes as `patch_base64`.

## Compare configurations (planned M2)

M2 plans two candidates with one to three trials each, sequentially within
the eval, plus `uzi eval list`, `uzi eval cancel EVAL_ID`,
`uzi eval delete EVAL_ID`, and `uzi eval report EVAL_ID`. The report will show
timing, outcomes, and cost provenance. Before grading, a pass means
completion with a non-empty diff. Infrastructure failures are reported
separately from the pass count. Unreported cost stays unknown. The planned
`--spend-threshold` check uses recorded spend from prior trials to decide
whether to start another trial. It provides no hard cost ceiling.

Trials use ordinary worker slots. A cold cache can use substantial shared
disk for Git fetch and checkout, even for a single pinned commit. Concurrent
evals and ordinary runs contribute to the same load. There is no hard
per-trial disk quota or aggregate eval disk budget. Patch limits govern
uploaded artifacts.

## Use the API (planned M1)

The owner-scoped API will accept a CLI bearer token or a cookie session with
CSRF protection on writes. Draft creation uses `POST /api/evals` with a
client-supplied `idempotency_key`. Read the draft or trial details with
`GET /api/evals/{id}` and confirm with `POST /api/evals/{id}/confirm` and
`{"revision": 1}` using the draft's actual revision. Download raw patch bytes
with `GET /api/evals/{id}/trials/{trial}/patch`.
