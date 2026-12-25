# Qodo on high-stakes PRs

Qodo is the GitHub app `qodo-free-for-open-source-projects` on Qodo's OSS plan (no
published quota). It is an extra reviewer, never a replacement: CodeRabbit stays first,
with Greptile as its fallback (SKILL.md step 2-3).

## Which PRs

High-stakes means large, trust-boundary, auth, data-integrity, untrusted-input or
migration. Those PRs land only after Qodo reviewed the final head. Other PRs need no
Qodo verdict, but its comments still gate (below).

## Procedure

1. Add `--require-qodo` to every `watch-pr.sh` run on the PR: the first readiness watch,
   the Greptile fallback, every post-push or rebase recheck, and the CodeRabbit quota wait
   (`cr-rate-limit.sh OWNER/REPO PR --trigger-review --require-qodo` hands it to its
   watcher). The flag adds a gate and changes no other: ready also needs a completed Qodo
   review naming the full current head, newer than the newest `/agentic_review`.
2. Qodo auto-reviews when a PR opens, reopens or becomes ready, not on later pushes. After
   any push to a high-stakes PR, ask once on the final head: `land-prep.sh --require-qodo`
   does it after its own push; after any other push run `scripts/qodo-trigger.sh OWNER/REPO
   PR --expect-head SHA`. It posts `/agentic_review` only when Qodo has not reviewed that
   head, no human trigger is newer than the force push that moved the PR to it, and this
   state dir has not posted for it. `QODO_TRIGGER=ambiguous` (exit 5): a human trigger may
   already cover the head; decide by hand. The script cannot see a review in progress
   (a "Qodo is busy working" comment): never re-trigger one by hand either.
3. The small-fix rule, the rebase lane and the docs-only re-review call waive a
   CodeRabbit or Greptile re-review only, never Qodo.
4. While Qodo is pending, keep the default 10-minute `--reviewer-grace`, also on the
   Greptile fallback, instead of the usual `--reviewer-grace 2`.
5. `RESULT=no_reviewer reason=qodo_missing` (exit 6): the primary reviewer gate cleared but
   Qodo has not reviewed the head. Run `qodo-trigger.sh` on the head (it skips when a
   trigger is already pending) and re-run with the same flags. Still absent after that: hold the PR and ask
   the user. Only their explicit exception lands it without Qodo; say so in the merge note.
   A buddy review does not substitute.
6. Findings: `pr-findings.sh` prints `Qodo: reviewed this head (comment cID)`. Read it with
   `ack-comments.sh OWNER/REPO PR --show cID`, triage each finding like any bot's (SKILL.md
   step 4), then acknowledge it.

## Acknowledgement, on every PR

Qodo's review comment and its PR Summary block until acknowledged, like any author's
comment; the PR Summary can carry a merge-risk assessment and recommendations. A bare
`/agentic_review` and Qodo's whole-body rerun notice do not block. Signals, the commit
marker and the authentication rule: [review-signals.md](review-signals.md) *Qodo*.

A push can invalidate earlier acks: Qodo edits its comments after a push (it
re-anchors links and refreshes the summary, often with no new finding), possibly at
different times, and each edit changes the digest. Read each edited comment with
`--show`, check it for a new finding, then ack its new digest. Never ack an edit unread.
