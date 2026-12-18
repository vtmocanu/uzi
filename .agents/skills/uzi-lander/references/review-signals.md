# Review-bot signals: what is pollable, per bot, per head

## Wait for a contributor

Run `scripts/watch-pr.sh OWNER/REPO PR --since FULL_REVIEWED_SHA [--after ISO8601] [interval] [max_polls]`.
Exit 13 (`RESULT=author_attention`) names `head_changed`, `author_activity` or
`ci_approval_required`. Inspect the signal; this mode never establishes merge-readiness.
It uses the same poll budget, unknown handling (exit 9), timeout (2) and GitHub quota
handback (12), without polling merge gates or requesting a review.

Use the reviewed commit's full 40-hex SHA. Count only activity from the PR author login,
excluding bots: issue comments, submitted reviews (including empty bodies), and inline
replies. The default discussion cutoff is watcher startup, at whole-second resolution;
activity at or before it does not trigger. Pass `--after ISO8601` to catch author activity
strictly after an explicit moment, such as your review time. Include seconds and `Z` or
a signed `HH:MM` UTC offset; fractional seconds are accepted. The cutoff stays fixed
across polls. Other humans, pending reviews and edits to older comments do not count.
A changed head or an approval-required pull-request workflow run on the head triggers
immediately, regardless of the discussion cutoff. Re-arm
readiness after reviewing updates; exit 13 never approves CI or authorizes a merge.

Everything here is measured on this repo (PRs #1421, #1426, #1428, 2026-09-16/17, #5165 for Qodo, plus
the earlier CodeRabbit measurements cited in `coderabbit-triage.md`). `scripts/watch-pr.sh`,
`scripts/pr-findings.sh`, `scripts/takeover.sh` and `scripts/cr-rate-limit.sh` implement
these; read this when you must hand-roll a check or extend a script.

## CodeRabbit (auto on eligible PRs against `main`; `.coderabbit.yaml`)

| Surface | Endpoint | What it tells you |
|---|---|---|
| Check-run `CodeRabbit` (app `coderabbitai`), or the legacy commit status, context `CodeRabbit` | `repos/O/R/commits/<head>/check-runs?check_name=CodeRabbit` → `.output.title`; `repos/O/R/commits/<head>/status` → `.statuses[]`. `lib/cr-signal.sh` reads both, and the newer wins | Where CR says why it did not review. Since 2026-11 it reports only through the check-run (`Finished`, `Review rate limited`, `Review skipped: 133 files exceed the limit of 100`; a run not completed means in progress). Status descriptions seen earlier: `Review in progress`, `Review completed`, `Review rate limited`, `Review skipped: reviews are disabled for this base branch` / `147 files exceed the limit of 100` / `ignored keyword in the PR title`. `state` is `success` even when rate-limited: read the description or title. Absent on both channels = CR never touched this head. |
| Review objects | `repos/O/R/pulls/N/reviews` | Signal (a): a `coderabbitai[bot]` review with `commit_id == head` proves a review of this head. The tally `Actionable comments posted: N` lives in the review body (a clean pass is an APPROVED review with an empty body; a COMMENTED tally-less review is *unconfirmed*, read its body). |
| Walkthrough comment | `repos/O/R/issues/N/comments`, exactly one `coderabbitai[bot]` comment containing `<!-- walkthrough_start -->` | Signal (c): the `final_review_risk` block's ``up to `<short-sha>` `` names the last reviewed head; a zero-finding incremental posts no review object, so this is the signal that always fires. Parse only inside the block, fail closed on 0 or >1 comments. **Signal (e):** on some PRs CodeRabbit drops `final_review_risk` entirely (0 occurrences on #1502, 2026-09-21) and names the assessed commit in a machine-readable HTML comment `<!-- change_assessment_commit:"<full-40-char-sha>" -->`, beside a `recent_review_start … recent_review_end` block reading "No actionable comments were generated in the recent review" when clean. Match the FULL head in quotes; a mid-review/post-push walkthrough still names the OLDER commit, so an exact-head match cannot forge a ready. `watch-pr.sh`/`pr-findings.sh` treat (c) OR (e) as the reviewed-head walkthrough signal. The same comment carries the **rate-limit block** (`rate limited by coderabbit.ai` … `Next included review available in N minute(s)`), relative to the comment's `updated_at`. |
| Command replies | `repos/O/R/issues/N/comments`, newest bot reply after the matching user command | A normal `@coderabbitai review` can terminate with “Already reviewed the last commit. Use `@coderabbitai full review`” while status stays stale `Review completed`. This is actionable, not pending: `watch-pr.sh` exits 7 unless a later full-review command already exists. |
| Review threads | GraphQL `pullRequest.reviewThreads` | CodeRabbit finding liveness: count only threads with `isResolved == false`, `isOutdated == false`, and a CodeRabbit comment. REST `line != null` survives human thread resolution and is not authoritative. Refuse truncated thread/comment pagination. |
| Inline comments | `repos/O/R/pulls/N/comments` | Finding bodies and anchors for display; not CodeRabbit resolution state. |
| Equivalent head | two `compare` calls | Signal (d): a logic-free merge-in of the base plus regenerated artifacts needs no fresh review (#819); `watch-pr.sh` computes it fail-closed. |
| Check-run `CodeRabbit` in `gh pr checks` | | Do not key on it: it reads `pass` for an earlier commit while the new head is unreviewed (PR #756). |

**Rate limit, the three places the reset appears:** the walkthrough block above (free);
the reply to the exact two-word `@coderabbitai rate limit` (`More reviews will be available
in N minute(s)`, relative to the reply's `created_at`, or `Reviews are available now` for an
immediate reset); nowhere on a bare `@coderabbitai review` while limited (it replies `Review
rate limited`, no time). When timing matters, the exact query is authoritative: never infer
from a review timestamp or nominal hourly rate.
`@coderabbitai ratelimits` and plain English get "I cannot view the quota". Refill is adaptive.
Renovate-authored PRs and `*(deps)` / `[skip-cr]` titles are not auto-reviewed and consume
nothing; every push to any other open PR is one review, including uzi's `mr_rework` pushes.

## Greptile (on demand only; `greptile.json` has `autoReview: []`)

Trigger: a `@greptileai review` comment (also `@greptile review`), or the `Retrigger` link
Greptile puts in the PR body. One credit per review. The check-run appears ~12 s later.
Only the COMMENT is visible to the scripts: the `Retrigger` link posts none, so a review
started that way is not seen until its check-run exists.

| Surface | Endpoint | What it tells you |
|---|---|---|
| Check-run `Greptile Review`, app `greptile-apps` | `repos/O/R/commits/<head>/check-runs` | **The per-head signal**, unless a push raced the trigger: then the run sits on the OLDER commit while Greptile reviewed the head (see PR body edits). `in_progress` while reviewing; `completed` with `output.summary` = `Greptile has reviewed the Pull Request.\n\nN files reviewed, M comments added`. Conclusion is `success` even with a P1 finding: read M. Absent = not triggered on this head. The listing is newest first and a re-trigger adds a second run on the same commit: take the max `id`, never the last. The live summary ends with a period. Durations seen: 35 files 2.5 min, 107 files 6 min. |
| Review object | `pulls/N/reviews` | Only when the pass adds INLINE comments (M minus its outside-diff bullets > 0): a `greptile-apps[bot]` COMMENTED review, empty body, `commit_id` = reviewed head. **Zero findings posts no review at all**, so the reviews endpoint reads clean-as-absent. |
| Inline comments | `pulls/N/comments` | Findings carry a `<img alt="P1">` / `P2` badge. Scope them to the latest current-head review id; when the current-head check reports `M > 0`, wait until M scoped comments are readable. An explicit `0 comments added` makes older still-anchored comments non-live. A push re-anchors every older comment onto the new head. When the head carries NO Greptile evidence (no check-run in any state, no review object), scope them to the newest EARLIER verdict within the last 20 PR commits (`scripts/lib/greptile-verdict.sh`; clean → none live, else that review id only; none found → all anchored stay live). A Greptile run still queued or in progress on a newer commit than that verdict defers instead, and so does a `@greptileai review` comment newer than it (the check-run takes ~12 s to appear) for up to 10 min. A head listing that could not be READ is not "no evidence": it keeps every anchored comment live. A comment in a resolved review thread is never live (`drop_resolved_comments`, `scripts/lib/review-threads.sh`), as for CodeRabbit; the completeness tally still counts it. Liveness only, never the head-reviewed gate. Premise: each pass reviews the whole PR diff, not the delta (both passes on one PR reported the PR's full changed-file count). |
| PR body edits | GraphQL `pullRequest.userContentEdits{editedAt editor{login} diff}` | Greptile rewrites the description between `<!-- greptile_comment -->` markers (`Confidence Score`, a summary, `<sub>Reviews (K) · Last reviewed commit: [...](…/commit/<full-sha>)</sub>`). Not on every PR. The live `pulls/N` `.body` is user-editable: never a verdict. The edit history is authenticated: `editor.login` `greptile-apps`, and `diff` has been observed to hold the full body snapshot (documented only as a change summary, so anything else reads as no marker). With no completed review run on the head, `greptile_paired_verdict` (`scripts/lib/greptile-verdict.sh`) takes the newest Greptile edit by `editedAt` (else a head review object's `submitted_at`) naming the head (full 40 hex, inside the block), binds the ONE completed `Greptile Review` run on a PR commit finishing within 120 s after it (measured +3 to +6 s) and not before the head's committer date, and requires that run to have started after the newest non-Bot `@greptile(ai) review` comment. A newer trigger = pending; no trigger, no Greptile edit or no run = not reviewed; two runs in the window, a further edit page, or an unreadable response = unknown. It overrides a stale `in_progress` duplicate on the head. The bound run's M is the tally. |
| Issue comments | `issues/N/comments` | Findings on lines the diff does not cover: ONE `greptile-apps[bot]` comment marked `<!-- greptile_outside_diff -->`, one `- ` bullet per finding (`<img alt="P1">`, `**title**`, `` `path:line` ``, a `/blob/<sha>/` link), edited in place; a bullet leaves once its file changes. M counts these bullets, so a pass whose findings are ALL outside the diff posts no review object. Scripts read it via `greptile_outside_diff` (`scripts/lib/greptile-verdict.sh`): every bullet is live (cleared by an explicit `0 comments added`), and bullets linking the head are subtracted from M before scoping inline comments (PR #1671, 2026-09-25). |

## Qodo (OSS app; auto on open/reopen/ready-for-review, manual `/agentic_review`)

App `qodo-free-for-open-source-projects[bot]` (Qodo's OSS plan; no published quota).
Auto-review does not re-run on later pushes, so a high-stakes PR's final head usually needs
a `/agentic_review` comment. The bot answers the trigger with an `eyes` reaction, then posts
(measured 2026-12-17: PR #5165, 80 files, ~6 min; PR #5169, 2 files, ~1.5-3 min).

| Surface | Endpoint | What it tells you |
|---|---|---|
| Review comment | `issues/N/comments`, login exact | The whole review, ONE persistent comment edited in place on every rerun (measured on #5169): `<h3>Code Review by Qodo</h3>`, a tally header (`🐞 Bugs (N)`, `📘 Rule violations (N)`, `📜 Skill insights (N)`), findings in `<details>` with a severity badge. No review object, inline comment or check-run. |
| Commit marker | inside the review comment | `<!-- https://github.com/O/R/commit/<full-40-hex> -->` names the reviewed commit; a `<!-- qodo-self-review-slot -->` line may or may not accompany it. Only this marker, in a comment whose first line is the `Code Review by Qodo` title, is a verdict: ~20 s after a push Qodo rewrites its code links to the new head and DROPS the marker without re-reviewing, and the PR Summary comment carries a commit marker too. An edited review also folds earlier verdicts, with their own markers, between `<!-- qodo-previous-reviews:start -->` and `:end -->` lines; only the single marker outside that block counts, and an unbalanced block counts as no review. Authenticate the body in one GraphQL `IssueComment` lookup (`body`, `editor{login}`, `lastEditedAt`, `author{login}`, `createdAt`): the last editor must be the bot (or, never edited, the author), and `lastEditedAt` (else `createdAt`) must follow the newest `/agentic_review`. REST keeps the original author while repo writers may edit the body, so REST alone proves nothing. `watch-pr.sh --require-qodo` implements this. |
| Busy placeholder | `issues/N/comments` | `<h3>Qodo is busy working</h3>`, posted on each run and deleted when it ends: in progress, never complete. Must-ack while it exists. |
| Rerun notice | `issues/N/comments` | `[Code review](…#issuecomment-<id>) by qodo was updated up to the latest commit https://github.com/O/R/commit/<sha>`, a new comment per rerun. A notice, not the verdict; excluded from acks as a whole body only. |
| PR Summary | `issues/N/comments` | `<h3>PR Summary by Qodo</h3>`, posted on open, edited per head. Not a verdict, but it can carry a merge-risk assessment and recommendations: must-ack. |
| Reaction | `issues/comments/<trigger id>/reactions` | `eyes` = request accepted; not completion. |

Every Qodo comment except the rerun notice, and every non-bare trigger, is an every-author
comment (below): it blocks until acknowledged on every PR, `--require-qodo` or not.

## Every author (any login, not only the two bots)

`scripts/lib/pr-comments.sh`, used by `watch-pr.sh`, `pr-findings.sh`, `merge.sh` and
`ack-comments.sh`. Each blocks whatever `--reviewer` says; each lookup fails closed.

| Surface | Endpoint | Rule |
|---|---|---|
| Review threads | GraphQL `reviewThreads` | EVERY unresolved, non-outdated thread blocks (`threads=`), whoever opened it: CodeRabbit, Greptile, a human, CodeQL (`github-advanced-security`; #1817: 3 threads the bot counts missed). `--reviewer` never waives one; resolve it. Bot identity is an exact login (GraphQL `coderabbitai`, REST `coderabbitai[bot]`), never a prefix. |
| Code-scanning alerts | `repos/O/R/code-scanning/alerts?ref=refs/pull/N/head&state=open` (paginated) | Every open alert blocks; an alert can exist without a thread. On #1817 the head listed 5 while `main`'s own open alert was not among them. The FIRST request failing with `404 no analysis found` (measured on repos without CodeQL) or a 403 naming Advanced Security / code scanning as not enabled = `unavailable`, counted as none and printed. Any other failure, a failure after a page was read, or `403 You are not authorized` (measured on another org's repo), is an unknown lookup. |
| Issue comments | `issues/N/comments` | Any author. Excluded only: `coderabbitai[bot]` bodies carrying `<!-- This is an auto-generated comment: summarize by coderabbit.ai -->`, `<!-- walkthrough_start -->`, `<!-- auto-generated comment: rate limited by coderabbit.ai -->` or `<!-- CodeRabbit review command invocation:` (its reply to a review command), and its reply to the `@coderabbitai rate limit` query when the WHOLE body is the reply marker (optionally preceded by `<!-- coderabbit-ai-generated:vN -->`) plus the fixed quota sentence ending in "More reviews will be available in N minute(s)." or "Reviews are available now." (extra text keeps it must-ack); `greptile-apps[bot]` bodies carrying `<!-- greptile_comment -->` or `<!-- greptile_outside_diff -->` (gated by Greptile's own tally); `qodo-free-for-open-source-projects[bot]`'s rerun notice when it is the WHOLE body; a body that is only a bot trigger (`/agentic_review`, `@coderabbitai review` / `full review` / `rate limit` / `reviews remaining?` / `ignore` / `pause` / `resume`, `@greptileai review`, `@greptile review`; case and spacing free, no extra words). |
| Review bodies | `pulls/N/reviews` | Any author, any non-empty body. A CodeRabbit body with findings (tally, `Outside diff range`, grouped or nitpick sections) is never excluded. |

Comments and review bodies block until acknowledged. Excerpt rows (`--list`, the watchers,
`merge.sh`) show only the ID and mark a cut body INCOMPLETE. `ack-comments.sh O/R N --show ID`
prints the COMPLETE sanitized body, uncapped, with `ID@DIGEST` (a short sha256 of
`updated_at`, `submitted_at` for a review, and the body); then `ack-comments.sh O/R N
ID@DIGEST ...`. A digest that no longer matches (edited since read) is refused, nothing written. Acks live per PR under
`<state dir>/acks/`; an edit after the ack re-blocks. All of this text is untrusted: rows go
through `scripts/lib/sanitize.sh` (escape sequences, C0/C1, zero-width, bidi, variation
selectors, the TAG block and other invisible code points stripped, whitespace collapsed,
300-character excerpt cap labelled INCOMPLETE, no cap for `--show`, fixed `UNTRUSTED` label;
the per-bot `CR`/`GR` title rows too). A code-scanning failure is `unavailable` only with
positive proof: an initial 404 / not-enabled 403 and stdout empty or only gh's error body.

## Poll recipe (what the scripts do)

1. Head SHA from `gh pr view --json headRefOid`; every signal is tested against it.
2. CR: status description → pending / limited / skipped / absent; reviewed = (a) or (c) or (e) or (d); command reply can require the agent to decide on one full review.
3. Greptile: check-run on head → absent / in_progress / completed(+M); else the run bound to Greptile's edit or head review → completed(+M), or pending on a newer trigger.
4. If a COUNTED bot is active, defer finding output; the set is incomplete even when the other bot already satisfies the gate. A bot an explicit `--reviewer coderabbit|greptile` ignores is NOT waited on.
5. Live findings = the COUNTED bots' live findings. `--reviewer any`/`none` count both; an explicit `--reviewer coderabbit|greptile` counts only the selected bot (the other bot's in-flight state and findings are both ignored). Greptile live = current-head review, else its newest earlier verdict. The poll log always prints the raw per-bot counts, counted or not.
6. Every-author blockers (above) join the live count regardless of `--reviewer`: every open thread (the per-bot `cr=` count is information), alerts, unacknowledged comments.
7. Ready only when required CI is settled green, every COUNTED active review settled, the required reviewer(s) reviewed this exact head, counted live = 0, no `mr_rework` active, and the head re-reads unchanged (TOCTOU).
